/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package webhook

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/safehttp"
)

var (
	testKey    = base64.StdEncoding.EncodeToString(slices.Repeat([]byte{7}, 32))
	testSecret = secretPrefix + base64.StdEncoding.EncodeToString(slices.Repeat([]byte{9}, 24))
	admin      = actor.Actor{Kind: actor.APIKey, ID: "k1", Name: "admin"}
)

func newStore(t *testing.T, db *database.DB) *Store {
	t.Helper()
	sealer, err := NewSealer(testKey)
	require.NoError(t, err)
	return NewStore(db, sealer, Networks{Allowed: networks(t, "127.0.0.0/8")})
}

// put creates or changes a webhook for changes only, so that it isn't sent its own
// creation.
func put(t *testing.T, s *Store, name, address string, change ...func(*Settings)) Webhook {
	t.Helper()
	set := Settings{URL: &address, Secret: &testSecret, Actions: []string{"change.*"}, Enabled: true}
	for _, c := range change {
		c(&set)
	}
	w, _, err := s.Put(actor.Into(t.Context(), admin), access.Everything(), name, nil, set)
	require.NoError(t, err)
	return w
}

func emit(t *testing.T, db *database.DB, events ...audit.Event) {
	t.Helper()
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error {
		for _, e := range events {
			if err := audit.Record(t.Context(), tx, e); err != nil {
				return err
			}
		}
		return nil
	}))
}

func opened(id string) audit.Event {
	return audit.Event{ID: id, Action: audit.ChangeOpened, Object: audit.Object{Cluster: "a"}}
}

// runOnce runs the job once, also when it isn't due, and returns its error.
func runOnce(t *testing.T, s *Sender) (result error) {
	t.Helper()
	_, err := s.store.db.Exec(t.Context(), "UPDATE jobs SET run_at = now()")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	job := s.Job()
	run := job.Run
	job.Run = func(jobCtx context.Context, lease *jobs.Lease) error {
		defer cancel()
		result = run(jobCtx, lease)
		return result
	}
	jobs.NewRunner(s.store.db, logr.Discard()).Run(ctx, job)
	return result
}

func due(t *testing.T, db *database.DB) {
	t.Helper()
	_, err := db.Exec(t.Context(), "UPDATE webhook_deliveries SET next_attempt_at = now()")
	require.NoError(t, err)
}

func deliveriesOf(t *testing.T, s *Store, name string) []Delivery {
	t.Helper()
	list, err := s.Deliveries(t.Context(), access.Everything(), name, "", 0, 1000)
	require.NoError(t, err)
	return list
}

// receiver is a server that keeps what it gets.
type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	ids    []string
	bodies []string
	header http.Header
}

func newReceiver(t *testing.T, answer http.HandlerFunc) *receiver {
	r := &receiver{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.ids, r.bodies, r.header = append(r.ids, req.Header.Get("webhook-id")), append(r.bodies, string(body)), req.Header
		r.mu.Unlock()
		if answer != nil {
			answer(w, req)
		}
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ids)
}

func TestSend(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	r := newReceiver(t, nil)
	put(t, s, "all", r.URL+"/hook?token=hunter2")
	big := opened("evt_1")
	big.Details = map[string]any{"values": slices.Repeat([]string{strings.Repeat("x", 1000)}, 60)}
	big.Address, big.RequestID, big.OperationID = "192.0.2.99", "req_1", "op_1"
	big.Changes = []audit.Change{{Field: "mode", From: "a", To: "b"}}
	emit(t, db, big)
	require.NoError(t, runOnce(t, NewSender(s, "v1", logr.Discard())))

	require.Equal(t, []string{"evt_1"}, r.got())
	assert.Equal(t, "application/json", r.header.Get("Content-Type"))
	assert.Equal(t, "sartor/v1", r.header.Get("User-Agent"))
	assert.Equal(t, sign(slices.Repeat([]byte{9}, 24), "evt_1", r.header.Get("webhook-timestamp"), []byte(r.bodies[0])), r.header.Get("webhook-signature"))
	assert.Greater(t, len(r.bodies[0]), 60_000)
	var m message
	require.NoError(t, json.Unmarshal([]byte(r.bodies[0]), &m))
	assert.Equal(t, audit.ChangeOpened, m.Type)
	assert.NotContains(t, r.bodies[0], "192.0.2.99", "where somebody is, is nobody else's business")
	assert.Equal(t, "a", m.Data.Object.Cluster)
	assert.Equal(t, m.Timestamp, m.Data.Time)

	list := deliveriesOf(t, s, "all")
	require.Len(t, list, 1)
	assert.Equal(t, Delivered, list[0].State)
	assert.Equal(t, 1, list[0].Attempts)
	assert.Equal(t, 200, *list[0].LastStatus)
	assert.NotNil(t, list[0].FinishedAt)
	require.NoError(t, runOnce(t, NewSender(s, "v1", logr.Discard())))
	assert.Len(t, r.got(), 1)
}

// The example of https://www.standardwebhooks.com, so that its libraries can check
// what Sartor sends.
func TestSign(t *testing.T) {
	key, err := parseSecret("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	require.NoError(t, err)
	assert.Equal(t, "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=",
		sign(key, "msg_p5jXN8AQM9LWM0D4loKWxJek", "1614265330", []byte(`{"test": 2432232314}`)))
}

func TestWhatIsSentWhere(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	const nowhere = "http://127.0.0.1:1/"
	put(t, s, "changes", nowhere, func(s *Settings) { s.Actions = []string{"change.*", "argocd.sync"} })
	put(t, s, "clusters", nowhere, func(s *Settings) { s.Clusters = []string{"a"} })
	put(t, s, "disabled", nowhere, func(s *Settings) { s.Enabled = false })
	put(t, s, "everything", nowhere, func(s *Settings) { s.Actions = nil })
	started := opened("started")
	started.Result = audit.Started
	emit(t, db, opened("a"), started,
		audit.Event{ID: "b", Action: audit.ChangeMerged, Object: audit.Object{Cluster: "b"}},
		audit.Event{ID: "sync", Action: audit.ArgoCDSync, Object: audit.Object{Cluster: "b"}},
		audit.Event{ID: "key", Action: audit.APIKeyCreate})
	own := deliveriesOf(t, s, "everything")[4].EventID // that it was created
	for name, want := range map[string][]string{
		"changes": {"sync", "b", "a"}, "clusters": {"a"}, "disabled": nil, "everything": {"key", "sync", "b", "a", own},
	} {
		var got []string
		for _, d := range deliveriesOf(t, s, name) {
			got = append(got, d.EventID)
		}
		assert.ElementsMatch(t, want, got, name)
	}

	// Those of alerts have to be named.
	put(t, s, "alerts", nowhere, func(s *Settings) { s.Actions = []string{"alert.*"} })
	put(t, s, "fired", nowhere, func(s *Settings) { s.Actions = []string{"alert.fired"} })
	before := len(deliveriesOf(t, s, "everything"))
	emit(t, db, audit.Event{ID: "fired", Action: audit.AlertFired}, audit.Event{ID: "resolved", Action: audit.AlertResolved},
		audit.Event{ID: "route", Action: audit.AlertRouteCreate})
	assert.Len(t, deliveriesOf(t, s, "alerts"), 2)
	assert.Len(t, deliveriesOf(t, s, "fired"), 1)
	everything := deliveriesOf(t, s, "everything")
	require.Len(t, everything, before+1)
	assert.Equal(t, "route", everything[0].EventID, "alert_route is another group than alert")
	kept := len(everything)

	_, err := s.Test(t.Context(), access.Everything(), "clusters")
	require.NoError(t, err)
	assert.Equal(t, "webhook.test", deliveriesOf(t, s, "clusters")[0].Action)
	assert.Len(t, deliveriesOf(t, s, "everything"), kept)
	_, err = s.Test(t.Context(), access.Everything(), "disabled")
	require.ErrorIs(t, err, ErrDisabled)

	// Disabling gives up on what waits.
	put(t, s, "clusters", nowhere, func(s *Settings) { s.Clusters, s.Enabled = []string{"a"}, false })
	for _, d := range deliveriesOf(t, s, "clusters") {
		assert.Equal(t, Failed, d.State)
	}
}

func TestReceiverFails(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	internal := newReceiver(t, nil)
	for name, test := range map[string]struct {
		answer  http.HandlerFunc
		problem string
	}{
		"redirect": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, internal.URL, http.StatusTemporaryRedirect)
		}, "The receiver redirects, which is not followed"},
		"error": {func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "hunter2", http.StatusInternalServerError)
		}, "The receiver answered with the status 500"},
		"hangs-up": {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "The connection failed"},
		"headers": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Large", strings.Repeat("hunter2", 100_000))
		}, "The connection failed"},
	} {
		r := newReceiver(t, test.answer)
		put(t, s, name, r.URL)
		emit(t, db, opened("first-"+name), opened("second-"+name))
		require.NoError(t, runOnce(t, NewSender(s, "v1", logr.Discard())))
		assert.Equal(t, []string{"first-" + name}, r.got(), "after a failure the others wait")
		list := deliveriesOf(t, s, name)
		first := list[len(list)-1]
		assert.Equal(t, Pending, first.State)
		assert.Equal(t, test.problem, first.LastError)
		assert.WithinDuration(t, time.Now().Add(delays[0]), *first.NextAttemptAt, 5*time.Second)
		require.NoError(t, s.Delete(t.Context(), access.Everything(), name))
	}
	assert.Empty(t, internal.got())
}

func TestGivesUp(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	r := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	put(t, s, "down", r.URL)
	emit(t, db, opened("evt_1"))
	sender := NewSender(s, "v1", logr.Discard())
	for i := range maxAttempts + 2 {
		due(t, db)
		require.NoError(t, runOnce(t, sender))
		if i < len(delays) {
			assert.WithinDuration(t, time.Now().Add(delays[i]), *deliveriesOf(t, s, "down")[0].NextAttemptAt, 10*time.Second)
		}
	}
	assert.Len(t, r.got(), maxAttempts)
	d := deliveriesOf(t, s, "down")[0]
	assert.Equal(t, Failed, d.State)
	assert.Equal(t, maxAttempts, d.Attempts)
	assert.Nil(t, d.NextAttemptAt)

	// A server that stopped during the last attempt.
	emit(t, db, opened("evt_2"), opened("evt_3"))
	_, err := db.Exec(t.Context(), "UPDATE webhook_deliveries SET attempts = $1, next_attempt_at = now() WHERE event_id = 'evt_2'", maxAttempts)
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), "UPDATE webhook_deliveries SET created_at = now() - interval '4 days' WHERE event_id = 'evt_3'")
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), "UPDATE webhook_deliveries SET finished_at = now() - interval '15 days' WHERE event_id = 'evt_1'")
	require.NoError(t, err)
	require.NoError(t, runOnce(t, NewSender(s, "v1", logr.Discard())))
	list := deliveriesOf(t, s, "down")
	require.Len(t, list, 2, "old ones are removed")
	assert.Equal(t, Failed, list[0].State)
	assert.Equal(t, Failed, list[1].State)
	assert.Len(t, r.got(), maxAttempts)
}

// One receiver that never answers doesn't hold up the others.
func TestSlowReceiver(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	release := make(chan struct{})
	slow := newReceiver(t, func(http.ResponseWriter, *http.Request) { <-release })
	fast := newReceiver(t, nil)
	// A body without an end isn't read.
	endless := newReceiver(t, func(w http.ResponseWriter, r *http.Request) {
		for r.Context().Err() == nil {
			_, _ = w.Write(make([]byte, 1<<16))
		}
	})
	t.Cleanup(func() { close(release) })
	put(t, s, "slow", slow.URL)
	put(t, s, "fast", fast.URL)
	put(t, s, "endless", endless.URL)
	emit(t, db, opened("1"), opened("2"), opened("3"))
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- runOnce(t, NewSender(s, "v1", logr.Discard())) }()
	require.Eventually(t, func() bool { return len(fast.got()) == 3 && len(endless.got()) == 3 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, <-done)
	assert.Less(t, time.Since(start), safehttp.Timeout+5*time.Second)
	assert.Len(t, slow.got(), 1)
	list := deliveriesOf(t, s, "slow")
	assert.Equal(t, "There was no answer within 10s", list[len(list)-1].LastError)
}

func TestTwoServers(t *testing.T) {
	databaseURL := databasetest.URL(t)
	first := newStore(t, databasetest.Connect(t, databaseURL))
	second := newStore(t, databasetest.Connect(t, databaseURL))
	r := newReceiver(t, nil)
	put(t, first, "all", r.URL)
	const count = 100
	want := make([]string, 0, count)
	for i := range count {
		id := "evt_" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		want = append(want, id)
		emit(t, first.db, opened(id))
	}
	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	for _, s := range []*Store{first, second} {
		running.Go(func() { jobs.NewRunner(s.db, logr.Discard()).Run(ctx, NewSender(s, "v1", logr.Discard()).Job()) })
	}
	assert.Eventually(t, func() bool { return len(r.got()) >= count }, 30*time.Second, 10*time.Millisecond)
	cancel()
	running.Wait()
	assert.ElementsMatch(t, want, r.got(), "each one is sent once")
}

// The first server is stuck in a request when its lease ends, and the second takes
// over. What the first one learns then doesn't count.
func TestServerThatLostItsLease(t *testing.T) {
	databaseURL := databasetest.URL(t)
	first := newStore(t, databasetest.Connect(t, databaseURL))
	second := newStore(t, databasetest.Connect(t, databaseURL))
	var requests atomic.Int32
	r := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) > 1 {
			return
		}
		_, err := first.db.Exec(context.Background(), "UPDATE jobs SET leased_until = now()")
		assert.NoError(t, err)
		_, err = first.db.Exec(context.Background(), "UPDATE webhook_deliveries SET next_attempt_at = now()")
		assert.NoError(t, err)
		assert.NoError(t, runOnce(t, NewSender(second, "v1", logr.Discard())))
		w.WriteHeader(http.StatusInternalServerError)
	})
	put(t, first, "all", r.URL)
	emit(t, first.db, opened("evt_1"))
	require.ErrorIs(t, runOnce(t, NewSender(first, "v1", logr.Discard())), jobs.ErrLeaseLost)
	assert.Equal(t, []string{"evt_1", "evt_1"}, r.got(), "the same id both times")
	d := deliveriesOf(t, first, "all")[0]
	assert.Equal(t, Delivered, d.State)
	assert.Equal(t, 2, d.Attempts)
}

func TestCrashBetweenSendingAndSaving(t *testing.T) {
	databaseURL := databasetest.URL(t)
	proxy := databasetest.NewProxy(t, databaseURL)
	other := newStore(t, databasetest.Connect(t, databaseURL))
	s := newStore(t, databasetest.Connect(t, proxy.URL))
	r := newReceiver(t, func(http.ResponseWriter, *http.Request) { proxy.Cut() })
	put(t, s, "all", r.URL)
	emit(t, s.db, opened("evt_1"))
	require.ErrorIs(t, runOnce(t, NewSender(s, "v1", logr.Discard())), database.ErrUnavailable)
	d := deliveriesOf(t, other, "all")[0]
	assert.Equal(t, Pending, d.State)
	assert.Equal(t, 1, d.Attempts, "it was counted before it was sent")

	_, err := other.db.Exec(t.Context(), "UPDATE jobs SET leased_until = now()")
	require.NoError(t, err)
	require.NoError(t, runOnce(t, NewSender(other, "v1", logr.Discard())))
	assert.Len(t, r.got(), 1, "not again before its time")
	due(t, other.db)
	require.NoError(t, runOnce(t, NewSender(other, "v1", logr.Discard())))
	assert.Equal(t, []string{"evt_1", "evt_1"}, r.got())
	assert.Equal(t, Delivered, deliveriesOf(t, other, "all")[0].State)
}

func TestServerStopsWhileSending(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	r := newReceiver(t, func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	})
	put(t, s, "all", r.URL)
	emit(t, db, opened("evt_1"))
	jobs.NewRunner(db, logr.Discard()).Run(ctx, NewSender(s, "v1", logr.Discard()).Job())
	d := deliveriesOf(t, s, "all")[0]
	assert.Equal(t, Pending, d.State)
	assert.Empty(t, d.LastError, "that isn't the receiver's fault")
}

func TestStore_Put(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	const address = "https://hooks.example.com:8443/T0/hunter2?a=b"
	w := put(t, s, "chat", address, func(s *Settings) { s.Actions = []string{"change.*", "argocd.sync", "change.*"} })
	assert.Equal(t, "https://hooks.example.com:8443", w.Endpoint)
	assert.Equal(t, []string{"argocd.sync", "change.*"}, w.Actions)
	assert.Equal(t, admin, w.CreatedBy)

	same := put(t, s, "chat", address, func(s *Settings) { s.Actions = []string{"argocd.sync", "change.*"} })
	assert.Equal(t, w, same, "the same again changes nothing")
	kept, created, err := s.Put(t.Context(), access.Everything(), "chat", &w.Revision, Settings{Enabled: false})
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, w.Endpoint, kept.Endpoint)
	assert.NotEqual(t, w.Revision, kept.Revision)
	_, _, err = s.Put(t.Context(), access.Everything(), "chat", &w.Revision, Settings{Enabled: true})
	require.ErrorIs(t, err, ErrRevision)
	_, _, err = s.Put(t.Context(), access.Everything(), "other", &w.Revision, Settings{Enabled: true})
	require.ErrorIs(t, err, ErrRevision)

	var row, events string
	scan := func(to *string) func(pgx.Rows) error { return func(rows pgx.Rows) error { return rows.Scan(to) } }
	require.NoError(t, db.Query(t.Context(), scan(&row), "SELECT webhooks::text || encode(encrypted_url, 'escape') || encode(encrypted_secret, 'escape') FROM webhooks"))
	require.NoError(t, db.Query(t.Context(), scan(&events), "SELECT string_agg(e::text, ' ') FROM audit_events e"))
	for _, secret := range []string{"hunter2", testSecret, strings.TrimPrefix(testSecret, secretPrefix)} {
		assert.NotContains(t, row, secret)
		assert.NotContains(t, events, secret)
	}
	list, err := audit.NewLog(db, "home", logr.Discard()).Events(t.Context(), audit.Query{Scope: access.Everything(), Limit: 10})
	require.NoError(t, err)
	actions := make([]string, 0, len(list))
	for _, e := range list {
		actions = append(actions, string(e.Action))
	}
	assert.Equal(t, []string{"webhook.update", "webhook.create"}, actions)
	assert.Equal(t, []audit.Change{
		{Field: "actions", From: []any{"argocd.sync", "change.*"}}, {Field: "enabled", From: true, To: false},
	}, list[0].Changes)
	_, _, err = s.Put(t.Context(), access.Everything(), "chat", nil, Settings{URL: new("https://hooks.example.com:8443/T0/hunter3"), Secret: new("whsec_" + strings.Repeat("aHVudGVy", 4))})
	require.NoError(t, err)
	list, err = audit.NewLog(db, "home", logr.Discard()).Events(t.Context(), audit.Query{Scope: access.Everything(), Limit: 1})
	require.NoError(t, err)
	assert.ElementsMatch(t, []audit.Change{{Field: "url"}, {Field: "secret"}}, list[0].Changes, "without the values")

	require.NoError(t, s.Delete(t.Context(), access.Everything(), "chat"))
	require.ErrorIs(t, s.Delete(t.Context(), access.Everything(), "chat"), ErrNotFound)
	again := put(t, s, "chat", address)
	assert.NotContains(t, []int64{w.Revision, kept.Revision}, again.Revision)
}

func TestStore_PutRefuses(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	address := "https://example.com/hunter2"
	valid := Settings{URL: &address, Secret: &testSecret, Enabled: true}
	for name, change := range map[string]func(*Settings){
		"no url":        func(s *Settings) { s.URL = nil },
		"no secret":     func(s *Settings) { s.Secret = nil },
		"bad url":       func(s *Settings) { s.URL = ptr.To("hunter2") },
		"bad secret":    func(s *Settings) { s.Secret = ptr.To("hunter2") },
		"short secret":  func(s *Settings) { s.Secret = ptr.To("whsec_aHVudGVyMg==") },
		"action":        func(s *Settings) { s.Actions = []string{"change.x"} },
		"empty cluster": func(s *Settings) { s.Clusters = []string{""} },
	} {
		set := valid
		change(&set)
		_, _, err := s.Put(t.Context(), access.Everything(), "chat", nil, set)
		var wrong *InvalidError
		require.ErrorAs(t, err, &wrong, name)
		assert.NotContains(t, err.Error(), "hunter2")
	}
	for _, name := range []string{"", "Upper", "-a", "a_b", strings.Repeat("a", 64)} {
		_, _, err := s.Put(t.Context(), access.Everything(), name, nil, valid)
		require.Error(t, err, name)
	}
	_, _, err := NewStore(db, nil, Networks{}).Put(t.Context(), access.Everything(), "chat", nil, valid)
	require.ErrorIs(t, err, ErrNoKey)

	_, err = db.Exec(t.Context(), `INSERT INTO webhooks (name, endpoint, encrypted_url, encrypted_secret, enabled, created_by)
		SELECT 'w' || n, '', '', '', true, '{}' FROM generate_series(1, $1) n`, MaxWebhooks)
	require.NoError(t, err)
	_, _, err = s.Put(t.Context(), access.Everything(), "chat", nil, valid)
	require.ErrorIs(t, err, ErrTooMany)
}

func TestStore_Scope(t *testing.T) {
	s := newStore(t, databasetest.New(t))
	const address = "https://example.com/"
	in := func(clusters ...string) func(*Settings) { return func(s *Settings) { s.Clusters = clusters } }
	put(t, s, "a", address, in("a"))
	put(t, s, "ab", address, in("a", "b"))
	put(t, s, "all", address)
	mine := []string{"a"}
	scope := access.Exactly(mine)
	list, err := s.List(t.Context(), scope)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "a", list[0].Name)
	for _, name := range []string{"ab", "all"} {
		_, err := s.Get(t.Context(), scope, name)
		require.ErrorIs(t, err, ErrNotFound)
		require.ErrorIs(t, s.Delete(t.Context(), scope, name), ErrNotFound)
		_, err = s.Test(t.Context(), scope, name)
		require.ErrorIs(t, err, ErrNotFound)
		_, err = s.Deliveries(t.Context(), scope, name, "", 0, 1)
		require.ErrorIs(t, err, ErrNotFound)
		_, _, err = s.Put(t.Context(), scope, name, nil, Settings{Clusters: mine, Enabled: true})
		require.ErrorIs(t, err, ErrOtherClusters)
	}
	for _, clusters := range [][]string{nil, {"b"}, {"a", "b"}} {
		_, _, err := s.Put(t.Context(), scope, "a", nil, Settings{Clusters: clusters, Enabled: true})
		require.ErrorContains(t, err, "rights", clusters)
	}
	_, _, err = s.Put(t.Context(), scope, "a", nil, Settings{Clusters: mine})
	require.NoError(t, err)
}

func TestStore_AtTheSameTime(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	const address = "https://example.com/"
	put(t, s, "other", address)
	var created atomic.Int32
	var running sync.WaitGroup
	for range 10 {
		running.Go(func() {
			_, first, err := s.Put(t.Context(), access.Everything(), "chat", nil, Settings{URL: ptr.To(address), Secret: &testSecret, Enabled: true})
			assert.NoError(t, err)
			if first {
				created.Add(1)
			}
		})
	}
	running.Wait()
	assert.Equal(t, int32(1), created.Load())

	// Events are recorded while the webhooks they are for are deleted.
	for range 20 {
		running.Go(func() {
			assert.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return audit.Record(t.Context(), tx, opened("")) }))
		})
	}
	for _, name := range []string{"chat", "other"} {
		running.Go(func() { assert.NoError(t, s.Delete(t.Context(), access.Everything(), name)) })
	}
	running.Wait()
}

func TestAnotherEncryptionKey(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	r := newReceiver(t, nil)
	put(t, s, "all", r.URL)
	emit(t, db, opened("evt_1"))
	otherKey, err := NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	for sealer, problem := range map[*Sealer]string{nil: "is not set", otherKey: "encrypted with another"} {
		due(t, db)
		other := NewStore(db, sealer, s.networks)
		require.NoError(t, runOnce(t, NewSender(other, "v1", logr.Discard())))
		assert.Contains(t, deliveriesOf(t, s, "all")[0].LastError, problem)
	}
	assert.Empty(t, r.got())
	put(t, NewStore(db, otherKey, s.networks), "all", r.URL)
	due(t, db)
	require.NoError(t, runOnce(t, NewSender(NewStore(db, otherKey, s.networks), "v1", logr.Discard())))
	assert.Len(t, r.got(), 1, "entering the URL and the secret again repairs it")

	for _, bad := range []string{"", "x", "c2hvcnQ=", testKey[1:]} {
		_, err := NewSealer(bad)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), testKey[1:])
	}
	// What is stored for one webhook can't be used for another.
	sealed := encrypt(s.sealer, "a", purposeURL, "x")
	for _, as := range [][2]string{{"b", purposeURL}, {"a", purposeSecret}} {
		_, err := decrypt(s.sealer, as[0], as[1], sealed)
		require.Error(t, err)
	}
}

// TestSend_OtherObjects has an event about more than the workload that it names. Only a webhook for
// all clusters gets to know what that is.
func TestSend_OtherObjects(t *testing.T) {
	db := databasetest.New(t)
	s := newStore(t, db)
	all, limited := newReceiver(t, nil), newReceiver(t, nil)
	named := func(s *Settings) { s.Actions = []string{"approval.*"} }
	put(t, s, "all", all.URL, named)
	put(t, s, "limited", limited.URL, named, func(s *Settings) { s.Clusters = []string{"a"} })
	emit(t, db, audit.Event{ID: "asked", Action: audit.ApprovalRequested, Object: audit.Object{Cluster: "a", Namespace: "shop"}, Details: map[string]any{
		"fileChanges": []map[string]any{
			{"path": "a.yaml", "field": "own", "to": "120m"},
			{"path": "a.yaml", "field": "secret", "to": "120m", "otherObject": map[string]string{"name": "secret", "namespace": "billing"}},
		},
	}})
	require.NoError(t, runOnce(t, NewSender(s, "v1", logr.Discard())))
	require.Len(t, all.bodies, 1)
	assert.Contains(t, all.bodies[0], "secret")
	assert.NotContains(t, all.bodies[0], "hiddenFileChanges")
	require.Len(t, limited.bodies, 1)
	assert.NotContains(t, limited.bodies[0], "secret")
	assert.NotContains(t, limited.bodies[0], "billing")
	assert.Contains(t, limited.bodies[0], `"field":"own"`)
	assert.Contains(t, limited.bodies[0], `"hiddenFileChanges":true`)
}
