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

package forwarding

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/alertmanager"
	"github.com/sartorproj/sartor/internal/integration/incidentio"
	"github.com/sartorproj/sartor/internal/integration/incidentioalerts"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
	"github.com/sartorproj/sartor/internal/integration/pagerduty"
	"github.com/sartorproj/sartor/internal/integration/pagerdutyevents"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	ioSource, ioToken, readKey = "01EXAMPLESOURCE00000000001", "invented-source-token", "invented-api-key"
	pdKey, pdSecret            = "0123456789abcdef0123456789abcdef", "invented-signing-secret"
)

var ioSecret = base64.StdEncoding.EncodeToString([]byte("an invented signing secret of incident.io"))

type object = map[string]any

// accounts are one of each service, where every alert becomes an incident. What happens there is told
// to Sartor, and can be read.
type accounts struct {
	mu sync.Mutex
	// alerts are those of incident.io by their key, and incidents those of PagerDuty.
	alerts, incidents map[string]object
	hooks             []hook
	private           bool
	requests          int
	// broken is when nobody can be told which alerts an incident has.
	broken  bool
	refused int
	// limited is how many such questions are too many.
	limited, lookups int
}

// hook is an event of a service.
type hook struct {
	receiver, event string
	content         object
}

func (a *accounts) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests++
	var body object
	_ = json.NewDecoder(r.Body).Decode(&body)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	answer := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch path := r.Host + r.URL.Path; {
	case path == "api.incident.io/v2/alert_events/http/"+ioSource && r.Header.Get("Authorization") == "Bearer "+ioToken:
		key := body["deduplication_key"].(string)
		one, event := a.alerts[key], "alert_resolved_v1"
		switch {
		case one == nil && body["status"] == "firing":
			one = object{"id": fmt.Sprintf("ALERT%d", len(a.alerts)+1), "alert_source_id": ioSource, "deduplication_key": key, "created_at": now}
			a.alerts[key], event = one, "alert_created_v1"
			a.hooks = append(a.hooks, hook{"incidentio", "public_incident.incident_created_v2", a.incidentOf(one, now)})
		case one == nil:
			answer(http.StatusAccepted, object{})
			return
		}
		one["title"], one["status"], one["updated_at"] = body["title"], body["status"], now
		if a.private {
			a.hooks = append(a.hooks, hook{"incidentio", "private_alert." + event, object{"id": one["id"]}})
		} else {
			a.hooks = append(a.hooks, hook{"incidentio", "public_alert." + event, one})
		}
		answer(http.StatusAccepted, object{"status": "success"})
	case path == "events.pagerduty.com/v2/enqueue" && body["routing_key"] == pdKey:
		key := body["dedup_key"].(string)
		one, event := a.incidents[key], "incident.resolved"
		if one == nil && body["event_action"] == "trigger" {
			one = object{
				"id": fmt.Sprintf("PINC%d", len(a.incidents)+1), "type": "incident", "incident_key": key, "title": body["payload"].(object)["summary"], "urgency": "high",
				"created_at": now, "html_url": "https://example.pagerduty.example.com/incidents/1",
			}
			a.incidents[key], event = one, "incident.triggered"
		}
		if one != nil {
			one["status"], one["last_status_change_at"] = strings.TrimPrefix(event, "incident."), now
			a.hooks = append(a.hooks, hook{"pagerduty", event, one})
		}
		answer(http.StatusAccepted, object{"status": "success"})
	case r.Header.Get("Authorization") == "Bearer "+readKey && path == "api.incident.io/v2/alerts":
		list := []object{}
		if one := a.alerts[r.URL.Query().Get("deduplication_key[is]")]; one != nil {
			list = append(list, one)
		}
		answer(http.StatusOK, object{"alerts": list})
	case r.Header.Get("Authorization") == "Bearer "+readKey && path == "api.incident.io/v2/incidents":
		list := []object{}
		for _, one := range a.alerts {
			list = append(list, a.incidentOf(one, now))
		}
		answer(http.StatusOK, object{"incidents": list, "pagination_meta": object{"page_size": 100}})
	case r.Header.Get("Authorization") == "Bearer "+readKey && path == "api.incident.io/v2/incident_alerts":
		a.lookups++
		if a.limited > 0 {
			a.limited--
			w.Header().Set("Retry-After", "1")
			answer(http.StatusTooManyRequests, object{})
			return
		}
		if a.broken {
			a.refused++
			answer(http.StatusInternalServerError, object{})
			return
		}
		list := []object{}
		for _, one := range a.alerts {
			if "INC"+one["id"].(string) == r.URL.Query().Get("incident_id") {
				list = append(list, object{"id": "1", "alert": one})
			}
		}
		answer(http.StatusOK, object{"incident_alerts": list})
	default:
		if all := a.polled(path, r.Header.Get("Authorization")); all != nil {
			answer(http.StatusOK, all)
			return
		}
		for _, one := range a.alerts {
			switch path {
			case "api.incident.io/v2/alerts/" + one["id"].(string):
				answer(http.StatusOK, object{"alert": one})
				return
			case "api.incident.io/v2/incidents/INC" + one["id"].(string):
				answer(http.StatusOK, object{"incident": a.incidentOf(one, now)})
				return
			}
		}
		for _, one := range a.incidents {
			if path == "api.pagerduty.com/incidents/"+one["id"].(string) {
				answer(http.StatusOK, object{"incident": one})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}
}

// polled answers what only polling asks for: the account of incident.io, and the lists of PagerDuty,
// which are the open incidents and what happened with each.
func (a *accounts) polled(path, credential string) object {
	switch {
	case path == "api.incident.io/v1/identity":
		return object{"identity": object{"dashboard_url": "https://app.example.com/one"}}
	case credential != "Token token="+readKey:
		return nil
	}
	list := make([]object, 0, len(a.incidents))
	for _, one := range a.incidents {
		if path == "api.pagerduty.com/log_entries" {
			list = append(list, object{"created_at": one["last_status_change_at"], "incident": one})
		} else if one["status"] == "triggered" {
			list = append(list, one)
		}
	}
	switch path {
	case "api.pagerduty.com/log_entries":
		return object{"log_entries": list, "more": false}
	case "api.pagerduty.com/incidents":
		return object{"incidents": list, "more": false}
	}
	return nil
}

func (a *accounts) incidentOf(alert object, now string) object {
	category := "live"
	if alert["status"] == "resolved" {
		category = "closed"
	}
	return object{
		"id": "INC" + alert["id"].(string), "name": "Incident", "reference": "INC-1", "visibility": "public", "mode": "standard", "created_at": now, "updated_at": now,
		"permalink": "https://app.example.com/1", "severity": object{"name": "Major"}, "incident_status": object{"category": category}, "creator": object{"alert": object{"id": alert["id"], "title": alert["title"]}},
	}
}

// told delivers what happened in the accounts.
func (w *world) told(a *accounts) {
	w.Helper()
	a.mu.Lock()
	hooks := a.hooks
	a.hooks = nil
	a.mu.Unlock()
	for _, one := range hooks {
		require.NoError(w, w.hear(w.alerts, one), one.event)
	}
}

// hear delivers a webhook to a server.
func (w *world) hear(server *alerts.Alerts, one hook) error {
	w.Helper()
	now := time.Now()
	id := fmt.Sprint(one.event, now.UnixNano())
	h := http.Header{}
	var body []byte
	if one.receiver == "incidentio" {
		body, _ = json.Marshal(object{"event_type": one.event, one.event: one.content})
		key, _ := base64.StdEncoding.DecodeString(ioSecret)
		mac := hmac.New(sha256.New, key)
		_, _ = fmt.Fprintf(mac, "%s.%d.%s", id, now.Unix(), body)
		h.Set("webhook-id", id)
		h.Set("webhook-timestamp", fmt.Sprint(now.Unix()))
		h.Set("webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	} else {
		body, _ = json.Marshal(object{"event": object{"id": id, "event_type": one.event, "occurred_at": now.UTC().Format(time.RFC3339Nano), "data": one.content}})
		mac := hmac.New(sha256.New, []byte(pdSecret))
		_, _ = mac.Write(body)
		h.Set("X-PagerDuty-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
	}
	v, err := server.Begin(one.receiver, "192.0.2.1:1234", h)
	require.NoError(w, err)
	defer v.End()
	return v.Deliver(w.Context(), h, body)
}

func (w *world) incidents() []alerts.Incident {
	w.Helper()
	list, _, err := w.alerts.Incidents(w.Context(), visible.Everything(), alerts.Filter{Limit: 100})
	require.NoError(w, err)
	slices.SortFunc(list, func(x, y alerts.Incident) int { return strings.Compare(x.Receiver, y.Receiver) })
	return list
}

// newAccounts has everything turned on for the same accounts: reading, webhooks and forwarding.
func newAccounts(t *testing.T) (*world, *accounts) { return accountsWith(t, databasetest.New(t)) }

// accountsWith leaves out the settings that are in without.
func accountsWith(t *testing.T, db *database.DB, without ...string) (*world, *accounts) {
	a := &accounts{alerts: map[string]object{}, incidents: map[string]object{}}
	w := &world{T: t, db: db, complete: true, logsReady: true}
	deps := integrationtest.NewFake(t, a).Deps()
	deps.Clock, deps.Log = time.Now, logr.Discard()
	settings := map[string]string{
		"SARTOR_ALERTMANAGER_TOKEN": amToken, "SARTOR_INCIDENTIO_SIGNING_SECRET": "whsec_" + ioSecret, "SARTOR_INCIDENTIO_API_KEY": readKey,
		"SARTOR_PAGERDUTY_SIGNING_SECRET": pdSecret, "SARTOR_PAGERDUTY_API_KEY": readKey,
		"SARTOR_INCIDENTIO_FORWARD_SOURCE_ID": ioSource, "SARTOR_INCIDENTIO_FORWARD_TOKEN": ioToken, "SARTOR_INCIDENTIO_FORWARD_API_KEY": readKey,
		"SARTOR_PAGERDUTY_FORWARD_ROUTING_KEY": pdKey,
	}
	for _, name := range without {
		delete(settings, name)
	}
	w.set = integration.Load([]integration.Provider{
		alertmanager.Provider, incidentio.Provider, pagerduty.Provider, incidentioalerts.Provider, pagerdutyevents.Provider,
	}, func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, deps)
	for _, c := range w.set.All() {
		require.NoError(t, c.Err, c.Descriptor.ID)
	}
	w.alerts = alerts.New(alerts.Options{DB: w.db, Integrations: w.set, Log: logr.Discard()})
	w.queue = New(Options{
		DB: w.db, Integrations: w.set, Log: logr.Discard(),
		Summary: troubleshoot.New(troubleshoot.Options{DB: w.db, Integrations: w.set, Alerts: w.alerts, PublicURL: "https://sartor.example.com", Log: logr.Discard()}).Summary,
	})
	w.queue.timing.patience = 0
	w.run()
	return w, a
}

func (a *accounts) events() (got []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, h := range a.hooks {
		got = append(got, h.event)
	}
	return got
}

func TestNoLoop(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(fmt.Sprint("private ", private), func(t *testing.T) {
			w, a := newAccounts(t)
			a.private = private
			alert := "public_alert."
			if private {
				alert = "private_alert."
			}
			w.fire("Checkout")
			w.run()
			assert.ElementsMatch(t, []string{"public_incident.incident_created_v2", alert + "alert_created_v1", "incident.triggered"}, a.events())
			id := w.text1("SELECT id FROM alerts")

			for range 3 {
				w.told(a)
				w.due()
				w.run()
			}
			assert.Empty(t, a.events(), "nothing is sent again")
			list, total, err := w.alerts.List(t.Context(), visible.Everything(), alerts.Filter{Limit: 100})
			require.NoError(t, err)
			require.Equal(t, 1, total, "nothing came back: %v", list)
			incidents := w.incidents()
			require.Len(t, incidents, 2, "but people see what the services made of it")
			assert.Equal(t, id, incidents[1].AlertID, "PagerDuty says what it is about")

			// The answers of the API pass the same check as the webhooks.
			go w.alerts.Run(t.Context())
			require.Eventually(t, func() bool { return w.incidents()[0].AlertID == id }, 20*time.Second, 50*time.Millisecond)
			_, total, err = w.alerts.List(t.Context(), visible.Everything(), alerts.Filter{Limit: 100})
			require.NoError(t, err)
			assert.Equal(t, 1, total)

			w.end("Checkout")
			w.run()
			assert.ElementsMatch(t, []string{alert + "alert_resolved_v1", "incident.resolved"}, a.events())
			w.told(a)
			w.run()
			assert.Empty(t, a.events())
			assert.Equal(t, "1", w.text1("SELECT count(*)::text FROM alerts"))
			assert.Equal(t, "2", w.text1("SELECT count(*)::text FROM alert_forwards"))
			assert.Equal(t, "resolved", w.incidents()[1].State)
			assert.Empty(t, w.text1("SELECT coalesce(string_agg(last_error, ''), '') FROM forward_destinations"))
		})
	}
}

// The same account is polled and gets alerts, and nothing has to reach Sartor.
func TestNoLoop_Polling(t *testing.T) {
	w, a := accountsWith(t, databasetest.New(t), "SARTOR_INCIDENTIO_SIGNING_SECRET", "SARTOR_PAGERDUTY_SIGNING_SECRET", "SARTOR_PAGERDUTY_API_KEY", "SARTOR_PAGERDUTY_FORWARD_ROUTING_KEY")
	linked := func() (got []string) {
		for _, i := range w.incidents() {
			got = append(got, i.AlertID)
		}
		return got
	}
	// polled has a server that starts, lists everything, and stops when this is so.
	polled := func(until func() bool) {
		t.Helper()
		w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'poll-incidentio'")
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			alerts.New(alerts.Options{DB: w.db, Integrations: w.set, Log: logr.Discard()}).Run(ctx)
		}()
		require.Eventually(t, func() bool {
			return w.text1("SELECT count(*)::text FROM jobs WHERE kind = 'poll-incidentio' AND run_at > now() AND leased_until IS NULL") == "1" && until()
		}, 20*time.Second, 20*time.Millisecond)
		stop()
		<-done
	}
	complete := func(n int) func() bool {
		return func() bool { return len(linked()) == n && !slices.Contains(linked(), "") }
	}
	ids := make([]string, 0, 2)
	for _, name := range []string{"Checkout", "Search"} {
		w.fire(name)
		w.run()
		ids = append(ids, w.text1("SELECT id FROM alerts WHERE title = '"+name+"'"))
	}
	a.limited = 2
	polled(func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.limited < 2 })
	assert.Equal(t, []string{"", ""}, linked(), "after too many requests, it waits")
	a.mu.Lock()
	assert.Equal(t, 1, a.lookups)
	a.limited = 0
	a.mu.Unlock()
	polled(complete(2))
	assert.ElementsMatch(t, ids, linked())

	a.mu.Lock()
	lookups, sent := a.lookups, len(a.alerts)
	a.mu.Unlock()
	for range 3 {
		polled(complete(2))
		w.due()
		w.run()
	}
	a.mu.Lock()
	assert.Equal(t, lookups, a.lookups, "what is known isn't asked again")
	assert.Equal(t, sent, len(a.alerts))
	a.mu.Unlock()
	assert.Equal(t, "2", w.text1("SELECT count(*)::text FROM alerts"), "nothing came back")
	assert.Equal(t, "2", w.text1("SELECT count(*)::text FROM alert_forwards WHERE receiver = 'incidentio'"))

	w.end("Checkout")
	w.run()
	polled(complete(2))
	assert.Equal(t, "resolved", w.text1("SELECT state FROM incidents WHERE alert_id = '"+ids[0]+"'"))
	assert.Equal(t, "firing", w.text1("SELECT state FROM incidents WHERE alert_id = '"+ids[1]+"'"))
	// It fires again: another alert there, and another incident of the same alert here.
	w.fire("Checkout")
	w.run()
	polled(complete(3))
	assert.Equal(t, "2", w.text1("SELECT count(*)::text FROM incidents WHERE alert_id = '"+ids[0]+"'"))
	assert.Equal(t, "2", w.text1("SELECT count(*)::text FROM alerts"))
	assert.Equal(t, "3", w.text1("SELECT count(*)::text FROM alert_forwards"))
}

// Both services are polled and get alerts at the same time, without webhooks and with them.
func TestNoLoop_BothPolled(t *testing.T) {
	for name, without := range map[string][]string{
		"only polling": {"SARTOR_INCIDENTIO_SIGNING_SECRET", "SARTOR_PAGERDUTY_SIGNING_SECRET"}, "with webhooks": nil,
	} {
		t.Run(name, func(t *testing.T) {
			w, a := accountsWith(t, databasetest.New(t), without...)
			linked := func(state, id string) func() bool {
				return func() bool {
					return w.text1("SELECT count(DISTINCT receiver)::text FROM incidents WHERE state = '"+state+"' AND alert_id = '"+id+"'") == "2"
				}
			}
			// round has a server that starts and reads both, and then everything that waits is sent.
			round := func(until func() bool) {
				t.Helper()
				if without == nil {
					w.told(a)
				}
				w.exec("UPDATE jobs SET run_at = now() WHERE kind LIKE 'poll-%'")
				ctx, stop := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					alerts.New(alerts.Options{DB: w.db, Integrations: w.set, Log: logr.Discard()}).Run(ctx)
				}()
				require.Eventually(t, func() bool {
					return w.text1("SELECT count(*)::text FROM jobs WHERE kind LIKE 'poll-%' AND run_at > now() AND leased_until IS NULL") == "2" && until()
				}, 20*time.Second, 20*time.Millisecond)
				stop()
				<-done
				w.due()
				w.run()
			}
			same := func(forwards string) {
				t.Helper()
				assert.Equal(t, "1", w.text1("SELECT count(*)::text FROM alerts"), "nothing came back as an alert")
				assert.Equal(t, "1", w.text1("SELECT count(DISTINCT receiver)::text FROM alerts WHERE receiver = 'alertmanager'"))
				assert.Equal(t, forwards, w.text1("SELECT count(*)::text FROM alert_forwards"), "nothing is sent again")
			}

			w.fire("Checkout")
			w.run()
			id := w.text1("SELECT id FROM alerts")
			for range 3 {
				round(linked("firing", id))
				same("2")
			}
			w.end("Checkout")
			w.run()
			round(linked("resolved", id))
			same("2")
			assert.Equal(t, "0", w.text1("SELECT count(*)::text FROM incidents WHERE state = 'firing'"))

			w.fire("Checkout")
			w.run()
			round(linked("firing", id))
			same("4")
			assert.Equal(t, "4", w.text1("SELECT count(*)::text FROM incidents WHERE alert_id = '"+id+"'"))
			assert.Equal(t, "2", w.text1("SELECT count(*)::text FROM incident_polls WHERE complete"))
			assert.Len(t, a.alerts, 2)
			assert.Len(t, a.incidents, 2)
		})
	}
}

// Alerts of others in the same account are still read, and never sent back. One that became private
// can still end.
func TestNoLoop_Others(t *testing.T) {
	w, a := newAccounts(t)
	now := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	other := object{"id": "OTHER", "title": "Another alert", "status": "firing", "deduplication_key": "shop/web", "created_at": now, "updated_at": now}
	a.hooks = []hook{{"incidentio", "public_alert.alert_created_v1", other}}
	w.told(a)
	assert.Equal(t, "1", w.text1("SELECT count(*)::text FROM alerts"))
	w.run()
	assert.Empty(t, a.events())
	assert.Empty(t, a.alerts)
	a.hooks = []hook{{"incidentio", "private_alert.alert_resolved_v1", object{"id": "OTHER"}}}
	w.told(a)
	assert.Equal(t, "resolved", w.text1("SELECT state FROM alerts"))

	// An alert of another Sartor comes back to nobody.
	foreign := object{"id": "FOREIGN", "title": "From elsewhere", "status": "firing", "deduplication_key": "sartor-alt_elsewhere-1", "created_at": now, "updated_at": now}
	a.hooks = []hook{{"incidentio", "public_alert.alert_created_v1", foreign}}
	w.told(a)
	assert.Equal(t, "1", w.text1("SELECT count(*)::text FROM alerts"))
}

// Without an answer only the link is missing. The incident is kept, and is still no alert.
func TestNoLoop_LookupFails(t *testing.T) {
	w, a := newAccounts(t)
	a.broken = true
	w.fire("Checkout")
	w.run()
	w.told(a)
	go w.alerts.Run(t.Context())
	asked := func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.refused > 0 }
	require.Eventually(t, asked, 20*time.Second, 50*time.Millisecond)
	w.due()
	w.run()
	require.Len(t, w.incidents(), 2)
	assert.Empty(t, w.incidents()[0].AlertID)
	assert.Equal(t, "firing", w.incidents()[0].State)
	assert.Empty(t, a.events())
	assert.Equal(t, "1", w.text1("SELECT count(*)::text FROM alerts"))
}

// An incident stays when its alert is deleted.
func TestIncidentLink(t *testing.T) {
	w, a := newAccounts(t)
	w.fire("Checkout")
	w.run()
	w.told(a)
	require.NotEmpty(t, w.incidents()[1].AlertID)
	w.exec("DELETE FROM alerts")
	require.Len(t, w.incidents(), 2)
	assert.Empty(t, w.incidents()[1].AlertID)
	w.run()
	assert.Contains(t, a.events(), "incident.resolved")
	assert.Contains(t, a.events(), "public_alert.alert_resolved_v1")
}

// Nothing of what Sartor sent gets in while the database comes and goes, and the service delivers
// again what wasn't saved.
func TestNoLoop_DatabaseAway(t *testing.T) {
	url := databasetest.URL(t)
	proxy := databasetest.NewProxy(t, url)
	w, a := accountsWith(t, databasetest.Connect(t, url))
	a.private = true // Nothing but the database can tell that these are from Sartor.
	w.fire("Checkout")
	w.run()
	a.mu.Lock()
	hooks := a.hooks
	a.mu.Unlock()
	require.Len(t, hooks, 3)
	behind := alerts.New(alerts.Options{DB: databasetest.Connect(t, proxy.URL), Integrations: w.set, Log: logr.Discard()})
	for _, one := range hooks {
		for n, cut := 1, true; cut; n++ {
			require.Less(t, n, 200)
			w.exec("DELETE FROM incidents")
			proxy.CutAt(n)
			err := w.hear(behind, one)
			cut = proxy.IsCut()
			proxy.Restore()
			if err != nil {
				require.NoError(t, w.hear(behind, one), "cut at message %d", n)
			}
			assert.Equal(t, "1", w.text1("SELECT count(*)::text FROM alerts"), "%s cut at message %d", one.event, n)
			switch one.event {
			case "incident.triggered":
				require.Len(t, w.incidents(), 1, "cut at message %d", n)
				assert.Equal(t, w.text1("SELECT id FROM alerts"), w.incidents()[0].AlertID, "cut at message %d", n)
			case "public_incident.incident_created_v2":
				require.Len(t, w.incidents(), 1, "cut at message %d", n)
			default:
				assert.Empty(t, w.incidents())
			}
		}
	}
	w.run()
	assert.Equal(t, "2", w.text1("SELECT count(*)::text FROM alert_forwards"))
}

// An alert that was skipped at first and sent once it got worse still records its receiver, so its
// private end is ignored after forwarding is turned off.
func TestPrivate_WorseThenOff(t *testing.T) {
	pdOff := []string{"SARTOR_PAGERDUTY_SIGNING_SECRET", "SARTOR_PAGERDUTY_API_KEY", "SARTOR_PAGERDUTY_FORWARD_ROUTING_KEY"}
	db := databasetest.New(t)
	w, a := accountsWith(t, db, pdOff...)
	a.private = true
	w.exec("DELETE FROM forward_destinations")
	w.fire("Checkout")
	w.run()
	require.Equal(t, "skipped", w.text1("SELECT state FROM alert_forwards"))
	w.fires("Checkout", "critical")
	w.run()
	require.Equal(t, "sent", w.text1("SELECT state FROM alert_forwards"))
	w.told(a)
	require.Equal(t, "1", w.text1("SELECT count(*)::text FROM alerts"))
	assert.Equal(t, "incidentio", w.text1("SELECT receiver FROM alert_forwards"))
	off, _ := accountsWith(t, db, append([]string{"SARTOR_INCIDENTIO_FORWARD_SOURCE_ID", "SARTOR_INCIDENTIO_FORWARD_TOKEN", "SARTOR_INCIDENTIO_FORWARD_API_KEY"}, pdOff...)...)
	require.NoError(t, off.hear(off.alerts, hook{"incidentio", "private_alert.alert_resolved_v1", object{"id": "ALERT1"}}))
	assert.Equal(t, "0", w.text1("SELECT count(*)::text FROM alerts WHERE receiver = 'incidentio'"))
}

// A private alert's end arriving before its begin after forwarding is turned off must never leave a
// firing alert behind, including across restarts or another replica.
func TestPrivate_LateBeginAfterOff(t *testing.T) {
	pdOff := []string{"SARTOR_PAGERDUTY_SIGNING_SECRET", "SARTOR_PAGERDUTY_API_KEY", "SARTOR_PAGERDUTY_FORWARD_ROUTING_KEY"}
	ioOff := append([]string{"SARTOR_INCIDENTIO_FORWARD_SOURCE_ID", "SARTOR_INCIDENTIO_FORWARD_TOKEN", "SARTOR_INCIDENTIO_FORWARD_API_KEY"}, pdOff...)
	for name, id := range map[string]string{"of Sartor": "ALERT1", "of others": "OTHER"} {
		t.Run(name, func(t *testing.T) {
			db := databasetest.New(t)
			w, a := accountsWith(t, db, pdOff...)
			a.private = true
			w.fire("Checkout")
			w.run()
			off1, _ := accountsWith(t, db, ioOff...)
			off2, _ := accountsWith(t, db, ioOff...)
			require.NoError(t, off1.hear(off1.alerts, hook{"incidentio", "private_alert.alert_resolved_v1", object{"id": id}}))
			require.NoError(t, off2.hear(off2.alerts, hook{"incidentio", "private_alert.alert_created_v1", object{"id": id}}))
			assert.Equal(t, "0", w.text1("SELECT count(*)::text FROM alerts WHERE receiver = 'incidentio' AND state = 'firing'"))
		})
	}
}

// A dropped end only keeps out the begin of the same alert, however late. When it fires again,
// incident.io has a new alert with another id for it, and that one counts.
func TestPrivate_NewAfterDroppedEnd(t *testing.T) {
	db := databasetest.New(t)
	pdOff := []string{"SARTOR_PAGERDUTY_SIGNING_SECRET", "SARTOR_PAGERDUTY_API_KEY", "SARTOR_PAGERDUTY_FORWARD_ROUTING_KEY"}
	w, a := accountsWith(t, db, pdOff...)
	a.private = true
	w.fire("Checkout")
	w.run()
	off, _ := accountsWith(t, db, append([]string{"SARTOR_INCIDENTIO_FORWARD_SOURCE_ID", "SARTOR_INCIDENTIO_FORWARD_TOKEN", "SARTOR_INCIDENTIO_FORWARD_API_KEY"}, pdOff...)...)
	firing := func() string {
		return w.text1("SELECT count(*)::text FROM alerts WHERE receiver = 'incidentio' AND state = 'firing'")
	}
	tell := func(event, id string) {
		require.NoError(t, off.hear(off.alerts, hook{"incidentio", "private_alert." + event, object{"id": id}}))
	}
	tell("alert_resolved_v1", "FIRST")
	w.exec("UPDATE alert_deliveries SET received_at = received_at - interval '1 day'")
	tell("alert_created_v1", "FIRST")
	assert.Equal(t, "0", firing(), "the begin came a day late")
	tell("alert_created_v1", "SECOND")
	assert.Equal(t, "1", firing(), "it fired again")
	tell("alert_resolved_v1", "SECOND")
	assert.Equal(t, "0", firing())
}
