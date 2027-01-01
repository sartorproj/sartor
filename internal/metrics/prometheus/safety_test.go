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

package prometheus

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/sartorproj/sartor/internal/metrics"
)

func TestSafetyQueries(t *testing.T) {
	sel, err := newPodSelector("example-namespace", Workload{Kind: KindDeployment, Name: strings.Repeat("a", 63), Cluster: "example-cluster"}, "cluster")
	require.NoError(t, err)
	usage, state, oom := safetyQueries(sel, 7*24*time.Hour, false)
	for _, q := range append([]string{usage, state}, oom...) {
		_, err := metricsql.Parse(q)
		require.NoError(t, err, q)
		assert.Contains(t, q, "[7d:5m]")
		// VictoriaMetrics rejects queries above 16 KiB by default.
		assert.Less(t, len(q), 16<<10)
	}
}

func safetyServer(t *testing.T, usage, state, oom []sample) (*Client, *[]string) {
	t.Helper()
	var queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.Form.Get("query")
		queries = append(queries, q)
		switch {
		case strings.Contains(q, sigThrottled):
			writeVector(w, usage...)
		case strings.Contains(q, sigOOMKills):
			writeVector(w, oom...)
		case strings.Contains(q, `"`+sigRestarts+`"`):
			writeVector(w, state...)
		default:
			writeVector(w)
		}
	}))
	t.Cleanup(server.Close)
	c, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)
	return c, &queries
}

func signal(container, name, value string) sample {
	return sample{labels: map[string]string{"container": container, signalLabel: name}, value: value}
}

func TestClient_GetSafetySignals(t *testing.T) {
	workload := Workload{Kind: KindDeployment, Name: "example-api"}
	killed := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	c, queries := safetyServer(t,
		[]sample{signal("app", sigThrottled, "41.5"), signal("app", sigOldest, "1767000000"), signal("idle", sigThrottled, "NaN")},
		[]sample{
			signal("app", sigRestarts, "4"), signal("app", sigTerminations, "10"), signal("app", sigOOMPossible, "2"),
			signal("app", sigCPULimit, "1.5"), signal("app", sigRequests, "100"),
			signal("events", sigOOMEvents, "2"), signal("events", sigRestarts, "0"),
			signal("steady", sigRestarts, "0"), signal("steady", sigCPULimit, "1"),
			signal("no-reasons", sigRestarts, "2"),
			signal("unlimited", sigRequests, "100"), signal("unlimited", sigRestarts, "0"),
		},
		[]sample{signal("app", sigOOMKills, "3"), signal("app", sigOOMLast, "1767322800"), signal("app", sigOOMMemory, "536870912")},
	)
	got, err := c.GetSafetySignals(context.Background(), "apps", workload, time.Hour)
	require.NoError(t, err)

	assert.Equal(t, metrics.SafetySignals{
		ThrottledPercent: ptr.To(41.5), CPULimit: ptr.To(1.5), OOMKills: ptr.To[int32](3), LastOOMKill: &killed,
		OOMKillMemory: ptr.To(536870912.0), Restarts: ptr.To[int32](4), OldestSample: ptr.To(time.Unix(1767000000, 0).UTC()),
	}, got["app"])
	assert.Equal(t, ptr.To[int32](2), got["events"].OOMKills, "a process killed without a restart counts")
	assert.Equal(t, ptr.To[int32](0), got["steady"].OOMKills, "no restart means no OOM kill")
	assert.Nil(t, got["steady"].ThrottledPercent, "a limit without throttling series is unknown")
	assert.False(t, got["steady"].NoCPULimit)
	assert.Nil(t, got["no-reasons"].OOMKills, "restarts without any termination reason may be OOM kills")
	assert.Equal(t, ptr.To(0.0), got["unlimited"].ThrottledPercent, "a container without a cpu limit can't be throttled")
	assert.True(t, got["unlimited"].NoCPULimit)
	assert.NotContains(t, got, "idle")
	assert.Contains(t, strings.Join(*queries, " "), sigOOMLast)
}

func TestClient_GetSafetySignals_WithoutOOM(t *testing.T) {
	c, queries := safetyServer(t, nil, []sample{signal("app", sigRestarts, "0")}, nil)
	_, err := c.GetSafetySignals(context.Background(), "apps", Workload{Kind: KindDeployment, Name: "example-api"}, time.Hour)
	require.NoError(t, err)
	for _, q := range *queries {
		assert.NotContains(t, q, sigOOMLast, "the OOM details are only read after an OOM kill")
	}
}

func TestClient_GetSafetySignals_Errors(t *testing.T) {
	workload := Workload{Kind: KindDeployment, Name: "example-api"}
	for _, failing := range []string{sigThrottled, sigRestarts, sigOOMKills, sigOOMLast, sigOOMMemory} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			switch q := r.Form.Get("query"); {
			case strings.Contains(q, failing):
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			case strings.Contains(q, sigOOMPossible):
				writeVector(w, signal("app", sigOOMPossible, "1"))
			case strings.Contains(q, sigOOMKills):
				writeVector(w, signal("app", sigOOMKills, "1"))
			default:
				writeVector(w)
			}
		}))
		c, err := NewClient(Config{URL: server.URL})
		require.NoError(t, err)
		_, err = c.GetSafetySignals(context.Background(), "apps", workload, time.Hour)
		assert.ErrorContains(t, err, "failed to query", failing)
		server.Close()
	}
	c, err := NewClient(Config{URL: "http://127.0.0.1:1"})
	require.NoError(t, err)
	_, err = c.GetSafetySignals(context.Background(), "apps", workload, 0)
	assert.ErrorContains(t, err, "window must be positive")
	_, err = c.GetSafetySignals(context.Background(), "apps", Workload{Kind: KindDeployment, Name: `x"}`}, time.Hour)
	assert.Error(t, err)
}

func TestSafetySignals_LastOOMKill(t *testing.T) {
	mark := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		exact time.Duration // before the mark; 0 when it isn't known
		want  time.Duration
	}{
		"not known":                          {0, 0},
		"within the step":                    {4*time.Minute + 57*time.Second, 4*time.Minute + 57*time.Second},
		"scraped in the next step":           {5*time.Minute + 20*time.Second, 5*time.Minute + 20*time.Second},
		"of an earlier kill":                 {40 * time.Minute, 0},
		"of a clock that is ahead":           {-time.Second, 0},
		"at the mark, as the step rounds it": {time.Nanosecond, 0},
	} {
		v := map[string]float64{sigRestarts: 1, sigTerminations: 1, sigOOMKills: 1, sigOOMLast: float64(mark.Unix())}
		if tt.exact != 0 {
			v[sigOOMAt] = float64(mark.Add(-tt.exact).Unix())
		}
		got := safetySignals(v).LastOOMKill
		require.NotNil(t, got, name)
		assert.WithinDuration(t, mark.Add(-tt.want), *got, time.Second, name)
	}
}

// simulatedContainer is what is reported about a container at one time. ended is
// only reported by newer versions of kube-state-metrics.
type simulatedContainer struct {
	pod, uid string
	created  time.Duration
	restarts int
	reason   string
	ended    time.Duration
	limit    float64
	cgroup   string
	events   int
}

// scrape adds what is reported about a container of the StatefulSet db. f
// returns false when the pod doesn't exist, or the scrape failed.
func (s *simulation) scrape(container, instance string, f func(at time.Duration) (simulatedContainer, bool)) {
	values := map[string][]string{}
	n := int(s.now/scrapeInterval) + 1
	for i := range n {
		now := map[string]float64{}
		if c, ok := f(time.Duration(i) * scrapeInterval); ok {
			pod := fmt.Sprintf(`namespace="apps",pod=%q,uid=%q,instance=%q`, c.pod, c.uid, instance)
			id := pod + fmt.Sprintf(`,container=%q`, container)
			now[`kube_pod_owner{`+pod+`,owner_kind="StatefulSet",owner_name="db"}`] = 1
			now[`kube_pod_created{`+pod+`}`] = c.created.Seconds()
			now[`kube_pod_container_status_restarts_total{`+id+`}`] = float64(c.restarts)
			if c.reason != "" {
				now[`kube_pod_container_status_last_terminated_reason{`+id+fmt.Sprintf(`,reason=%q}`, c.reason)] = 1
			}
			if c.ended > 0 {
				now[`kube_pod_container_status_last_terminated_timestamp{`+id+`}`] = c.ended.Seconds()
			}
			if c.limit > 0 {
				now[`kube_pod_container_resource_limits{`+id+`,resource="memory"}`] = c.limit
			}
			if c.cgroup != "" {
				now[fmt.Sprintf(`container_oom_events_total{namespace="apps",pod=%q,container=%q,id=%q}`, c.pod, container, c.cgroup)] = float64(c.events)
			}
		}
		for series := range now {
			if values[series] == nil {
				values[series] = slices.Repeat([]string{"_"}, i)
			}
		}
		for series, v := range values {
			value := "_"
			if x, ok := now[series]; ok {
				value = strconv.FormatFloat(x, 'f', -1, 64)
			} else if i > 0 && v[i-1] != "_" && v[i-1] != "stale" {
				value = "stale"
			}
			values[series] = append(v, value)
		}
	}
	for series, v := range values {
		s.series = append(s.series, simulatedSeries{Series: series, Values: strings.Join(v, " "), samples: n})
	}
}

// A kill isn't lost, wherever it is between two of the points at which the query
// looks, and the reason of an old one isn't taken for a new one.
func TestSafetySignals_OOMKills(t *testing.T) {
	type end struct {
		after  time.Duration // after a point of the query
		reason string
	}
	const (
		sec, oom = time.Second, "OOMKilled"
		mark     = 4 * h
		old      = -10 * h
	)
	db := func(created time.Duration) simulatedContainer {
		return simulatedContainer{pod: "db-0", uid: "a", created: created, limit: 100}
	}
	// ends is a container that ends at these times and exists until the end.
	ends := func(before string, all ...end) func(time.Duration) (simulatedContainer, bool) {
		return func(at time.Duration) (simulatedContainer, bool) {
			c := db(old)
			c.restarts, c.reason = 3, before
			for _, e := range all {
				if at >= mark+e.after {
					c.restarts, c.reason = c.restarts+1, e.reason
				}
			}
			return c, true
		}
	}
	except := func(from, to time.Duration, f func(time.Duration) (simulatedContainer, bool)) func(time.Duration) (simulatedContainer, bool) {
		return func(at time.Duration) (simulatedContainer, bool) {
			c, ok := f(at)
			return c, ok && (at < mark+from || at > mark+to)
		}
	}
	for name, tt := range map[string]struct {
		f               func(time.Duration) (simulatedContainer, bool)
		restarts, kills int32
		atLeast         bool
		last            time.Duration // after mark
		memory          float64
	}{
		"kill":                                {f: ends("", end{5 * sec, oom}), restarts: 1, kills: 1, last: 5 * m, memory: 100},
		"kill at a point":                     {f: ends("", end{0, oom}), restarts: 1, kills: 1, last: 0, memory: 100},
		"kills in one step":                   {f: ends("", end{10 * sec, oom}, end{40 * sec, oom}, end{100 * sec, oom}), restarts: 3, kills: 3, last: 5 * m, memory: 100},
		"kills, then errors":                  {f: ends("", end{10 * sec, oom}, end{40 * sec, oom}, end{90 * sec, oom}, end{150 * sec, "Error"}, end{250 * sec, "Error"}), restarts: 5, kills: 1, atLeast: true, last: 5 * m, memory: 100},
		"a kill for one scrape":               {f: ends("Error", end{31 * sec, oom}, end{46 * sec, "Error"}), restarts: 2, kills: 1, atLeast: true, last: 5 * m, memory: 100},
		"an error, then a kill":               {f: ends("", end{31 * sec, "Error"}, end{100 * sec, oom}), restarts: 2, kills: 1, atLeast: true, last: 5 * m, memory: 100},
		"a kill after an old error":           {f: ends("Error", end{31 * sec, oom}), restarts: 1, kills: 1, last: 5 * m, memory: 100},
		"kills in several steps":              {f: ends("", end{sec, oom}, end{6 * m, "Error"}, end{12 * m, oom}, end{13 * m, oom}), restarts: 4, kills: 3, last: 15 * m, memory: 100},
		"an old kill":                         {f: ends(oom)},
		"an error after an old kill":          {f: ends(oom, end{31 * sec, "Error"}), restarts: 1},
		"errors after an old kill":            {f: ends(oom, end{31 * sec, "Error"}, end{61 * sec, "Error"}, end{7 * m, "Error"}), restarts: 3},
		"an error after a kill":               {f: ends("", end{4 * m, oom}, end{5*m + 20*sec, "Error"}), restarts: 2, kills: 1, last: 5 * m, memory: 100},
		"without a reason, after an old kill": {f: ends(oom, end{31 * sec, ""}), restarts: 1},
		"a kill, then no reason":              {f: ends("", end{31 * sec, oom}, end{61 * sec, ""}), restarts: 2, kills: 1, atLeast: true, last: 5 * m, memory: 100},
		"failed scrape at a point":            {f: except(290*sec, 5*m, ends("", end{200 * sec, oom})), restarts: 1, kills: 1, last: 5 * m, memory: 100},
		"failed scrapes around the kill":      {f: except(100*sec, 6*m, ends("", end{200 * sec, oom})), restarts: 1, kills: 1, last: 10 * m, memory: 100},
		"no scrapes for longer than a step":   {f: except(sec, 40*m, ends("", end{200 * sec, oom})), restarts: 0},
		"kills after an old error":            {f: ends("Error", end{31 * sec, oom}, end{61 * sec, oom}), restarts: 2, kills: 2, last: 5 * m, memory: 100},
		"pod between two points": {f: func(at time.Duration) (simulatedContainer, bool) {
			c := db(mark + 20*sec)
			if at >= mark+100*sec {
				c.restarts, c.reason = 1, oom
			}
			return c, at >= mark+30*sec && at < mark+200*sec
		}, restarts: 1, kills: 1, last: 5 * m, memory: 100},
		"pod with the name of one that was killed": {f: func(at time.Duration) (simulatedContainer, bool) {
			c := db(old)
			c.restarts, c.reason = 7, oom
			if at >= mark+100*sec {
				c = db(mark + 60*sec)
				c.uid, c.limit = "b", 200
			}
			if at >= mark+130*sec {
				c.restarts, c.reason = 1, oom
			}
			return c, true
		}, restarts: 1, kills: 1, last: 5 * m, memory: 200},
		"pod that only replaces one": {f: func(at time.Duration) (simulatedContainer, bool) {
			c := db(old)
			c.restarts, c.reason = 7, oom
			if at >= mark+100*sec {
				c = db(mark + 60*sec)
				c.uid = "b"
			}
			return c, true
		}},
		"limit raised after the kill": {f: func(at time.Duration) (simulatedContainer, bool) {
			c, ok := ends("", end{5 * sec, oom})(at)
			if at >= mark+6*m {
				c.limit = 400
			}
			return c, ok
		}, restarts: 1, kills: 1, last: 5 * m, memory: 100},
		"exact time": {f: func(at time.Duration) (simulatedContainer, bool) {
			c, ok := ends("Error", end{35 * sec, oom})(at)
			if c.ended = mark - 2*h; c.reason == oom {
				c.ended = mark + 32*sec
			}
			return c, ok
		}, restarts: 1, kills: 1, last: 32 * sec, memory: 100},
		"exact time, then an error": {f: func(at time.Duration) (simulatedContainer, bool) {
			c, ok := ends("", end{35 * sec, oom}, end{95 * sec, "Error"})(at)
			switch c.reason {
			case oom:
				c.ended = mark + 32*sec
			case "Error":
				c.ended = mark + 92*sec
			}
			return c, ok
		}, restarts: 2, kills: 1, atLeast: true, last: 32 * sec, memory: 100},
		"process in a running container": {f: func(at time.Duration) (simulatedContainer, bool) {
			c := db(old)
			if c.cgroup = "one"; at >= mark+31*sec {
				c.events = 2
			}
			return c, true
		}, kills: 2, last: 5 * m, memory: 100},
		"process in the next container": {f: func(at time.Duration) (simulatedContainer, bool) {
			c := db(old)
			if c.cgroup, c.events = "one", 5; at >= mark+31*sec {
				c.cgroup, c.events, c.restarts, c.reason = "two", 0, 1, "Error"
			}
			if at >= mark+61*sec {
				c.events = 1
			}
			return c, true
		}, restarts: 1, kills: 1, last: 5 * m, memory: 100},
		"events from before a gap": {f: except(sec, 40*m, func(time.Duration) (simulatedContainer, bool) {
			c := db(old)
			c.cgroup, c.events = "one", 5
			return c, true
		})},
	} {
		t.Run(name, func(t *testing.T) {
			// The second replica of kube-state-metrics is late.
			for replicas, late := range []time.Duration{0, 45 * sec} {
				s := newSimulation(t)
				s.now = 6 * h
				s.scrape("app", "one", tt.f)
				if replicas > 0 {
					s.scrape("app", "two", func(at time.Duration) (simulatedContainer, bool) { return tt.f(at - late) })
				}
				got, err := s.client(Config{}).GetSafetySignals(t.Context(), "apps", Workload{Kind: "StatefulSet", Name: "db"}, 4*h)
				require.NoError(t, err)
				app := got["app"]
				if replicas > 0 {
					require.NotNil(t, app.OOMKills)
					assert.Equal(t, tt.kills > 0, *app.OOMKills > 0, "with a late replica")
					assert.LessOrEqual(t, *app.OOMKills, max(tt.kills, tt.restarts), "with a late replica")
					continue
				}
				want := metrics.SafetySignals{Restarts: &tt.restarts, OOMKills: &tt.kills, OOMKillsAtLeast: tt.atLeast}
				if tt.kills > 0 {
					want.LastOOMKill, want.OOMKillMemory = ptr.To(time.Unix(0, 0).UTC().Add(mark+tt.last)), &tt.memory
				}
				assert.Equal(t, want, app)

				s.longest = 2 * h
				got, err = s.client(Config{}).GetSafetySignals(t.Context(), "apps", Workload{Kind: "StatefulSet", Name: "db"}, 4*h)
				require.NoError(t, err)
				assert.Equal(t, want, got["app"], "in parts")
			}
		})
	}
}

// Each step is in one day, whether a query has the step at its start (Prometheus
// 2) or not.
func TestDays(t *testing.T) {
	for _, window := range []time.Duration{time.Minute, h, 24 * h, 24*h + m, 7 * 24 * h, 8*24*h + 7*m} {
		for _, offset := range []time.Duration{0, time.Second, 299 * time.Second} {
			at := time.Date(2026, 1, 2, 3, 5, 0, 0, time.UTC).Add(offset)
			all := days(at, window)
			require.Equal(t, at, all[0].end)
			for _, closed := range []bool{false, true} {
				seen := map[time.Time]int{}
				for _, day := range all {
					assert.LessOrEqual(t, day.length, 24*h+5*m)
					start := day.end.Add(-day.length)
					for step := day.end.Truncate(5 * m); step.After(start) || closed && step.Equal(start); step = step.Add(-5 * m) {
						seen[step]++
					}
				}
				start := at.Add(-window)
				for step := at.Truncate(5 * m); step.After(start) || closed && step.Equal(start); step = step.Add(-5 * m) {
					assert.Equal(t, 1, seen[step], "%s in %s to %s", step, window, at)
					delete(seen, step)
				}
				assert.Empty(t, seen, "%s to %s", window, at)
			}
		}
	}
}

func TestClient_GetSafetySignals_Days(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.Form.Get("query")
		at, err := strconv.ParseFloat(r.Form.Get("time"), 64)
		assert.NoError(t, err)
		ago := int(time.Since(time.Unix(int64(at), 0)) / (23 * h))
		switch {
		case strings.Contains(q, sigOOMPossible):
			writeVector(w, signal("app", sigOOMPossible, "1"), signal("app", sigTerminations, "1"), signal("app", sigRestarts, "6"))
		case strings.Contains(q, sigOOMKills) && ago < 3:
			writeVector(w, signal("app", sigOOMKills, strconv.Itoa(ago+1)))
		case strings.Contains(q, sigOOMUnclear) && ago == 1:
			writeVector(w, signal("app", sigOOMUnclear, "1"))
		case strings.Contains(q, sigOOMLast):
			writeVector(w, signal("app", sigOOMLast, strconv.Itoa(1767322800-ago)))
		case strings.Contains(q, sigOOMMemory):
			writeVector(w, signal("app", sigOOMMemory, strconv.Itoa(100+ago)))
		default:
			writeVector(w)
		}
	}))
	defer server.Close()
	c, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)
	got, err := c.GetSafetySignals(t.Context(), "apps", Workload{Kind: "StatefulSet", Name: "db"}, 3*24*h)
	require.NoError(t, err)
	assert.Equal(t, metrics.SafetySignals{
		Restarts: ptr.To[int32](6), OOMKills: ptr.To[int32](6), OOMKillsAtLeast: true,
		LastOOMKill: ptr.To(time.Unix(1767322800, 0).UTC()), OOMKillMemory: ptr.To(102.0),
	}, got["app"])
}

// The fifth detail query fails, which is the first of the second day.
func TestClient_GetSafetySignals_KeepsKillsOnError(t *testing.T) {
	details := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.Form.Get("query")
		switch {
		case strings.Contains(q, sigOOMPossible):
			writeVector(w, signal("app", sigOOMPossible, "9"), signal("app", sigTerminations, "9"), signal("app", sigRestarts, "9"))
			return
		case !strings.Contains(q, sigOOMKills) && !strings.Contains(q, sigOOMUnclear) && !strings.Contains(q, sigOOMLast) && !strings.Contains(q, sigOOMMemory):
			writeVector(w)
			return
		}
		if details++; details == 5 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"error","errorType":"timeout","error":"query timed out in expression evaluation"}`))
			return
		}
		if strings.Contains(q, sigOOMKills) {
			writeVector(w, signal("app", sigOOMKills, "1"))
			return
		}
		writeVector(w)
	}))
	defer server.Close()
	c, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)
	got, err := c.GetSafetySignals(t.Context(), "apps", Workload{Kind: "StatefulSet", Name: "db"}, 7*24*h)
	require.Error(t, err, "the check after a merge must not take these numbers for complete")
	require.NotNil(t, got["app"].OOMKills)
	assert.Positive(t, *got["app"].OOMKills)
	assert.True(t, got["app"].OOMKillsAtLeast)
}

// The state query can also mean a kill from before the window, so without any that was
// found the number is unknown. What is known to have none keeps that.
func TestClient_GetSafetySignals_PossibleKillOnError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.Form.Get("query")
		switch {
		case strings.Contains(q, sigOOMPossible):
			writeVector(w, signal("app", sigOOMPossible, "1"), signal("app", sigTerminations, "9"), signal("app", sigRestarts, "3"),
				signal("proxy", sigRestarts, "0"))
		case strings.Contains(q, sigOOMKills):
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			writeVector(w)
		}
	}))
	defer server.Close()
	c, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)
	got, err := c.GetSafetySignals(t.Context(), "apps", Workload{Kind: "StatefulSet", Name: "db"}, 7*24*h)
	require.Error(t, err)
	assert.Nil(t, got["app"].OOMKills)
	assert.Equal(t, ptr.To[int32](3), got["app"].Restarts)
	assert.Equal(t, ptr.To[int32](0), got["proxy"].OOMKills)
}
