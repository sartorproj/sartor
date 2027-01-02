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

package alertlogs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/nodes"
	"github.com/sartorproj/sartor/internal/seal"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	secret = "S3cret"
	pod    = "web-6d5f7c9b8d-x2x4z"
	other  = "web-6d5f7c9b8d-k7k8k"
)

// cluster is an agent that has these logs, by "pod/container" or "pod/container/previous".
type cluster struct {
	mu   sync.Mutex
	logs map[string]any // the lines, a run, or an error
	asks []*agentv1.PodLogsQuery
	away bool
	// began is when the test did.
	began time.Time
}

func (c *cluster) Connected(capability string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.away || capability != agentlink.CapabilityPodLogs {
		return nil
	}
	return []string{"shop"}
}

func (c *cluster) PodLogs(ctx context.Context, name string, _ bool, q *agentv1.PodLogsQuery) (*agentv1.PodLogs, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.away || name != "shop" {
		return nil, fmt.Errorf("%w: %s", agents.ErrNotConnected, name)
	}
	c.asks = append(c.asks, q)
	key := q.GetPod() + "/" + q.GetContainer()
	if q.GetPrevious() {
		key += "/previous"
	}
	answer := c.logs[key]
	if lines, ok := answer.([]string); ok {
		answer = run{time.Minute, lines}
		if q.GetPrevious() {
			answer = run{2 * time.Minute, lines}
		}
	}
	switch v := answer.(type) {
	case *agentv1.PodLogs:
		return v, nil
	case run:
		v.ago += time.Second * time.Duration(len(v.lines))
		began := c.began.Add(-v.ago)
		out := &agentv1.PodLogs{Redacted: 1}
		skip := max(0, len(v.lines)-int(q.GetMaxLines()))
		out.Truncated = skip > 0
		for i, l := range v.lines[skip:] {
			out.Lines = append(out.Lines, &agentv1.PodLogLine{Time: timestamppb.New(began.Add(time.Duration(skip+i) * time.Second)), Text: l})
		}
		return out, nil
	case error:
		return nil, v
	case func():
		v()
		return nil, ctx.Err()
	}
	return nil, refused(agentv1.QueryError_QUERY_ERROR_NOT_FOUND)
}

func (c *cluster) set(key string, v any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs[key] = v
}

func (c *cluster) turn(away bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.away = away
}

// asked returns what was asked for since the last call.
func (c *cluster) asked() (out []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, q := range c.asks {
		out = append(out, fmt.Sprintf("%s/%s/%t", q.GetPod(), q.GetContainer(), q.GetPrevious()))
	}
	c.asks = nil
	return out
}

func refused(reason agentv1.QueryError) error {
	return &agents.QueryError{Reason: reason, Message: secret}
}

type fixture struct {
	*testing.T
	*Store

	url     string
	db      *database.DB
	id      int64
	cluster *cluster
	output  *output
}

// output is what is logged, by any goroutine.
type output struct {
	mu   sync.Mutex
	text strings.Builder
}

func (o *output) add(line string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.text.WriteString(line + "\n")
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

// run is a log that began at another time than the others.
type run struct {
	ago   time.Duration
	lines []string
}

func sealer(t *testing.T, key byte) *seal.Sealer {
	t.Helper()
	s, err := seal.New(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{key}, 32)))
	require.NoError(t, err)
	return s
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{T: t, url: databasetest.URL(t), cluster: &cluster{logs: map[string]any{}, began: time.Now()}, output: &output{}}
	f.db = databasetest.Connect(t, f.url)
	log := funcr.New(func(prefix, args string) { f.output.add(prefix + args) }, funcr.Options{Verbosity: 9})
	f.Store = New(Options{DB: f.db, Sealer: sealer(t, 1), Agents: f.cluster, Log: log})
	f.exec("INSERT INTO clusters (name) VALUES ('shop')")
	f.scan("SELECT id FROM clusters", &f.id)
	f.exec("INSERT INTO agents (cluster_id, capabilities, registered_at, last_seen_at, created_by) VALUES ($1, $2, now(), now(), '{}')",
		f.id, []string{agentlink.CapabilityPodLogs})
	return f
}

// Servers and runners log at the same time, which the race detector sees here.
func TestFixture_LogsAtOnce(t *testing.T) {
	f := newFixture(t)
	var logging sync.WaitGroup
	for range 8 {
		logging.Go(func() {
			for range 100 {
				f.Store.Log.Info("one")
				_ = f.output.String()
			}
		})
	}
	logging.Wait()
	assert.Equal(t, 800, strings.Count(f.output.String(), "\n"))
}

func (f *fixture) exec(sql string, args ...any) {
	f.Helper()
	_, err := f.db.Exec(f.Context(), sql, args...)
	require.NoError(f, err)
}

func (f *fixture) scan(sql string, into ...any) {
	f.Helper()
	require.NoError(f, f.db.Query(f.Context(), func(rows pgx.Rows) error { return rows.Scan(into...) }, sql))
}

func (f *fixture) count(table string) (n int) {
	f.Helper()
	f.scan("SELECT count(*) FROM "+table, &n)
	return n
}

// template is the workload web with these containers.
func (f *fixture) template(containers ...string) {
	f.Helper()
	list := make([]map[string]string, 0, len(containers))
	for _, c := range containers {
		list = append(list, map[string]string{"name": c})
	}
	content, err := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"containers": list, "initContainers": []map[string]string{{"name": "init"}},
	}}}})
	require.NoError(f, err)
	f.exec("INSERT INTO cluster_objects (cluster_id, api_group, kind, namespace, name, version, hash, content, memory) VALUES ($1, 'apps', 'Deployment', 'default', 'web', '1', '', $2, '[]')",
		f.id, string(content))
}

// alert adds a firing one that is as old as this, with a signal for each of the labels.
func (f *fixture) alert(id string, age time.Duration, signals ...map[string]string) {
	f.Helper()
	f.exec(`INSERT INTO alerts (id, receiver, group_key, cluster_id, namespace, api_group, kind, name, state, severity, title, opened_at, last_seen_at)
		VALUES ($1, 'r', sha256($1::text::bytea), $2, 'default', 'apps', 'Deployment', 'web', 'firing', 'critical', 't', now() - $3::interval, now())`, id, f.id, age)
	started := time.Now().Add(-age)
	for i, labels := range signals {
		content, err := json.Marshal(labels)
		require.NoError(f, err)
		f.exec(`INSERT INTO alert_signals (alert_id, fingerprint, state, severity, title, labels, starts_at, last_seen_at)
			VALUES ($1, $2, 'firing', 'critical', 't', $3, $4, now())`, id, fmt.Sprint(i), string(content), started)
	}
}

func (f *fixture) get(id string) Logs {
	f.Helper()
	a, err := f.Find(f.Context(), visible.Everything(), id)
	require.NoError(f, err)
	logs, err := f.Logs(f.Context(), a)
	require.NoError(f, err)
	assert.NotContains(f, logs.Message, secret, "what the agent says isn't shown")
	return logs
}

// work does all jobs that are due, once.
func (f *fixture) work() {
	f.Helper()
	ids, err := f.due(f.Context())
	require.NoError(f, err)
	if len(ids) == 0 {
		return
	}
	var keys []string
	require.NoError(f, f.db.Query(f.Context(), func(rows pgx.Rows) error {
		var key string
		err := rows.Scan(&key)
		keys = append(keys, key)
		return err
	}, "SELECT key FROM jobs WHERE kind = $1 AND run_at <= now() ORDER BY key", jobKind))
	for _, key := range keys {
		require.NoError(f, jobs.Now(f.Context(), f.db, jobKind, key, jobTime, f.job))
		f.exec("UPDATE jobs SET run_at = now() + interval '1 minute' WHERE key = $1", key) // as a pool does
	}
}

func labels(pod, container string) map[string]string {
	l := map[string]string{"namespace": "default", "alertname": "PodCrashLooping"}
	if pod != "" {
		l["pod"] = pod
	}
	if container != "" {
		l["container"] = container
	}
	return l
}

func names(items []Item) (out []string) {
	for _, i := range items {
		out = append(out, fmt.Sprintf("%s/%s/%t", i.Pod, i.Container, i.Previous))
	}
	return out
}

func TestStore(t *testing.T) {
	f := newFixture(t)
	f.template("app", "proxy")
	f.alert("a", time.Minute, labels(pod, ""))
	assert.Equal(t, Logs{Status: Pending}, f.get("a"))
	f.cluster.set(pod+"/app/previous", []string{"panic: " + secret})
	f.cluster.set(pod+"/app", []string{"starting", "ready"})
	f.cluster.set(pod+"/proxy", []string{})
	f.work()
	assert.Equal(t, []string{pod + "/app/false", pod + "/app/true", pod + "/proxy/false", pod + "/proxy/true"}, f.cluster.asked())

	logs := f.get("a")
	assert.Equal(t, Ready, logs.Status)
	assert.Equal(t, "Wrote nothing in this time: "+pod+"/proxy", logs.Message, "it doesn't say that all is well")
	require.Equal(t, []string{pod + "/app/true", pod + "/app/false", pod + "/proxy/false"}, names(logs.Items))
	assert.Equal(t, "panic: "+secret, logs.Items[0].Lines[0].Text)
	assert.NotNil(t, logs.Items[0].Lines[0].Time)
	assert.Equal(t, sourceAgent, logs.Items[0].Source)
	assert.Equal(t, 1, logs.Items[0].Redacted)
	assert.WithinDuration(t, time.Now().Add(Kept), logs.Items[0].ExpiresAt, time.Minute)

	summary, err := f.Summarize(t.Context(), "a")
	require.NoError(t, err)
	assert.Equal(t, 3, summary.Lines)
	assert.Equal(t, Ready, summary.Status)
	assert.WithinDuration(t, time.Now().Add(Kept), summary.ExpiresAt, time.Minute)

	assert.Zero(t, f.count("jobs"), "it is done")
	var inClear bool
	f.scan("SELECT bool_or(position('panic'::bytea IN sealed) > 0) FROM alert_logs", &inClear)
	assert.False(t, inClear)
	assert.NotContains(t, f.output.String(), secret)
	f.work()
	assert.Empty(t, f.cluster.asked(), "it is read once")

	// It ends, and what was read stays. It fires again, and is read again.
	f.exec("UPDATE alerts SET state = 'resolved', ended_at = now()")
	assert.Equal(t, Ready, f.get("a").Status)
	f.exec("UPDATE alerts SET state = 'firing', ended_at = NULL, generation = 2")
	assert.Equal(t, Pending, f.get("a").Status)
	f.cluster.set(pod+"/app/previous", []string{"another"})
	f.work()
	assert.Equal(t, "another", f.get("a").Items[0].Lines[0].Text)
	var generations int
	f.scan("SELECT count(DISTINCT generation) FROM alert_logs", &generations)
	assert.Equal(t, 1, generations)

	// Another key can't open it, and neither can another alert.
	f.Sealer = sealer(t, 2)
	assert.Equal(t, Logs{Status: Unavailable, Message: otherKey}, f.get("a"))
	f.Sealer = sealer(t, 1)
	f.alert("b", time.Minute, labels(pod, ""))
	f.exec("UPDATE alerts SET generation = 2 WHERE id = 'b'")
	f.exec("UPDATE alert_logs SET alert_id = 'b'")
	assert.Equal(t, Logs{Status: Unavailable, Message: otherKey}, f.get("b"))

	_, err = f.Find(t.Context(), visible.Exactly([]string{"bank"}), "a")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = f.Find(t.Context(), visible.Exactly([]string{"shop"}), "a")
	require.NoError(t, err)
	_, err = f.Summarize(t.Context(), "nothing")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestStore_Missing(t *testing.T) {
	running := []string{"x"}
	for name, test := range map[string]struct {
		logs    map[string]any
		status  Status
		message string
		items   int
		again   bool
	}{
		"gone": {nil, Gone, "Not read: " + pod + "/app, " + other + "/app. The reason: the pod or the container isn't there any more", 0, false},
		"one gone": {
			map[string]any{other + "/app": running}, Partial, "Not read: " + pod + "/app. The reason: the pod or the container isn't there any more", 1, false,
		},
		"forbidden": {
			map[string]any{pod + "/app": refused(agentv1.QueryError_QUERY_ERROR_FORBIDDEN)}, NotAllowed,
			"The agent has no permission to read logs in this namespace", 0, true,
		},
		"off": {
			map[string]any{pod + "/app": refused(agentv1.QueryError_QUERY_ERROR_DISABLED)}, Off,
			"Reading logs is turned off in the agent, for all namespaces or for this one", 0, true,
		},
		"slow": {
			map[string]any{pod + "/app": refused(agentv1.QueryError_QUERY_ERROR_TIMEOUT), other + "/app": running}, Partial,
			"Not read: " + pod + "/app, " + pod + "/app before its last restart. The reason: Kubernetes didn't send the log in time", 1, true,
		},
		"not started": {
			map[string]any{
				pod + "/app":   &agents.QueryError{Reason: agentv1.QueryError_QUERY_ERROR_NOT_FOUND, Message: agentlink.PodLogsNotStarted},
				other + "/app": running,
			}, Partial, "Not read: " + pod + "/app. The reason: the container hasn't started, so it has no log", 1, true,
		},
		"none started": {
			map[string]any{
				pod + "/app":   &agents.QueryError{Reason: agentv1.QueryError_QUERY_ERROR_NOT_FOUND, Message: agentlink.PodLogsNotStarted},
				other + "/app": &agents.QueryError{Reason: agentv1.QueryError_QUERY_ERROR_NOT_FOUND, Message: agentlink.PodLogsNotStarted},
			}, Partial, "Not read: " + pod + "/app, " + other + "/app. The reason: the container hasn't started, so it has no log", 0, true,
		},
		"disconnected in the middle": {
			map[string]any{pod + "/app": running, other + "/app": agents.ErrNotConnected}, Partial,
			"Not read: " + other + "/app, " + other + "/app before its last restart. The reason: the agent of the cluster is not connected to the server that asked it", 1, true,
		},
		"unreachable": {
			map[string]any{pod + "/app": refused(agentv1.QueryError_QUERY_ERROR_UNREACHABLE), other + "/app": refused(agentv1.QueryError_QUERY_ERROR_UNREACHABLE)},
			Unavailable, "Not read: " + pod + "/app, " + pod + "/app before its last restart, " + other + "/app, " + other +
				"/app before its last restart. The reason: Kubernetes didn't send the log", 0, true,
		},
		"too many": {map[string]any{pod + "/app": refused(agentv1.QueryError_QUERY_ERROR_TOO_MANY)}, Unavailable, "The agent was asked for too many logs in a short time", 0, true},
		"strange": {
			map[string]any{pod + "/app": refused(agentv1.QueryError_QUERY_ERROR_TOO_LARGE), other + "/app": fmt.Errorf("bad %s", secret)},
			NotSupported, "Not read: " + pod + "/app, " + other + "/app. The reason: the agent didn't answer with a log", 0, false,
		},
		"old agent": {map[string]any{pod + "/app": agents.ErrNoCapability}, AgentTooOld, "The agent of the cluster can't read logs", 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.template("app")
			f.alert("a", time.Minute, labels(pod, ""), labels(other, ""))
			for key, v := range test.logs {
				f.cluster.set(key, v)
			}
			f.work()
			logs := f.get("a")
			assert.Equal(t, test.status, logs.Status)
			assert.Equal(t, test.message, logs.Message)
			assert.Len(t, logs.Items, test.items)
			assert.Equal(t, test.again, f.count("jobs") > 0, "tried again")
			assert.NotContains(t, f.output.String(), secret)
		})
	}
}

// What an agent has sent is kept when it goes away, and only the rest is asked for later.
func TestStore_Again(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""), labels(other, ""))
	f.cluster.set(pod+"/app", []string{"one"})
	f.cluster.set(other+"/app/previous", agents.ErrNotConnected)
	f.work()
	assert.Equal(t, Partial, f.get("a").Status)
	f.cluster.asked()
	f.work()
	assert.Empty(t, f.cluster.asked(), "it isn't due")

	due := func() { f.exec("UPDATE jobs SET run_at = now()") }
	due()
	f.cluster.turn(true)
	f.work()
	assert.Equal(t, 1, f.count("jobs"), "it waits for the agent")
	f.cluster.turn(false)
	f.cluster.set(pod+"/app", []string{"not this"})
	f.cluster.set(other+"/app/previous", nil)
	f.cluster.set(other+"/app", []string{"two"})
	f.work()
	assert.Equal(t, []string{pod + "/app/true", other + "/app/false", other + "/app/true"}, f.cluster.asked())
	logs := f.get("a")
	assert.Equal(t, Ready, logs.Status)
	require.Len(t, logs.Items, 2)
	assert.Equal(t, "two", logs.Items[0].Lines[0].Text)
	assert.Equal(t, "one", logs.Items[1].Lines[0].Text)
	assert.Zero(t, f.count("jobs"))

	// An alert that ends, is deleted or gets too old isn't looked at any more.
	for name, sql := range map[string]string{
		"ended":   "UPDATE alerts SET state = 'resolved', ended_at = now() WHERE id = $1",
		"deleted": "DELETE FROM alerts WHERE id = $1",
		"old":     "UPDATE alert_signals SET starts_at = now() - interval '7 hours' WHERE alert_id = $1",
	} {
		f.alert(name, time.Minute, labels(pod, ""))
		_, err := f.due(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, f.count("jobs"), name)
		f.exec(sql, name)
		f.work()
		assert.Zero(t, f.count("jobs"), name)
		assert.Empty(t, f.cluster.asked(), name)
	}
	assert.Equal(t, NotRecorded, f.get("ended").Status)
	assert.Equal(t, NotRecorded, f.get("old").Status)
}

// Logs were deleted only if they can have been stored for the start that the alert has now.
func TestStore_Deleted(t *testing.T) {
	const (
		day     = 24 * time.Hour
		deleted = "Logs are deleted after 7 days"
		never   = "Logs are only read while an alert is firing, and none were stored before it ended"
		late    = "Nobody read the logs in the 6 hours after the alert began"
		ended   = "UPDATE alerts SET state = 'resolved', ended_at = now() - interval '1 hour'"
		over    = "UPDATE alert_signals SET state = 'resolved'"
		again   = "UPDATE alerts SET generation = 2"
		since   = "UPDATE alert_signals SET starts_at = now() - interval '7 hours'"
		watched = "INSERT INTO alert_watches (alert_id, seen, place, generation, started_at, wait_until) SELECT id, '', '', generation, now() - interval '%s', now() FROM alerts"
	)
	for name, test := range map[string]struct {
		age     time.Duration
		changes []string
		status  Status
		message string
	}{
		"it ended long ago":                     {20 * day, []string{over, "UPDATE alerts SET state = 'resolved', ended_at = now() - interval '8 days'"}, Gone, deleted},
		"it fired for long and just ended":      {8 * day, []string{over, ended}, Gone, deleted},
		"it fires for long":                     {8 * day, nil, Gone, deleted},
		"it is new and ended":                   {2 * day, []string{over, ended}, NotRecorded, never},
		"it fired again and ended":              {8 * day, []string{over, again, ended, fmt.Sprintf(watched, "2 hours")}, NotRecorded, never},
		"it fired again, ended, and is unknown": {8 * day, []string{over, again, ended}, NotRecorded, never},
		"it fired again long ago and ended":     {20 * day, []string{over, again, ended, fmt.Sprintf(watched, "8 days")}, Gone, deleted},
		"it fires again":                        {8 * day, []string{again, since}, NotRecorded, late},
		"what is known is of the time before":   {8 * day, []string{fmt.Sprintf(watched, "8 days"), again, since}, NotRecorded, late},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.alert("a", test.age, labels(pod, ""))
			for _, sql := range test.changes {
				f.exec(sql)
			}
			logs := f.get("a")
			assert.Equal(t, test.status, logs.Status)
			assert.Equal(t, test.message, logs.Message)
		})
	}
}

// recorded is a pod of web that the agent sent something about.
func (f *fixture) recorded(pod string) {
	f.Helper()
	f.exec(`INSERT INTO cluster_changes (cluster_id, change_id, at, kind, object_group, object_kind, object_namespace, object_name, workload_group, workload_kind, workload_name)
		VALUES ($1, gen_random_uuid(), now(), 'kubernetesEvent', '', 'Pod', 'default', $2, 'apps', 'Deployment', 'web')`, f.id, pod)
}

// A workload can be created again with the same name. The pod before is known first.
func TestStore_CreatedAgain(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels("", ""))
	f.recorded(pod)
	due := func() { f.exec("UPDATE jobs SET run_at = now()"); f.work() }
	f.work()
	assert.Equal(t, Gone, f.get("a").Status)
	assert.Equal(t, []string{pod + "/app/false"}, f.cluster.asked())
	require.Equal(t, 1, f.count("jobs"), "tried again")
	f.recorded(other)
	f.cluster.set(other+"/app", []string{"one"})
	due()
	assert.Equal(t, "one", f.get("a").Items[0].Lines[0].Text)
	assert.Equal(t, Partial, f.get("a").Status)
	assert.Zero(t, f.count("jobs"), "the other one doesn't come back")

	f.cluster.set(other+"/app", nil)
	f.alert("b", 45*time.Minute, labels("", ""))
	f.work()
	assert.Equal(t, 1, f.count("jobs"))
	f.exec("UPDATE alert_signals SET starts_at = now() - interval '1 hour' WHERE alert_id = 'b'")
	due()
	assert.Zero(t, f.count("jobs"))
	assert.Equal(t, Gone, f.get("b").Status)

	// The pod that the alert names is the one that matters.
	f.alert("c", time.Minute, labels(pod, ""))
	f.work()
	assert.Equal(t, Gone, f.get("c").Status)
	assert.Zero(t, f.count("jobs"))
}

// Asking for pods that are gone takes reads of the agent, and looking for an unknown one doesn't.
func TestResult_Again(t *testing.T) {
	gone := &result{recorded: true, problems: []problem{{reason: reasonGone}}}
	unknown := &result{why: "none is known", recorded: true}
	for _, test := range []struct {
		r     *result
		since time.Duration
		next  time.Duration
	}{
		{gone, 0, time.Minute},
		{gone, 10 * time.Minute, time.Minute},
		{gone, 11 * time.Minute, 10 * time.Minute},
		{gone, 49 * time.Minute, 10 * time.Minute},
		{gone, 50 * time.Minute, 0},
		{unknown, 11 * time.Minute, time.Minute},
		{unknown, 58 * time.Minute, time.Minute},
		{unknown, 59 * time.Minute, 0},
		{&result{problems: gone.problems}, 0, 0},
	} {
		assert.Equal(t, test.next, test.r.again(test.since), "%v after %s", test.r, test.since)
	}
	assert.Equal(t, time.Minute, reasonUnknown.again, "it stays the same")
}

// What was read stays when a later try finds less.
func TestStore_FindsLess(t *testing.T) {
	slow := refused(agentv1.QueryError_QUERY_ERROR_TIMEOUT)
	text := func(f *fixture) (out []string) {
		for _, i := range f.get("a").Items {
			for _, l := range i.Lines {
				out = append(out, fmt.Sprintf("%t %s", i.Previous, l.Text))
			}
		}
		return out
	}
	start := func(t *testing.T) *fixture {
		f := newFixture(t)
		f.template("app")
		f.alert("a", time.Minute, labels("", ""))
		f.recorded(pod)
		return f
	}
	due := func(f *fixture) { f.exec("UPDATE jobs SET run_at = now()"); f.work() }

	t.Run("no pod is known any more", func(t *testing.T) {
		f := start(t)
		f.recorded(other)
		f.cluster.set(pod+"/app", []string{"one"})
		f.cluster.set(other+"/app", slow)
		f.work()
		before := f.get("a").Items
		f.exec("DELETE FROM cluster_changes")
		due(f)
		logs := f.get("a")
		assert.Equal(t, before, logs.Items, "also when they are deleted")
		assert.Equal(t, Partial, logs.Status)
		assert.Contains(t, logs.Message, "none is known")
		assert.Equal(t, 1, f.count("jobs"))
		f.exec("DELETE FROM cluster_objects")
		f.recorded(other)
		due(f)
		assert.Equal(t, before, f.get("a").Items)
		assert.Contains(t, f.get("a").Message, "names no container")
	})
	t.Run("pods are deleted", func(t *testing.T) {
		f := start(t)
		f.recorded(other)
		f.cluster.set(pod+"/app", []string{"one"})
		f.cluster.set(other+"/app", slow)
		f.work()
		f.cluster.set(pod+"/app", nil)
		f.cluster.set(other+"/app", nil)
		due(f)
		assert.Equal(t, []string{"false one"}, text(f))
		assert.Equal(t, Partial, f.get("a").Status)
	})
	t.Run("the log after a restart is shorter", func(t *testing.T) {
		f := start(t)
		f.cluster.set(pod+"/app", run{5 * time.Minute, []string{"1", "2", "3"}})
		f.cluster.set(pod+"/app/previous", slow)
		f.work()
		assert.Equal(t, []string{"false 1", "false 2", "false 3"}, text(f))
		f.cluster.set(pod+"/app/previous", run{5*time.Minute - time.Second, []string{"3", "4"}})
		f.cluster.set(pod+"/app", run{time.Minute, []string{"5"}})
		due(f)
		assert.Equal(t, []string{"true 1", "true 2", "true 3", "true 4", "false 5"}, text(f))
	})
	t.Run("there is no room for more", func(t *testing.T) {
		f := start(t)
		lines := make([]string, integration.MaxLogLines)
		for i := range lines {
			lines[i] = fmt.Sprint(i)
		}
		f.cluster.set(pod+"/app", run{5 * time.Minute, lines[:len(lines)-1]})
		f.cluster.set(pod+"/app/previous", slow)
		f.work()
		require.Len(t, text(f), len(lines)-1)
		f.cluster.set(pod+"/app/previous", run{5*time.Minute - time.Second, lines})
		f.cluster.set(pod+"/app", run{time.Minute, []string{"after"}})
		due(f)
		assert.Len(t, text(f), len(lines))
		assert.Contains(t, f.get("a").Message, "Not read: "+pod+"/app. The reason: that would be too much")
	})
	t.Run("it restarts once more", func(t *testing.T) {
		f := start(t)
		f.cluster.set(pod+"/app", refused(agentv1.QueryError_QUERY_ERROR_TOO_LARGE))
		f.cluster.set(pod+"/app/previous", run{5 * time.Minute, []string{"1", "2"}})
		f.recorded(other)
		f.cluster.set(other+"/app", slow)
		f.work()
		assert.Equal(t, []string{"true 1", "true 2"}, text(f))
		f.cluster.set(pod+"/app/previous", run{2 * time.Minute, []string{"3"}})
		due(f)
		assert.Equal(t, []string{"true 1", "true 2", "true 3"}, text(f))
	})
}

// The pod and the containers of a workload that was just created are known a moment later.
func TestStore_NewWorkload(t *testing.T) {
	f := newFixture(t)
	f.alert("a", time.Minute, labels("", ""))
	due := func() { f.exec("UPDATE jobs SET run_at = now()") }
	f.work()
	assert.Equal(t, NotSupported, f.get("a").Status)
	assert.Contains(t, f.get("a").Message, "names no pod")
	assert.Equal(t, 1, f.count("jobs"), "tried again")
	f.recorded(pod)
	due()
	f.work()
	assert.Contains(t, f.get("a").Message, "names no container")
	assert.Equal(t, 1, f.count("jobs"), "tried again")
	f.template("app")
	f.cluster.set(pod+"/app", []string{"one"})
	due()
	f.work()
	assert.Equal(t, Ready, f.get("a").Status)
	assert.Equal(t, "one", f.get("a").Items[0].Lines[0].Text)
	assert.Zero(t, f.count("jobs"))

	// It isn't looked for forever.
	f.exec("DELETE FROM cluster_changes")
	f.alert("b", 58*time.Minute, labels("", ""))
	f.work()
	assert.Equal(t, 1, f.count("jobs"))
	f.exec("UPDATE alert_signals SET starts_at = now() - interval '1 hour' WHERE alert_id = 'b'")
	due()
	f.work()
	assert.Zero(t, f.count("jobs"))
	assert.Equal(t, NotSupported, f.get("b").Status)
	f.work()
	assert.Zero(t, f.count("jobs"))
}

// A container can restart between two reads, and then its log is the previous one.
func TestStore_Restarts(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	text := func(id string) (out []string) {
		for _, i := range f.get(id).Items {
			for _, l := range i.Lines {
				out = append(out, fmt.Sprintf("%s/%t %s", i.Pod[len(i.Pod)-5:], i.Previous, l.Text))
			}
		}
		return out
	}
	again := func() { f.exec("UPDATE jobs SET run_at = now()"); f.work() }
	slow := refused(agentv1.QueryError_QUERY_ERROR_TIMEOUT)

	// Between two attempts.
	f.alert("a", time.Minute, labels(pod, ""), labels(other, ""))
	f.cluster.set(pod+"/app", run{5 * time.Minute, []string{"run 1"}})
	f.cluster.set(other+"/app", slow)
	f.work()
	assert.Equal(t, []string{"x2x4z/false run 1"}, text("a"))
	f.cluster.set(pod+"/app/previous", run{5*time.Minute - time.Second, []string{"run 1", "run 1 crashed"}})
	f.cluster.set(pod+"/app", run{time.Minute, []string{"run 2"}})
	f.cluster.set(other+"/app", []string{"ok"})
	again()
	assert.Equal(t, Ready, f.get("a").Status)
	assert.Equal(t, []string{"k7k8k/false ok", "x2x4z/true run 1", "x2x4z/true run 1 crashed", "x2x4z/false run 2"}, text("a"))

	// Between the reads of one attempt.
	f.alert("b", time.Minute, labels(pod, ""))
	f.cluster.set(pod+"/app", []string{"run 2"})
	restarts := &restarting{cluster: f.cluster}
	restarts.then = func() {
		f.cluster.set(pod+"/app/previous", run{time.Minute - time.Second, []string{"run 2", "run 2 crashed"}})
		f.cluster.set(pod+"/app", run{0, []string{"run 3"}})
	}
	f.Agents = restarts
	f.work()
	f.Agents = f.cluster
	assert.Equal(t, []string{"x2x4z/true run 2", "x2x4z/true run 2 crashed", "x2x4z/false run 3"}, text("b"))

	// While it waits for a restart, Kubernetes returns the same log for both.
	f.cluster.asked()
	f.alert("c", time.Minute, labels(pod, ""))
	f.cluster.set(pod+"/app", run{time.Minute, []string{"crashed"}})
	f.cluster.set(pod+"/app/previous", run{time.Minute, []string{"crashed"}})
	f.work()
	assert.Len(t, f.cluster.asked(), 2)
	assert.Equal(t, []string{"x2x4z/true crashed"}, text("c"))
	assert.Equal(t, Logs{Status: Ready, Message: "Not started again after its last restart: " + pod + "/app"},
		Logs{Status: f.get("c").Status, Message: f.get("c").Message})

	// If only the previous one is there, both are read again, and it stays if that fails.
	f.alert("d", time.Minute, labels(pod, ""))
	f.cluster.set(pod+"/app", refused(agentv1.QueryError_QUERY_ERROR_FORBIDDEN))
	f.work()
	assert.Empty(t, text("d"))
	f.cluster.set(pod+"/app", refused(agentv1.QueryError_QUERY_ERROR_NOT_FOUND))
	again()
	assert.Equal(t, []string{"x2x4z/true crashed"}, text("d"))

	// It can't be read again after the restart.
	f.alert("e", time.Minute, labels(pod, ""))
	f.cluster.set(pod+"/app", []string{"run 4"})
	f.cluster.set(pod+"/app/previous", refused(agentv1.QueryError_QUERY_ERROR_UNREACHABLE))
	f.work()
	assert.Equal(t, []string{"x2x4z/false run 4"}, text("e"))
	f.cluster.set(pod+"/app/previous", run{time.Minute, []string{"run 4"}})
	f.cluster.set(pod+"/app", slow)
	again()
	logs := f.get("e")
	assert.Equal(t, Partial, logs.Status)
	assert.Contains(t, logs.Message, "Not read: "+pod+"/app. The reason: Kubernetes didn't send the log in time")
	assert.Equal(t, []string{"x2x4z/true run 4"}, text("e"))
	f.cluster.set(pod+"/app", run{0, []string{"run 5"}})
	again()
	assert.Equal(t, []string{"x2x4z/true run 4", "x2x4z/false run 5"}, text("e"))
}

// restarting calls then after the first read.
type restarting struct {
	*cluster
	then func()
}

func (r *restarting) PodLogs(ctx context.Context, name string, background bool, q *agentv1.PodLogsQuery) (*agentv1.PodLogs, error) {
	logs, err := r.cluster.PodLogs(ctx, name, background, q)
	if r.then != nil {
		r.then()
		r.then = nil
	}
	return logs, err
}

// An alert can fire again or be deleted while its logs are read.
func TestStore_Meanwhile(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""))
	f.alert("b", time.Minute, labels(other, ""))
	f.cluster.set(pod+"/app", func() {
		_, _ = f.db.Exec(context.Background(), "UPDATE alerts SET generation = 2 WHERE id = 'a'")
	})
	f.cluster.set(other+"/app", func() { _, _ = f.db.Exec(context.Background(), "DELETE FROM alerts WHERE id = 'b'") })
	f.work()
	assert.Zero(t, f.count("alert_logs"))
	f.cluster.set(pod+"/app", []string{"new"})
	f.work()
	assert.Equal(t, "new", f.get("a").Items[0].Lines[0].Text)
}

// An alert can end and fire again after a server took its job. That job isn't done forever.
func TestStore_FiresAgainAfterLease(t *testing.T) {
	const again = "UPDATE alerts SET generation = 2"
	take := func(f *fixture, sql string) {
		f.Helper()
		_, err := f.due(f.Context())
		require.NoError(f, err)
		require.NoError(f, jobs.Now(f.Context(), f.db, jobKind, "a", jobTime, func(ctx context.Context, lease *jobs.Lease) error {
			f.exec(sql)
			return f.job(ctx, lease)
		}))
	}
	start := func(t *testing.T) *fixture {
		f := newFixture(t)
		f.template("app")
		f.alert("a", time.Minute, labels(pod, ""))
		f.cluster.set(pod+"/app", []string{"one"})
		return f
	}
	t.Run("before it is read", func(t *testing.T) {
		f := start(t)
		take(f, again)
		assert.Equal(t, Ready, f.get("a").Status)
		assert.Zero(t, f.count("jobs"))
		f.cluster.asked()
		f.work()
		assert.Empty(t, f.cluster.asked())
	})
	t.Run("and ends", func(t *testing.T) {
		f := start(t)
		take(f, again+", state = 'resolved', ended_at = now()")
		assert.Zero(t, f.count("jobs"))
		assert.Empty(t, f.cluster.asked())
	})
	t.Run("while it is read", func(t *testing.T) {
		f := start(t)
		f.cluster.set(pod+"/app", func() {
			_, _ = f.db.Exec(context.Background(), again)
			_, _ = f.db.Exec(context.Background(), "UPDATE jobs SET version = '2', run_at = now() WHERE key = 'a'")
		})
		take(f, "SELECT 1")
		assert.Equal(t, 1, f.count("jobs WHERE version = '2'"), "the job of the new time stays")
		f.cluster.set(pod+"/app", []string{"two"})
		f.work()
		assert.Equal(t, "two", f.get("a").Items[0].Lines[0].Text)
		assert.Zero(t, f.count("jobs"))
	})
}

// move says that the alert is about the workload api in another namespace from now on.
const move = "UPDATE alerts SET namespace = 'bank', name = 'api' WHERE id = 'a'"

func (f *fixture) move() error {
	return f.db.InTx(context.Background(), func(tx pgx.Tx) error {
		changes := &pgx.Batch{}
		Forget(changes, []string{"a"}, func() { changes.Queue(move) })
		return tx.SendBatch(context.Background(), changes).Close()
	})
}

// waits returns when a transaction waits for another one.
func (f *fixture) waits() {
	f.Helper()
	require.Eventually(f, func() (waits bool) {
		f.scan("SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')", &waits)
		return waits
	}, 10*time.Second, 5*time.Millisecond)
}

// Jobs are added and removed in the same order, whichever alert was first.
func TestForget_WhileAdding(t *testing.T) {
	for _, ids := range [][]string{{"a", "b"}, {"b", "a"}} {
		f := newFixture(t)
		for _, id := range ids {
			f.alert(id, time.Minute, labels(pod, ""))
			f.exec("INSERT INTO jobs (kind, key, cluster_id, version) VALUES ($1, $2, $3, '0')", jobKind, id, f.id)
		}
		added := make(chan error, 1)
		require.NoError(t, f.db.InTx(t.Context(), func(tx pgx.Tx) error {
			changes := &pgx.Batch{}
			Forget(changes, []string{"b", "a"}, func() {})
			for i, q := range changes.QueuedQueries {
				if _, err := tx.Exec(t.Context(), q.SQL, q.Arguments...); err != nil {
					return err
				}
				if i == 0 {
					go func() { _, err := f.due(context.Background()); added <- err }()
					f.waits()
				}
			}
			return nil
		}))
		require.NoError(t, <-added)
	}
}

// Cleaning up waits for nobody, so nobody can wait for it in turn.
func TestCleanup_LeavesOutWhatIsUsed(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"a", "b"} {
		f.alert(id, time.Minute, labels(pod, ""))
		f.exec("INSERT INTO jobs (kind, key, cluster_id, version) VALUES ($1, $2, $3, '1')", jobKind, id, f.id)
		f.exec(`INSERT INTO alert_logs (alert_id, pod, container, previous, generation, source, sealed, line_count, truncated, redacted, expires_at)
			VALUES ($1, '', '', false, 1, 'agent', '', 1, false, 0, now() - interval '1 minute')`, id)
	}
	f.exec("UPDATE alerts SET state = 'resolved', ended_at = now()")
	clean := func() {
		f.exec("DELETE FROM jobs WHERE kind = $1", Cleanup().Name)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); jobs.NewRunner(f.db, f.Store.Log).Run(ctx, Cleanup()) }()
		assert.Eventually(t, func() bool {
			return f.count("jobs WHERE kind = 'alert-logs-cleanup' AND run_at > now() AND leased_until IS NULL") == 1
		}, 10*time.Second, 5*time.Millisecond)
		cancel()
		<-done
	}
	require.NoError(t, f.db.InTx(t.Context(), func(tx pgx.Tx) error {
		changes := &pgx.Batch{}
		Forget(changes, []string{"a"}, func() {})
		if err := tx.SendBatch(t.Context(), changes).Close(); err != nil {
			return err
		}
		clean()
		assert.Equal(t, 1, f.count("alert_logs"))
		assert.Equal(t, 1, f.count("jobs WHERE kind = 'alert-logs'"))
		return nil
	}))
	assert.Zero(t, f.count("alert_logs"))
	assert.Zero(t, f.count("jobs WHERE kind = 'alert-logs'"))
}

// An alert moves while its logs are saved. The move waits and then deletes them.
func TestForget_WhileSaving(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""))
	a, err := f.Find(t.Context(), visible.Everything(), "a")
	require.NoError(t, err)
	_, err = f.due(t.Context())
	require.NoError(t, err)
	moved := make(chan error, 1)
	require.NoError(t, jobs.Now(t.Context(), f.db, jobKind, "a", jobTime, func(ctx context.Context, lease *jobs.Lease) error {
		return lease.InTx(ctx, func(tx pgx.Tx) error {
			go func() { moved <- f.move() }()
			f.waits()
			return f.save(ctx, tx, a, &result{})
		})
	}))
	require.NoError(t, <-moved)
	assert.Zero(t, f.count("alert_logs"))
	assert.Zero(t, f.count("jobs"))
}

// A server adds the job for the cluster where the alert was a moment ago.
func TestStore_JobOfOldCluster(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""))
	f.exec("INSERT INTO clusters (name) VALUES ('west')")
	f.exec("INSERT INTO agents (cluster_id, created_by) SELECT id, '{}' FROM clusters WHERE name = 'west'")
	f.exec("INSERT INTO jobs (kind, key, cluster_id, version) SELECT $1, 'a', id, '1' FROM clusters WHERE name = 'west'", jobKind)
	_, err := f.due(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, f.count(fmt.Sprintf("jobs WHERE cluster_id = %d", f.id)))
}

// The server of the old cluster takes the job before the one of the new cluster corrects it.
func TestStore_OldClusterTakesJob(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""))
	f.cluster.set(pod+"/app", []string{"of web"})
	f.exec("INSERT INTO clusters (name) VALUES ('west')")
	f.exec("INSERT INTO agents (cluster_id, created_by) SELECT id, '{}' FROM clusters WHERE name = 'west'")
	f.exec("INSERT INTO jobs (kind, key, cluster_id, version) SELECT $1, 'a', id, '1' FROM clusters WHERE name = 'west'", jobKind)
	old := New(f.Options)
	old.Agents = &cluster{away: true}
	require.NoError(t, jobs.Now(t.Context(), f.db, jobKind, "a", jobTime, old.job))
	assert.Zero(t, f.count("jobs"))
	assert.Zero(t, f.count("alert_logs"))
	f.work()
	assert.Equal(t, "of web", f.get("a").Items[0].Lines[0].Text)
}

func TestForget(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""))
	f.alert("b", time.Minute, labels(other, ""))
	f.cluster.set(pod+"/app", []string{"of web"})
	f.cluster.set(other+"/app", []string{"of b"})
	f.work()
	before, err := f.Find(t.Context(), visible.Everything(), "a")
	require.NoError(t, err)
	require.NoError(t, f.move())
	assert.Equal(t, Pending, f.get("a").Status)
	assert.Equal(t, "of b", f.get("b").Items[0].Lines[0].Text)
	f.work()
	assert.Equal(t, 1, f.count("alert_logs WHERE alert_id = 'a'"), "it was read again")
	assert.NotEqual(t, Pending, f.get("a").Status)
	logs, err := f.Logs(t.Context(), before)
	require.NoError(t, err)
	assert.Equal(t, Pending, logs.Status, "who found it before doesn't get what is there now")
}

func TestStore_MovesMeanwhile(t *testing.T) {
	for name, sql := range map[string]string{
		"namespace":  move,
		"kind":       "UPDATE alerts SET kind = 'StatefulSet'",
		"no cluster": "UPDATE alerts SET cluster_id = NULL, namespace = '', api_group = '', kind = '', name = ''",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.template("app", "proxy")
			f.alert("a", time.Minute, labels(pod, ""))
			f.cluster.set(pod+"/app", []string{"of web"})
			f.cluster.set(pod+"/proxy", func() { _, _ = f.db.Exec(context.Background(), sql) })
			f.work()
			assert.Zero(t, f.count("alert_logs"))
		})
	}
}

func TestStore_LiveMoves(t *testing.T) {
	f := newFixture(t)
	f.Sealer = nil
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""))
	f.cluster.set(pod+"/app", []string{"of web"})
	require.Len(t, f.get("a").Items, 1)
	f.exec(move)
	assert.Empty(t, f.get("a").Items)
}

func TestStore_Limits(t *testing.T) {
	f := newFixture(t)
	f.template("a", "b", "c", "d", "e", "f")
	many := make([]map[string]string, 0, 5)
	for _, c := range "bcdfg" {
		p := "web-6d5f7c9b8d-xxxx" + string(c)
		many = append(many, labels(p, ""))
		for _, container := range "abcdef" {
			f.cluster.set(p+"/"+string(container), slices.Repeat([]string{"x"}, 500))
		}
	}
	f.alert("a", time.Minute, many...)
	f.work()
	assert.Len(t, f.cluster.asked(), maxReads)
	logs := f.get("a")
	assert.Equal(t, Partial, logs.Status)
	assert.Contains(t, logs.Message, "and 13 more. The reason: that would be too much")
	assert.Contains(t, logs.Message, "Only 3 of 5 pods were read")
	assert.Contains(t, logs.Message, "Only 5 of 6 containers were read")
	n := 0
	for _, i := range logs.Items {
		n += len(i.Lines)
	}
	assert.LessOrEqual(t, n, 200)
	assert.Greater(t, n, 150, "most of the room is used")

	// What the others leave is for the one that wrote more.
	f.cluster.set(pod+"/a", slices.Repeat([]string{"x"}, 500))
	f.alert("more", time.Minute, labels(pod, ""))
	f.work()
	assert.Len(t, f.cluster.asked(), 2*maxContainers+1)
	logs = f.get("more")
	require.Len(t, logs.Items, 1)
	assert.Len(t, logs.Items[0].Lines, 200)
	assert.True(t, logs.Items[0].Truncated)
	f.cluster.set(pod+"/a", nil)

	// The time is that around the start.
	f.alert("b", 2*time.Hour, labels(pod, "a"))
	f.work()
	require.Len(t, f.cluster.asks, 2)
	q := f.cluster.asks[1]
	assert.WithinDuration(t, time.Now().Add(-2*time.Hour-before), q.GetSince().AsTime(), time.Minute)
	assert.Equal(t, 30*time.Minute, q.GetUntil().AsTime().Sub(q.GetSince().AsTime()))
	assert.EqualValues(t, 200, q.GetMaxLines(), "what the first one didn't need")
	assert.EqualValues(t, 64<<10, q.GetMaxBytes())
}

// What an earlier try read counts too, and stays.
func TestStore_LimitsOverTries(t *testing.T) {
	again := func(f *fixture) { f.exec("UPDATE jobs SET run_at = now()"); f.work() }
	slow := refused(agentv1.QueryError_QUERY_ERROR_TIMEOUT)
	pods := func(items []Item) int {
		found := map[string]bool{}
		for _, i := range items {
			found[i.Pod] = true
		}
		return len(found)
	}
	t.Run("logs", func(t *testing.T) {
		f := newFixture(t)
		f.template("a", "b", "c", "d", "e")
		f.alert("a", time.Minute, labels(pod, ""), labels(other, ""))
		for _, c := range "abcde" {
			f.cluster.set(pod+"/"+string(c), []string{"one"})
			f.cluster.set(pod+"/"+string(c)+"/previous", []string{"before"})
			f.cluster.set(other+"/"+string(c), []string{"two"})
			f.cluster.set(other+"/"+string(c)+"/previous", []string{"before"})
		}
		f.cluster.set(other+"/a/previous", slow)
		f.work()
		before := f.get("a").Items
		require.Len(t, before, 11)
		f.cluster.asked()
		f.cluster.set(other+"/a/previous", []string{"before"})
		again(f)
		assert.Len(t, f.cluster.asked(), 1)
		logs := f.get("a")
		assert.Len(t, logs.Items, maxReads)
		assert.Subset(t, names(logs.Items), names(before))
		assert.Equal(t, Partial, logs.Status)
		assert.Contains(t, logs.Message, "The reason: that would be too much")
		assert.Zero(t, f.count("jobs"))
	})
	t.Run("pods", func(t *testing.T) {
		f := newFixture(t)
		f.template("app")
		f.alert("a", time.Minute, labels("", ""))
		f.recorded(pod)
		f.cluster.set(pod+"/app", []string{"one"})
		f.cluster.set(pod+"/app/previous", slow)
		f.work()
		require.Len(t, f.get("a").Items, 1)
		for _, c := range "bcd" {
			f.recorded("web-6d5f7c9b8d-xxxx" + string(c))
			f.cluster.set("web-6d5f7c9b8d-xxxx"+string(c)+"/app", []string{"two"})
		}
		again(f)
		logs := f.get("a")
		assert.Equal(t, maxPods, pods(logs.Items))
		assert.Contains(t, names(logs.Items), pod+"/app/false")
		assert.Equal(t, Partial, logs.Status)
		assert.Contains(t, logs.Message, "web-6d5f7c9b8d-xxxxb/app. The reason: that would be too much")
	})
}

// Lines that are all from before the alert are shown, and the message says so.
func TestStore_BeforeStart(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", 30*time.Minute, labels(pod, ""), labels(other, ""))
	early := &agentv1.PodLogs{Truncated: true, BeforeStart: true, Lines: []*agentv1.PodLogLine{
		{Time: timestamppb.New(time.Now().Add(-40 * time.Minute)), Text: "early"},
	}}
	const message = "Too much in the log to read up to the start of the alert, so all lines are from before it: " + pod + "/app"
	f.cluster.set(pod+"/app", early)
	f.cluster.set(other+"/app", agents.ErrNotConnected)
	f.work()
	require.NotEmpty(t, f.cluster.asks)
	for _, q := range f.cluster.asks {
		assert.WithinDuration(t, time.Now().Add(-30*time.Minute), q.GetStart().AsTime(), time.Minute)
	}
	assert.Equal(t, []string{pod + "/app/false", pod + "/app/true", other + "/app/false"}, f.cluster.asked(), "more of these lines isn't worth a read")
	logs := f.get("a")
	assert.Equal(t, Partial, logs.Status)
	assert.Contains(t, logs.Message, message)

	// It stays so when only the others are read again.
	f.cluster.set(other+"/app", []string{"one"})
	f.exec("UPDATE jobs SET run_at = now()")
	f.work()
	assert.Equal(t, []string{pod + "/app/true", other + "/app/false", other + "/app/true"}, f.cluster.asked())
	logs = f.get("a")
	assert.Equal(t, Partial, logs.Status)
	assert.Equal(t, message, logs.Message)
	require.Len(t, logs.Items, 2)
	assert.False(t, logs.Items[0].BeforeStart)
	assert.True(t, logs.Items[1].BeforeStart)
	assert.Equal(t, "early", logs.Items[1].Lines[0].Text)
	summary, err := f.Summarize(t.Context(), "a")
	require.NoError(t, err)
	assert.Equal(t, Partial, summary.Status)
	assert.Equal(t, message, summary.Message)

	// And without a key.
	f.Sealer = nil
	f.cluster.set(other+"/app", nil)
	f.alert("live", 30*time.Minute, labels(pod, ""))
	logs = f.get("live")
	assert.Equal(t, Logs{Status: Partial, Message: message}, Logs{Status: logs.Status, Message: logs.Message})
}

// Without a key, logs are read when somebody asks for them, and not kept.
func TestStore_Live(t *testing.T) {
	f := newFixture(t)
	f.Sealer = nil
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""))
	f.cluster.set(pod+"/app", []string{"one"})
	f.Store.Run(t.Context()) // It ends at once.
	logs := f.get("a")
	assert.Equal(t, Ready, logs.Status)
	require.Len(t, logs.Items, 1)
	assert.Zero(t, logs.Items[0].ExpiresAt)
	assert.Zero(t, f.count("alert_logs"))
	summary, err := f.Summarize(t.Context(), "a")
	require.NoError(t, err)
	assert.Equal(t, NotRecorded, summary.Status)
	assert.Contains(t, summary.Message, seal.KeyVariable)
	assert.Len(t, f.cluster.asked(), 2)
	f.get("a")
	assert.Empty(t, f.cluster.asked(), "it is still in memory")
	f.lives = lives{}
	f.cluster.turn(true)
	assert.Equal(t, Unavailable, f.get("a").Status, "it is connected to another server")
	f.exec("UPDATE alerts SET state = 'lost', ended_at = now()")
	f.cluster.turn(false)
	assert.Equal(t, NotRecorded, f.get("a").Status, "only firing ones are read")
}

// Those who ask at the same time wait for one read, and other alerts for their turn.
func TestStore_LiveAtOnce(t *testing.T) {
	f := newFixture(t)
	f.Sealer = nil
	f.template("app")
	var now, most, reads int
	var mu sync.Mutex
	f.Agents = slowAgents{f.cluster, func() func() {
		mu.Lock()
		defer mu.Unlock()
		now++
		reads++
		most = max(most, now)
		return func() { mu.Lock(); now--; mu.Unlock() }
	}}
	f.cluster.set(pod+"/app", []string{"one"})
	const alerts = 5
	var asking sync.WaitGroup
	for i := range alerts {
		id := fmt.Sprint(i)
		f.alert(id, time.Minute, labels(pod, ""))
		a, err := f.Find(t.Context(), visible.Everything(), id)
		require.NoError(t, err)
		for range 4 {
			asking.Go(func() {
				logs, err := f.Logs(t.Context(), a)
				assert.NoError(t, err)
				assert.Equal(t, Ready, logs.Status)
			})
		}
	}
	asking.Wait()
	assert.Equal(t, 2*alerts, reads, "the current log and the previous one, once for each alert")
	assert.LessOrEqual(t, most, livePerCluster)

	// Somebody who leaves doesn't stop it for the others.
	f.alert("left", time.Minute, labels(pod, ""))
	a, err := f.Find(t.Context(), visible.Everything(), "left")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = f.Logs(ctx, a)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, Ready, f.get("left").Status)

	// One that fires again is read again.
	f.exec("UPDATE alerts SET generation = 2 WHERE id = 'left'")
	f.cluster.set(pod+"/app", []string{"two"})
	assert.Equal(t, "two", f.get("left").Items[0].Lines[0].Text)
}

// slowAgents calls begin for each read, and what that returns after it.
type slowAgents struct {
	*cluster
	begin func() func()
}

func (s slowAgents) PodLogs(ctx context.Context, name string, background bool, q *agentv1.PodLogsQuery) (*agentv1.PodLogs, error) {
	defer s.begin()()
	time.Sleep(5 * time.Millisecond)
	return s.cluster.PodLogs(ctx, name, background, q)
}

func TestStore_WithoutLogs(t *testing.T) {
	f := newFixture(t)
	f.alert("a", time.Minute, labels(pod, ""))
	for _, test := range []struct {
		sql    string
		status Status
	}{
		{"UPDATE agents SET closed_at = now()", Unavailable},
		{"UPDATE agents SET capabilities = '{}'", AgentTooOld},
		{"UPDATE agents SET last_seen_at = NULL", Unavailable},
		{"DELETE FROM agents", NotSupported},
		{"UPDATE alerts SET state = 'resolved', ended_at = now()", NotRecorded},
		{"UPDATE alerts SET opened_at = now() - interval '8 days'; UPDATE alert_signals SET state = 'resolved'", Gone},
		{"UPDATE alerts SET name = '', kind = '', unmatched = 'No label'", NoWorkload},
	} {
		for sql := range strings.SplitSeq(test.sql, "; ") {
			f.exec(sql)
		}
		logs := f.get("a")
		assert.Equal(t, test.status, logs.Status, test.sql)
		assert.NotEmpty(t, logs.Message)
	}
}

// Two servers read the logs of an alert once.
func TestRun(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.cluster.set(pod+"/app", []string{"one"})
	second := New(Options{DB: f.db, Sealer: f.Sealer, Agents: f.cluster, Log: f.Store.Log.WithName("second")})
	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	running.Go(func() { f.Store.Run(ctx) })
	running.Go(func() { second.Run(ctx) })
	defer func() { cancel(); running.Wait() }()
	for i := range 6 {
		f.alert(fmt.Sprint(i), time.Minute, labels(pod, ""))
	}
	assert.EventuallyWithT(t, func(t *assert.CollectT) {
		n := 0
		assert.NoError(t, f.db.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&n) }, "SELECT count(*) FROM alert_logs WHERE pod = ''"))
		assert.Equal(t, 6, n)
	}, 40*time.Second, 100*time.Millisecond)
	assert.Len(t, f.cluster.asked(), 12)
}

func TestCleanup(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.cluster.set(pod+"/app", []string{"one"})
	f.alert("a", time.Minute, labels(pod, ""))
	f.alert("b", time.Minute, labels(pod, ""))
	f.work()
	f.exec("UPDATE alert_logs SET expires_at = now() WHERE alert_id = 'a'")
	assert.NotEqual(t, Ready, f.get("a").Status, "it isn't shown, also before it is deleted")
	f.alert("c", time.Minute, labels(pod, ""))
	_, err := f.due(t.Context())
	require.NoError(t, err)
	f.exec("DELETE FROM alerts WHERE id = 'c'")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); jobs.NewRunner(f.db, f.Store.Log).Run(ctx, Cleanup()) }()
	assert.Eventually(t, func() bool {
		var logs, left int
		err := f.db.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&logs, &left) },
			"SELECT (SELECT count(*) FROM alert_logs), (SELECT count(*) FROM jobs WHERE key = 'c')")
		return err == nil && logs == 2 && left == 0
	}, 20*time.Second, 50*time.Millisecond)
	cancel()
	<-done
}

// What an earlier try read is deleted before the rest. Without it, the rest isn't complete.
func TestStore_ExpiresInParts(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""), labels(other, ""))
	f.cluster.set(pod+"/app", []string{"one", "two"})
	f.cluster.set(other+"/app", agents.ErrNotConnected)
	f.work()
	f.exec("UPDATE alert_logs SET read_at = read_at - interval '5 hours'")
	f.cluster.set(other+"/app", []string{"three"})
	f.exec("UPDATE jobs SET run_at = now()")
	f.work()
	summary := func() Summary {
		s, err := f.Summarize(t.Context(), "a")
		require.NoError(t, err)
		return s
	}
	assert.Equal(t, Ready, f.get("a").Status)
	assert.Equal(t, Ready, summary().Status)
	assert.Equal(t, 3, summary().Lines)
	var first time.Duration
	f.scan("SELECT max(expires_at) - min(expires_at) FROM alert_logs", &first)
	assert.InDelta(t, 5, first.Hours(), 0.1, "trying again keeps nothing longer")

	f.exec("UPDATE alert_logs SET expires_at = now() WHERE pod = $1", pod)
	const message = "Logs are deleted after 7 days, and these already are: " + pod + "/app"
	check := func() {
		logs, s := f.get("a"), summary()
		assert.Equal(t, []string{other + "/app/false"}, names(logs.Items))
		assert.Equal(t, Logs{Status: Partial, Message: message}, Logs{Status: logs.Status, Message: logs.Message})
		assert.Equal(t, Summary{Status: Partial, Message: message, Lines: 1}, Summary{Status: s.Status, Message: s.Message, Lines: s.Lines})
	}
	check()
	f.exec("DELETE FROM alert_logs WHERE pod = $1", pod)
	check()

	f.exec("UPDATE alert_logs SET expires_at = now() WHERE pod <> ''")
	logs, s := f.get("a"), summary()
	assert.Equal(t, Logs{Status: Gone, Message: "Logs are deleted after 7 days"}, logs)
	assert.Equal(t, Gone, s.Status)
	assert.Zero(t, s.Lines)
}

func TestTarget(t *testing.T) {
	f := newFixture(t)
	target := func(id string) (target, string) {
		t.Helper()
		a, err := f.Find(t.Context(), visible.Everything(), id)
		require.NoError(t, err)
		out, why, err := f.targetOf(t.Context(), a)
		require.NoError(t, err)
		return out, why
	}
	f.alert("a", time.Minute, labels("", ""))
	_, why := target("a")
	assert.Contains(t, why, "names no pod")
	assert.Contains(t, why, "knows more with --record-changes or --collect-nodes")
	f.exec("INSERT INTO recorders (cluster_id) VALUES ($1)", f.id)
	_, why = target("a")
	assert.Contains(t, why, "with --record-changes or --collect-nodes", "it was turned off again")
	f.exec("UPDATE recorders SET recording_since = now()")
	_, why = target("a")
	assert.Contains(t, why, "knows more with --collect-nodes")
	f.exec("UPDATE agents SET collectors = $1", `[{"capability": "`+agentlink.CapabilityNodes+`", "kind": "Pod", "state": "ready"}]`)
	_, why = target("a")
	assert.NotContains(t, why, "--")
	f.exec("DELETE FROM recorders")
	_, why = target("a")
	assert.Contains(t, why, "knows more with --record-changes")
	assert.NotContains(t, why, "--collect-nodes")
	f.alert("b", time.Minute, labels(pod, ""))
	_, why = target("b")
	assert.Contains(t, why, "names no container")
	f.alert("c", time.Minute, labels(pod, "side"))
	got, _ := target("c")
	assert.Equal(t, []string{"side"}, got.containers, "there is no template to compare it with")

	f.template("app", "proxy")
	for id, test := range map[string]struct {
		labels map[string]string
		pods   []string
	}{
		"exporter":       {map[string]string{"namespace": "default", "pod": "kube-state-metrics-6d5f7c9b8d-x2x4z", "container": "kube-state-metrics"}, nil},
		"other":          {labels("web-api-6d5f7c9b8d-x2x4z", "app"), nil},
		"elsewhere":      {map[string]string{"namespace": "kube-system", "pod": pod}, nil},
		"path":           {labels("web-../../secrets", "app"), nil},
		"unknown":        {labels(pod, "nothing"), []string{pod}},
		"measured":       {map[string]string{"namespace": "monitoring", "pod": "x", "exported_namespace": "default", "exported_pod": pod, "exported_container": "proxy"}, []string{pod}},
		"init container": {labels(pod, "init"), []string{pod}},
	} {
		f.alert(id, time.Minute, test.labels)
		got, _ := target(id)
		assert.Equal(t, test.pods, got.pods, id)
		switch id {
		case "measured":
			assert.Equal(t, []string{"proxy"}, got.containers)
		case "init container":
			assert.Equal(t, []string{"init"}, got.containers)
		case "unknown":
			assert.Equal(t, []string{"app", "proxy"}, got.containers)
		}
	}

	// Without a pod in the labels, it is one that is known to have trouble.
	at := time.Now()
	w := nodes.NewWriter()
	require.NoError(t, w.Add(&agentv1.NodeFacts{
		Owners: []*agentv1.PodOwner{
			{Group: "apps", Kind: "ReplicaSet", Name: "web-1", WorkloadGroup: "apps", WorkloadKind: "Deployment", WorkloadName: "web"},
			{Group: "apps", Kind: "ReplicaSet", Name: "db-1", WorkloadGroup: "apps", WorkloadKind: "Deployment", WorkloadName: "db"},
		},
		Pods: []*agentv1.NodePod{
			{Namespace: "default", Name: "fine", Owner: 1, Ready: true}, {Namespace: "default", Name: "waiting", Owner: 1},
			{Namespace: "default", Name: "db", Owner: 2}, {Namespace: "other", Name: "elsewhere", Owner: 1}, {Namespace: "default", Name: "alone"},
			{Namespace: "default", Name: "restarted", Owner: 1, Ready: true},
		},
	}))
	facts, err := w.Finish()
	require.NoError(t, err)
	f.exec("INSERT INTO node_snapshots (cluster_id, collected_at, partial, facts) VALUES ($1, $2, false, $3)", f.id, at, facts)
	got, _ = target("a")
	assert.Equal(t, []string{"waiting"}, got.pods)
	event := func(pod string, age time.Duration) {
		f.exec(`INSERT INTO cluster_changes (cluster_id, change_id, at, kind, object_group, object_kind, object_namespace, object_name, workload_group, workload_kind, workload_name)
			VALUES ($1, gen_random_uuid(), $2, 'kubernetesEvent', '', 'Pod', 'default', $3, 'apps', 'Deployment', 'web')`, f.id, at.Add(-age), pod)
	}
	event("deleted", time.Second)
	event("restarted", time.Minute)
	event("yesterday", 24*time.Hour)
	got, _ = target("a")
	assert.Equal(t, []string{"restarted", "waiting", "deleted"}, got.pods)
}

// The pods that something was recorded of are deleted, and the one after them works.
func TestStore_Replaced(t *testing.T) {
	for _, deleted := range [][]string{{pod}, {pod, "web-6d5f7c9b8d-bbbbb", "web-6d5f7c9b8d-ccccc", "web-6d5f7c9b8d-ddddd"}} {
		f := newFixture(t)
		f.template("app")
		f.alert("a", time.Minute, labels("", ""))
		for _, pod := range deleted {
			f.recorded(pod)
		}
		f.work()
		assert.Equal(t, Gone, f.get("a").Status)
		require.Equal(t, 1, f.count("jobs"), "tried again")

		w := nodes.NewWriter()
		require.NoError(t, w.Add(&agentv1.NodeFacts{
			Owners: []*agentv1.PodOwner{{Group: "apps", Kind: "Deployment", Name: "web"}},
			Pods:   []*agentv1.NodePod{{Namespace: "default", Name: other, Owner: 1, Ready: true}},
		}))
		facts, err := w.Finish()
		require.NoError(t, err)
		f.exec("INSERT INTO node_snapshots (cluster_id, collected_at, partial, facts) VALUES ($1, now(), false, $2)", f.id, facts)
		f.cluster.set(other+"/app", []string{"one"})
		f.exec("UPDATE jobs SET run_at = now()")
		f.work()
		logs := f.get("a")
		assert.Equal(t, Partial, logs.Status)
		require.Len(t, logs.Items, 1)
		assert.Equal(t, other, logs.Items[0].Pod)
		assert.Zero(t, f.count("jobs"))
	}
}

// Of a workload whose pods all work, those are read, and nodes that can't be read stop nothing.
func TestTarget_WorkingPods(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels("", ""))
	a, err := f.Find(t.Context(), visible.Everything(), "a")
	require.NoError(t, err)
	w := nodes.NewWriter()
	require.NoError(t, w.Add(&agentv1.NodeFacts{
		Owners: []*agentv1.PodOwner{{Group: "apps", Kind: "Deployment", Name: "web"}},
		Pods:   []*agentv1.NodePod{{Namespace: "default", Name: "fine", Owner: 1, Ready: true}},
	}))
	facts, err := w.Finish()
	require.NoError(t, err)
	f.exec("INSERT INTO node_snapshots (cluster_id, collected_at, partial, facts) VALUES ($1, now(), false, $2)", f.id, facts)
	got, _, err := f.targetOf(t.Context(), a)
	require.NoError(t, err)
	assert.Equal(t, []string{"fine"}, got.pods)

	f.exec("UPDATE node_snapshots SET facts = 'broken'")
	got, why, err := f.targetOf(t.Context(), a)
	require.NoError(t, err)
	assert.Empty(t, got.pods)
	assert.Contains(t, why, "names no pod")
	assert.Contains(t, f.output.String(), "Could not read the pods of a cluster")
}

// A database that fails is an error, and never looks like an alert without logs.
func TestStore_DatabaseFails(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""))
	f.cluster.set(pod+"/app", []string{"one"})
	a, err := f.Find(t.Context(), visible.Everything(), "a")
	require.NoError(t, err)

	f.exec("ALTER TABLE alert_logs RENAME TO away")
	_, err = f.Logs(t.Context(), a)
	require.Error(t, err)
	_, err = f.Summarize(t.Context(), "a")
	require.Error(t, err)
	require.Error(t, f.job(t.Context(), &jobs.Lease{Key: "a", Cluster: f.id}))
	assert.Empty(t, f.cluster.asked(), "nothing is read that can't be stored")
	f.exec("ALTER TABLE away RENAME TO alert_logs")

	f.exec("ALTER TABLE cluster_objects RENAME TO away")
	_, _, err = f.targetOf(t.Context(), a)
	require.Error(t, err)
	f.Sealer = nil
	_, err = f.Logs(t.Context(), a)
	require.Error(t, err)
}

func TestSummarize_OtherKey(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""))
	f.cluster.set(pod+"/app", []string{"one"})
	f.work()
	f.Sealer = sealer(t, 2)
	summary, err := f.Summarize(t.Context(), "a")
	require.NoError(t, err)
	assert.Equal(t, Summary{Status: Unavailable, Message: otherKey}, summary)
}

func TestCreates(t *testing.T) {
	long := strings.Repeat("long-", 11) + "web" // 58
	for _, test := range []struct {
		group, kind, name, pod string
		want                   bool
	}{
		{"apps", "Deployment", "web", pod, true},
		{"apps", "Deployment", "web", "web-api-6d5f7c9b8d-x2x4z", false},
		{"apps", "Deployment", "web", "web", false},
		{"apps", "Deployment", "web", "web-x2x4z", false},
		{"argoproj.io", "Rollout", "web", pod, true},
		{"apps", "StatefulSet", "web", "web-12", true},
		{"apps", "StatefulSet", "web", "web-api-0", false},
		{"apps", "DaemonSet", "web", "web-x2x4z", true},
		{"batch", "Job", "web", "web-x2x4z", true},
		{"batch", "Job", "web", "web-0-x2x4z", true},
		{"batch", "CronJob", "web", "web-29012345-x2x4z", true},
		{"batch", "CronJob", "web", "web-x2x4z", false},
		{"example.com", "Kafka", "web", "web-broker-0", true},
		{"example.com", "Kafka", "web", "other-0", false},
		{"apps", "Deployment", long, long + "x2x4z", true},
		{"apps", "Deployment", long + "more", long + "x2x4z", true},
		{"apps", "Deployment", long[:50], long[:50] + "-6d5f7c9" + "x2x4z", true},
		{"apps", "Deployment", long[:50], long + "x2x4z", false},
		{"apps", "StatefulSet", long + "more", long + "x2x4z", false},
	} {
		assert.Equal(t, test.want, creates(test.group, test.kind, test.name, test.pod), "%s %s", test.kind, test.pod)
	}
}
