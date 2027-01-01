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
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/visible"
)

// logService is a service for logs that has these lines, by "pod/container".
type logService struct {
	mu    sync.Mutex
	lines map[string][]string
	err   error
	// waits is true if it only answers once nobody waits any more.
	waits bool
	asks  []integration.LogQuery
	// newest sorts the lines of all containers by their time, and those of rare have a minute
	// between them instead of a second.
	newest bool
	rare   string
}

func (s *logService) Check(context.Context) error { return nil }

func (s *logService) Logs(ctx context.Context, q integration.LogQuery) (integration.LogResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asks = append(s.asks, q)
	if s.waits {
		<-ctx.Done()
		return integration.LogResult{}, fmt.Errorf("%w: %w", integration.ErrUnavailable, ctx.Err())
	}
	var out integration.LogResult
	if s.err != nil {
		return out, s.err
	}
	for _, key := range slices.Sorted(maps.Keys(s.lines)) {
		pod, container, _ := strings.Cut(key, "/")
		if !slices.Contains(q.Pods, pod) || q.Container != "" && q.Container != container {
			continue
		}
		for i, text := range s.lines[key] {
			out.Lines = append(out.Lines, integration.LogLine{Time: q.From.Add(time.Duration(i+1) * time.Second), Pod: pod, Container: container, Text: text})
			out.Redacted++
		}
	}
	if s.newest {
		// Each ends with its last line at the same time.
		end := q.From.Add(time.Hour)
		for n, l := range out.Lines {
			before := q.From.Add(time.Duration(len(s.lines[l.Pod+"/"+l.Container])) * time.Second).Sub(l.Time)
			if l.Container == s.rare {
				before *= 60
			}
			out.Lines[n].Time = end.Add(-before)
		}
		slices.SortStableFunc(out.Lines, func(a, b integration.LogLine) int { return a.Time.Compare(b.Time) })
	}
	if len(out.Lines) > q.MaxLines {
		out.Lines, out.Truncated = out.Lines[len(out.Lines)-q.MaxLines:], true
	}
	return out, nil
}

func (s *logService) set(key string, lines ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lines == nil {
		s.lines = map[string][]string{}
	}
	s.lines[key] = lines
}

func (s *logService) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// asked returns what was asked for since the last call.
func (s *logService) asked() (out []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, q := range s.asks {
		out = append(out, strings.Join(q.Pods, ",")+"/"+q.Container)
	}
	s.asks = nil
	return out
}

// services connects one with each of these names.
func (f *fixture) services(names ...string) []*logService {
	f.Helper()
	out := make([]*logService, 0, len(names))
	providers := make([]integration.Provider, 0, len(names))
	for _, name := range names {
		s := &logService{}
		out = append(out, s)
		providers = append(providers, integration.Provider{
			Descriptor: integration.Descriptor{ID: strings.ToLower(name), Name: name, Kinds: []integration.Kind{integration.Logs}},
			New:        func(integration.Env, integration.Deps) (integration.Instance, error) { return s, nil },
		})
	}
	f.Integrations = integration.Load(providers, func(string) (string, bool) { return "", false }, integration.Deps{Log: logr.Discard()})
	require.Len(f, f.sources(), len(names))
	return out
}

// later lets this time pass for the store.
func (f *fixture) later(d time.Duration) {
	before := f.now
	f.now = func() time.Time { return before().Add(d) }
}

// again runs the job of the alerts at once.
func (f *fixture) again() {
	f.Helper()
	f.exec("UPDATE jobs SET run_at = now()")
	f.work()
}

func linesOf(items []Item) (lines, size int) {
	for _, i := range items {
		lines, size = lines+len(i.Lines), size+i.size()
	}
	return lines, size
}

func numbered(from, to int) (out []string) {
	for n := from; n <= to; n++ {
		out = append(out, fmt.Sprint("line ", n))
	}
	return out
}

func sourcesOf(items []Item) (out []string) {
	for _, i := range items {
		out = append(out, i.Source+" "+i.Pod+"/"+i.Container)
	}
	return out
}

// What the agent can read never comes from a service, and the rest does.
func TestOutside_WhatTheAgentCannotRead(t *testing.T) {
	const fromLoki = "loki " + pod + "/app"
	for name, test := range map[string]struct {
		prepare string // what is different in the database
		answer  any    // of the agent
		nobody  bool   // no agent can connect to the server
		sources []string
		status  Status
		message string
	}{
		"gone":      {"", nil, false, []string{fromLoki}, Ready, ""},
		"off":       {"", refused(agentv1.QueryError_QUERY_ERROR_DISABLED), false, []string{fromLoki}, Ready, ""},
		"forbidden": {"", refused(agentv1.QueryError_QUERY_ERROR_FORBIDDEN), false, []string{fromLoki}, Ready, ""},
		"no agent":  {"DELETE FROM agents", nil, false, []string{fromLoki}, Ready, ""},
		"never":     {"UPDATE agents SET last_seen_at = NULL", nil, false, []string{fromLoki}, Ready, ""},
		"too old":   {"UPDATE agents SET capabilities = '{}'", nil, false, []string{fromLoki}, Ready, ""},
		"lost":      {"UPDATE agents SET last_seen_at = now() - interval '6 minutes'", nil, false, []string{fromLoki}, Ready, ""},
		"no agents": {"", nil, true, []string{fromLoki}, Ready, ""},

		"read": {"", []string{"from the agent"}, false, []string{"agent " + pod + "/app"}, Ready, ""},
		"slow": {
			"", refused(agentv1.QueryError_QUERY_ERROR_TIMEOUT), false, nil, Unavailable,
			"Not read: " + pod + "/app, " + pod + "/app before its last restart. The reason: Kubernetes didn't send the log in time",
		},
		"not connected here": {"", "away", false, nil, Pending, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			loki := f.services("Loki")[0]
			loki.set(pod+"/app", "from the service")
			f.template("app")
			f.alert("a", 30*time.Minute, labels(pod, "app"))
			if test.prepare != "" {
				f.exec(test.prepare)
			}
			switch {
			case test.answer == "away":
				f.cluster.turn(true)
			case test.nobody:
				f.Agents = nil
			case strings.HasPrefix(test.prepare, "UPDATE agents SET last"), strings.HasPrefix(test.prepare, "DELETE"):
				f.cluster.turn(true)
			case test.answer != nil:
				f.cluster.set(pod+"/app", test.answer)
			}
			f.work()
			logs := f.get("a")
			assert.Equal(t, test.status, logs.Status, logs.Message)
			assert.Equal(t, test.message, logs.Message)
			assert.Equal(t, test.sources, sourcesOf(logs.Items))
			if slices.Equal(test.sources, []string{fromLoki}) {
				require.Len(t, loki.asks, 1, "a deleted pod has no other log from before a restart")
				q := loki.asks[0]
				require.NoError(t, q.Validate())
				assert.Equal(t, []string{"shop", "default", "app"}, []string{q.Cluster, q.Namespace, q.Container})
				assert.Equal(t, before+after, q.To.Sub(q.From))
				assert.LessOrEqual(t, q.MaxLines, integration.MaxLogLines)
				assert.LessOrEqual(t, q.MaxBytes, integration.MaxLogBytes)
				assert.Equal(t, "from the service", logs.Items[0].Lines[0].Text)
				assert.Equal(t, 1, logs.Items[0].Redacted)
				assert.NotZero(t, logs.Items[0].ExpiresAt)
				assert.Zero(t, f.count("jobs"), "nothing is missing")
			} else {
				assert.Empty(t, loki.asked())
			}
		})
	}
}

// Without a service for logs, nothing changes for a cluster without an agent.
func TestOutside_None(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, "app"))
	f.exec("DELETE FROM agents")
	f.cluster.turn(true)
	f.work()
	assert.Equal(t, NotSupported, f.get("a").Status)
	assert.Zero(t, f.count("jobs"))
}

// Lines of a service are sealed like those of an agent, and are only in the answer.
func TestOutside_Sealed(t *testing.T) {
	f := newFixture(t)
	f.services("Loki")[0].set(pod+"/app", "text "+secret)
	f.alert("a", 30*time.Minute, labels(pod, "app"))
	f.exec("DELETE FROM agents")
	f.work()
	assert.Equal(t, "text "+secret, f.get("a").Items[0].Lines[0].Text)
	n := 0
	f.scan("SELECT count(*) FROM alert_logs WHERE position('"+secret+"'::bytea IN sealed) > 0", &n)
	assert.Zero(t, n)
	f.scan("SELECT count(*) FROM alert_logs WHERE source = 'loki' AND expires_at > now() + interval '6 days'", &n)
	assert.Equal(t, 1, n)
	assert.NotContains(t, f.output.String(), secret)
	summary, err := f.Summarize(t.Context(), "a")
	require.NoError(t, err)
	assert.Equal(t, 1, summary.Lines)
	assert.NotContains(t, summary.Message, secret)
}

// The first service with lines counts. One that fails doesn't keep the next from being asked,
// and isn't asked for more in the same try.
func TestOutside_Order(t *testing.T) {
	f := newFixture(t)
	two := f.services("ClickHouse", "Loki")
	two[1].set(pod+"/app", "one")
	two[1].set(other+"/app", "two")
	two[0].fail(fmt.Errorf("%w: https://name:hunter2@logs.example.com didn't answer", integration.ErrUnavailable))
	f.alert("a", 30*time.Minute, labels(pod, "app"), labels(other, "app"))
	f.exec("DELETE FROM agents")
	f.work()
	logs := f.get("a")
	assert.Equal(t, []string{"loki " + other + "/app", "loki " + pod + "/app"}, sourcesOf(logs.Items))
	assert.Len(t, two[0].asked(), 1)
	assert.Len(t, two[1].asked(), 2)
	assert.Contains(t, logs.Message, "ClickHouse could not be asked")
	assert.NotContains(t, logs.Message, "hunter2")
	assert.NotContains(t, f.output.String(), "hunter2")

	two[0].fail(nil)
	two[0].set(pod+"/app", "first")
	f.alert("b", 30*time.Minute, labels(pod, "app"))
	f.work()
	assert.Equal(t, []string{"clickhouse " + pod + "/app"}, sourcesOf(f.get("b").Items))
	assert.Empty(t, two[1].asked())

	// Nobody has to know that one doesn't have what the other has.
	f.alert("c", 10*time.Minute, labels(other, "app"))
	f.work()
	logs = f.get("c")
	assert.Equal(t, []string{"loki " + other + "/app"}, sourcesOf(logs.Items))
	assert.Equal(t, []string{pod + "/app", other + "/app"}, two[0].asked())
	assert.Equal(t, Ready, logs.Status)
	assert.Empty(t, logs.Message)
}

// A service that is down is asked again a minute later, and one that refuses the login
// seldom. What is there then is stored.
func TestOutside_Down(t *testing.T) {
	for name, test := range map[string]struct {
		err  error
		next time.Duration
	}{
		"down":     {integration.ErrUnavailable, time.Minute},
		"login":    {integration.ErrUnauthorized, seldom},
		"limited":  {&integration.RateLimited{After: time.Hour}, seldom},
		"rejected": {integration.ErrRejected, seldom},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			loki := f.services("Loki")[0]
			loki.fail(test.err)
			f.alert("a", 3*time.Minute, labels(pod, "app"))
			f.work()
			logs := f.get("a")
			assert.Equal(t, Gone, logs.Status)
			assert.Contains(t, logs.Message, "the pod or the container isn't there any more. Loki could not be asked: ")
			assert.Len(t, loki.asked(), 1)
			a, err := f.Find(t.Context(), visible.Everything(), "a")
			require.NoError(t, err)
			stored, err := f.stored(t.Context(), a)
			require.NoError(t, err)
			assert.WithinDuration(t, time.Now().Add(test.next), stored.outside.Next, 5*time.Second)

			loki.fail(nil)
			loki.set(pod+"/app", "now")
			f.work()
			assert.Empty(t, loki.asked(), "it isn't time yet")
			f.exec("UPDATE jobs SET run_at = now()")
			f.now = func() time.Time { return time.Now().Add(test.next + time.Second) }
			f.work()
			logs = f.get("a")
			assert.Equal(t, Ready, logs.Status, logs.Message)
			assert.Empty(t, logs.Message)
			assert.Len(t, logs.Items, 1)
			assert.Zero(t, f.count("jobs"))
		})
	}
}

// Each try for what only the agent can have doesn't ask a service that has nothing.
func TestOutside_NotAgainAndAgain(t *testing.T) {
	f := newFixture(t)
	loki := f.services("Loki")[0]
	f.cluster.set(pod+"/app", refused(agentv1.QueryError_QUERY_ERROR_TIMEOUT))
	f.alert("a", 3*time.Minute, labels(pod, "app"), labels(other, "app"))
	f.work()
	assert.Equal(t, []string{other + "/app"}, loki.asked())
	message := f.get("a").Message
	assert.Contains(t, message, "Loki has no lines of "+other+"/app")
	for range 3 {
		f.exec("UPDATE jobs SET run_at = now()")
		f.work()
		assert.Empty(t, loki.asked())
		assert.Equal(t, message, f.get("a").Message)
	}
}

// The last lines before an alert can be later in a service than the alert is here.
func TestOutside_Early(t *testing.T) {
	f := newFixture(t)
	loki := f.services("Loki")[0]
	loki.set(pod+"/app", "one")
	f.alert("a", 10*time.Second, labels(pod, "app"))
	f.work()
	assert.Len(t, f.get("a").Items[0].Lines, 1)
	assert.Equal(t, 1, f.count("jobs"))
	assert.Len(t, loki.asked(), 1)

	loki.set(pod+"/app", "one", "panic")
	f.later(settled)
	loki.fail(integration.ErrUnavailable)
	f.again()
	assert.Len(t, f.get("a").Items[0].Lines, 1, "nothing is lost when it fails")

	loki.fail(nil)
	loki.asked()
	f.later(time.Minute)
	f.again()
	logs := f.get("a")
	assert.Len(t, logs.Items[0].Lines, 2)
	assert.Equal(t, Ready, logs.Status, logs.Message)
	assert.Len(t, loki.asked(), 1)
	assert.Zero(t, f.count("jobs"), "once more is enough")
}

// Without an agent, often only the pod is known. Each container has its own log then.
func TestOutside_UnknownContainers(t *testing.T) {
	f := newFixture(t)
	loki := f.services("Loki")[0]
	loki.set(pod+"/app", "one")
	loki.set(pod+"/sidecar", slices.Repeat([]string{"a lot"}, 1000)...)
	loki.set(other+"/app", "of another pod")
	f.alert("a", 30*time.Minute, labels(pod, ""))
	f.exec("DELETE FROM agents")
	f.work()
	logs := f.get("a")
	assert.Equal(t, []string{"loki " + pod + "/sidecar"}, sourcesOf(logs.Items), "app has no line among the last ones")
	assert.Contains(t, logs.Message, "so one that writes little can be missing")
	assert.Equal(t, []string{pod + "/"}, loki.asked())

	loki.set(pod+"/sidecar", slices.Repeat([]string{"less"}, 150)...)
	f.alert("b", 30*time.Minute, labels(pod, ""))
	f.work()
	logs = f.get("b")
	assert.Equal(t, []string{"loki " + pod + "/app", "loki " + pod + "/sidecar"}, sourcesOf(logs.Items))
	assert.Len(t, logs.Items[0].Lines, 1)
	assert.Equal(t, 1, logs.Items[0].Redacted)
	assert.Equal(t, []string{pod + "/", pod + "/app", pod + "/sidecar"}, loki.asked())

	loki.set(pod+"/", "without a name")
	f.alert("c", 30*time.Minute, labels(pod, ""))
	f.work()
	assert.Contains(t, sourcesOf(f.get("c").Items), "loki "+pod+"/"+unnamed)
	assert.Zero(t, f.count("jobs"))
}

// All logs of an alert together stay within the limits, whoever has them.
func TestOutside_Room(t *testing.T) {
	f := newFixture(t)
	loki := f.services("Loki")[0]
	many := slices.Repeat([]string{"line"}, 1000)
	f.template("app", "web", "db")
	f.cluster.set(pod+"/app", many)
	for _, container := range []string{"app", "web", "db"} {
		loki.set(other+"/"+container, many...)
	}
	f.alert("a", 30*time.Minute, labels(pod, ""), labels(other, ""))
	f.work()
	lines := 0
	logs := f.get("a")
	for _, i := range logs.Items {
		lines += len(i.Lines)
	}
	assert.LessOrEqual(t, lines, integration.MaxLogLines)
	assert.Contains(t, sourcesOf(logs.Items), "agent "+pod+"/app")
}

// Without a key, a service is asked when somebody looks.
func TestOutside_Live(t *testing.T) {
	f := newFixture(t)
	f.Sealer = nil
	two := f.services("ClickHouse", "Loki")
	two[0].waits = true
	two[1].set(pod+"/app", "one")
	f.alert("a", 30*time.Minute, labels(pod, "app"))
	f.exec("DELETE FROM agents")
	began := time.Now()
	logs := f.get("a")
	assert.Less(t, time.Since(began), liveTime, "one that doesn't answer leaves time for the other")
	assert.Equal(t, []string{"loki " + pod + "/app"}, sourcesOf(logs.Items))
	assert.Contains(t, logs.Message, "ClickHouse could not be asked")
	assert.Zero(t, f.count("alert_logs"))
}

// A try for something else doesn't ask a service again that refused what was read too early.
func TestOutside_EarlyWaits(t *testing.T) {
	f := newFixture(t)
	loki := f.services("Loki")[0]
	loki.set(pod+"/app", "one")
	f.cluster.set(other+"/app", refused(agentv1.QueryError_QUERY_ERROR_TIMEOUT))
	f.alert("a", 10*time.Second, labels(pod, "app"), labels(other, "app"))
	f.work()
	require.Equal(t, []string{"loki " + pod + "/app"}, sourcesOf(f.get("a").Items))

	f.later(settled)
	loki.fail(integration.ErrUnauthorized)
	loki.asked()
	f.again()
	assert.Len(t, loki.asked(), 1)
	message := f.get("a").Message
	assert.Contains(t, message, "Loki could not be asked")
	loki.fail(nil)
	loki.set(pod+"/app", "one", "panic")
	for range 3 {
		f.later(time.Minute)
		f.again()
		assert.Empty(t, loki.asked(), "it isn't time yet")
		assert.Equal(t, message, f.get("a").Message)
	}
	f.later(seldom)
	f.again()
	assert.Len(t, loki.asked(), 1)
	logs := f.get("a")
	assert.Len(t, logs.Items[0].Lines, 2, "it isn't forgotten")
	assert.NotContains(t, logs.Message, "Loki")
	f.later(seldom)
	f.again()
	assert.Empty(t, loki.asked(), "once is enough")
}

// Lines that were there stay when a service has others later, and there is room for those.
func TestOutside_EarlyKeepsLines(t *testing.T) {
	for name, test := range map[string]struct {
		first, then int
		wants       int
		says        string
	}{
		"few":              {first: 1, then: 3, wants: 3},
		"none came":        {first: 500, then: 500, wants: 200},
		"some came":        {first: 500, then: 550, wants: 200},
		"too many came":    {first: 500, then: 800, wants: 200, says: "There was no room for all lines of " + pod + "/app that came later"},
		"room for some":    {first: 200, then: 320, wants: 200, says: "There was no room"},
		"all in the limit": {first: 150, then: 200, wants: 200},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			loki := f.services("Loki")[0]
			loki.set(pod+"/app", numbered(1, test.first)...)
			f.alert("a", 10*time.Second, labels(pod, "app"))
			f.work()
			before := f.get("a").Items[0].Lines
			require.NotEmpty(t, before)

			loki.set(pod+"/app", numbered(1, test.then)...)
			f.later(settled)
			f.again()
			logs := f.get("a")
			after := logs.Items[0].Lines
			assert.Subset(t, after, before)
			assert.Len(t, after, test.wants)
			assert.Equal(t, fmt.Sprint("line ", test.then), after[len(after)-1].Text, "the last one is there")
			assert.True(t, slices.IsSortedFunc(after, func(a, b Line) int { return a.Time.Compare(*b.Time) }))
			if test.says == "" {
				assert.NotContains(t, logs.Message, "no room")
			} else {
				assert.Contains(t, logs.Message, test.says)
				assert.True(t, logs.Items[0].Truncated)
			}
			assert.Zero(t, f.count("jobs"))
		})
	}
}

// Lines without a container count too.
func TestOutside_UnnamedRoom(t *testing.T) {
	for name, test := range map[string]struct {
		unnamed, app, web int
		rare, wants       string
	}{
		"mostly without":  {unnamed: 1000, app: 1, wants: unnamed + " 199, app 1"},
		"one that writes": {unnamed: 150, app: 50, wants: unnamed + " 150, app 50"},
		"more of another": {unnamed: 1000, app: 90, rare: "app", wants: unnamed + " 110, app 90"},
		"three":           {unnamed: 100, app: 90, web: 10, wants: unnamed + " 100, app 66, web 10"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			loki := f.services("Loki")[0]
			// The mock sorts by container, and a service by time.
			loki.newest, loki.rare = true, test.rare
			loki.set(pod+"/", slices.Repeat([]string{"without"}, test.unnamed)...)
			loki.set(pod+"/app", slices.Repeat([]string{"app"}, test.app)...)
			loki.set(pod+"/web", slices.Repeat([]string{"web"}, test.web)...)
			f.alert("a", 30*time.Minute, labels(pod, ""))
			f.exec("DELETE FROM agents")
			f.work()
			logs := f.get("a")
			got := make([]string, 0, len(logs.Items))
			for _, i := range logs.Items {
				got = append(got, fmt.Sprint(i.Container, " ", len(i.Lines)))
			}
			assert.Equal(t, test.wants, strings.Join(got, ", "))
			lines, size := linesOf(logs.Items)
			assert.LessOrEqual(t, lines, integration.MaxLogLines)
			assert.LessOrEqual(t, size, integration.MaxLogBytes)
		})
	}
}

// Whatever a service has later, no line is lost or there twice, and the room is enough.
func TestItem_After(t *testing.T) {
	const seed = 7
	random := rand.New(rand.NewPCG(seed, seed))
	start := time.Now()
	for range 20_000 {
		// Many lines have the same time and text.
		all := make([]Line, 1+random.IntN(30))
		for n := range all {
			all[n] = Line{Time: new(start.Add(time.Duration(n/(1+random.IntN(4))) * time.Second)), Text: strings.Repeat("x", 1+random.IntN(3))}
		}
		slices.SortStableFunc(all, func(a, b Line) int { return a.Time.Compare(*b.Time) })
		var then []Line // What is there at first.
		for _, l := range all {
			if random.IntN(3) > 0 {
				then = append(then, l)
			}
		}
		room := 1 + random.IntN(30)
		tail := func(lines []Line) []Line { return slices.Clone(lines[max(0, len(lines)-room):]) }
		earlier := Item{Lines: tail(then)}
		got, left := Item{Lines: tail(all)}.after(earlier, room, 1000)

		count := func(lines []Line) map[Line]int {
			out := map[Line]int{}
			for _, l := range lines {
				out[Line{Text: l.Time.String() + l.Text}]++
			}
			return out
		}
		has, had, there := count(got.Lines), count(earlier.Lines), count(all)
		for l, n := range had {
			require.GreaterOrEqual(t, has[l], n, "lost")
		}
		for l, n := range has {
			require.LessOrEqual(t, n, there[l], "twice")
		}
		require.LessOrEqual(t, len(got.Lines), room)
		require.True(t, slices.IsSortedFunc(got.Lines, func(a, b Line) int { return a.Time.Compare(*b.Time) }))
		if !left && len(all) <= room {
			require.Len(t, got.Lines, len(all))
		}
	}
}

// What a service knows later about a secret counts, also for a line that was there.
func TestItem_AfterSecret(t *testing.T) {
	const note, keyNote = "[A line was left out, because the line before it ends with the name of a secret]", "[A line was left out, because it is in a private key]"
	at := func(second int, text string) Line { return Line{Time: new(time.Unix(int64(second), 0)), Text: text} }
	texts := func(i Item) (out []string) {
		for _, l := range i.Lines {
			out = append(out, l.Text)
		}
		return out
	}
	got, left := Item{Lines: []Line{at(1, "password:"), at(2, note), at(3, "c")}}.after(Item{Lines: []Line{at(2, "hunter2"), at(3, "c")}}, 10, 1000)
	assert.Equal(t, []string{"password:", note, "c"}, texts(got))
	assert.False(t, left)
	got, _ = Item{Lines: []Line{at(1, "a"), at(2, "shown now")}}.after(Item{Lines: []Line{at(2, note)}}, 10, 1000)
	assert.Equal(t, []string{"a", "shown now"}, texts(got), "not both")
	got, left = Item{Lines: []Line{at(5, keyNote), at(6, "end")}}.after(Item{Lines: []Line{at(4, "the beginning of a key"), at(5, "more of it")}}, 10, 1000)
	assert.Equal(t, []string{keyNote, "end"}, texts(got))
	assert.True(t, left)
	got, _ = Item{Lines: []Line{at(1, "x"), at(2, note), at(3, "y")}}.after(Item{Lines: []Line{at(1, "x"), at(2, "z"), at(3, "y")}}, 3, 50)
	assert.LessOrEqual(t, got.size(), 50, "a note can be longer than the line")
}
