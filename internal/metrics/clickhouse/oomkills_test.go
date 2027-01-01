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

package clickhouse

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

// TestOOMKillsMatchPromQL compares the restarts and OOM kills that the Prometheus
// client finds with those that ClickHouse finds in the same samples. ClickHouse
// has the reason of every restart, PromQL only those of a step.
func TestOOMKillsMatchPromQL(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("SARTOR_REQUIRE_PROMTOOL") != "" {
			t.Fatal(err)
		}
		t.Skip("promtool is not in PATH")
	}
	const (
		window, scrape = 4 * time.Hour, 20 * time.Second
		oom            = "OOMKilled"
		containers     = 60
	)
	type restart struct {
		at     time.Time
		reason string
	}
	n := namings[2]
	r := rand.New(rand.NewPCG(5, 6))
	base := testNow.Add(-5 * time.Hour)
	minutes := func(from, to int) time.Duration { return time.Duration(from*60+r.IntN((to-from)*60)) * time.Second }

	samples := make([]sample, 0, containers*5000)
	groups := make([][]map[string]string, 0, containers)
	histories := map[string]string{}
	for i := range containers {
		name := fmt.Sprintf("app-%d", i)
		s := containerState{
			pod: fmt.Sprintf("example-api-5d4f8c7b9-bcdf%c", "bcdfghjklm"[i%10]), uid: "a", name: name,
			created: testNow.Add(-240 * time.Hour), restarts: r.IntN(4), memLimit: float64(1+i) * mib,
		}
		if i%10 >= 7 {
			// A new pod. Its containers restart from the start.
			s.created, s.restarts = testNow.Add(-time.Duration(60+20*(i%10))*time.Minute-10*time.Second), 0
		}
		if s.restarts > 0 {
			s.reason = []string{oom, "Error", ""}[r.IntN(3)]
		}
		history := []string{s.reason}
		var own []sample
		var restarts []restart
		for range r.IntN(4) {
			// The first restarts of a container follow each other quickly.
			at := testNow.Add(-minutes(6, 200))
			if s.restarts == 0 && i%10 >= 7 {
				at = s.created.Add(minutes(0, 40))
			}
			for range 1 + r.IntN(5) {
				if at.After(testNow.Add(-5 * time.Minute)) {
					break
				}
				restarts = append(restarts, restart{at, []string{oom, oom, "Error", ""}[r.IntN(4)]})
				at = at.Add(time.Duration(10+r.IntN(150)) * time.Second)
			}
		}
		slices.SortFunc(restarts, func(a, b restart) int { return a.at.Compare(b.at) })
		for at := base; !at.After(testNow); at = at.Add(scrape) {
			if at.Before(s.created) {
				continue
			}
			for len(restarts) > 0 && !restarts[0].at.After(at) {
				s.restarts, s.reason = s.restarts+1, restarts[0].reason
				history = append(history, restarts[0].at.Format("15:04:05 ")+s.reason)
				restarts = restarts[1:]
			}
			if r.IntN(12) > 0 { // otherwise the scrape failed
				own = append(own, n.state(s, at)...)
			}
		}
		histories[name] = strings.Join(history, ", ")
		samples = append(samples, own...)
		series := promSeries(own, base, scrape)
		for _, s := range series {
			s["values"] = withStaleMarkers(s["values"], int(testNow.Sub(base)/scrape)+1)
		}
		groups = append(groups, series)
	}
	database := newDatabase(t, schemaOf(n.preset))
	insert(t, database, samples)
	want, err := newTestClient(t, Config{Database: database, Preset: n.preset}).GetSafetySignals(t.Context(), "apps", exampleAPI, window)
	require.NoError(t, err)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		found := promtoolQuery(t, promtool, groups, scrape, testNow.Sub(base), r.FormValue("query"))
		result := make([]any, 0, len(found))
		for _, s := range found {
			result = append(result, map[string]any{"metric": s.labels, "value": []any{0, s.value}})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	}))
	defer server.Close()
	c, err := prometheus.NewClient(prometheus.Config{URL: server.URL})
	require.NoError(t, err)
	got, err := c.GetSafetySignals(t.Context(), "apps", exampleAPI, window)
	require.NoError(t, err)

	exact, atLeast := 0, 0
	for name, history := range histories {
		p, c := got[name], want[name]
		require.NotNil(t, p.Restarts, history)
		assert.Equal(t, *c.Restarts, *p.Restarts, history)
		if c.OOMKills == nil || p.OOMKills == nil {
			assert.Equal(t, c.OOMKills, p.OOMKills, history)
			continue
		}
		if p.OOMKillsAtLeast {
			atLeast++
			assert.Positive(t, *p.OOMKills, history)
			assert.LessOrEqual(t, *p.OOMKills, *c.OOMKills, history)
		} else {
			exact++
			assert.Equal(t, *c.OOMKills, *p.OOMKills, history)
		}
		if *c.OOMKills == 0 {
			assert.Nil(t, p.LastOOMKill, history)
			assert.Nil(t, p.OOMKillMemory, history)
			continue
		}
		if assert.NotNil(t, p.LastOOMKill, history) {
			late := base.Add(time.Duration(p.LastOOMKill.Unix()) * time.Second).Sub(*c.LastOOMKill)
			assert.GreaterOrEqual(t, late, time.Duration(0), history)
			assert.LessOrEqual(t, late, 5*time.Minute, history)
		}
		assert.Equal(t, c.OOMKillMemory, p.OOMKillMemory, history)
	}
	assert.Greater(t, exact, 10)
	assert.Greater(t, atLeast, 10)
}

// withStaleMarkers ends the series where a scrape failed or no longer has it, as
// Prometheus does. n is the number of scrapes.
func withStaleMarkers(values string, n int) string {
	v := strings.Fields(values)
	if len(v) < n {
		v = append(v, "_")
	}
	for i := 1; i < len(v); i++ {
		if v[i] == "_" && v[i-1] != "_" && v[i-1] != "stale" {
			v[i] = "stale"
		}
	}
	return strings.Join(v, " ")
}

func joinGot(lines [][]string) string {
	var got []string
	for _, line := range lines {
		if strings.HasPrefix(line[1], "{") {
			got = append(got, line[1])
		}
	}
	return strings.Join(got, ", ")
}

type promSample struct {
	labels map[string]string
	value  string
}

var (
	promGotRE    = regexp.MustCompile(`(?m)^\s+got: ?(.*)$`)
	promSampleRE = regexp.MustCompile(`\{([^{}]*)\} (\S+?)(?:,|$)`)
	promLabelRE  = regexp.MustCompile(`([a-zA-Z_]\w*)=("(?:[^"\\]|\\.)*")`)
)

// promtoolQuery evaluates a query for each group of series on its own, because
// promtool limits the samples of a query. It prints the result as the difference
// to what is expected, which is a series that never exists.
func promtoolQuery(t *testing.T, promtool string, groups [][]map[string]string, interval, at time.Duration, query string) []promSample {
	tests := make([]any, 0, len(groups))
	for _, series := range groups {
		tests = append(tests, map[string]any{
			"interval": interval.String(), "input_series": series,
			"promql_expr_test": []any{map[string]any{"expr": query, "eval_time": at.String(), "exp_samples": []any{map[string]any{"labels": `{never="x"}`, "value": 1}}}},
		})
	}
	file, err := yaml.Marshal(map[string]any{"tests": tests})
	if !assert.NoError(t, err) {
		return nil
	}
	path := filepath.Join(t.TempDir(), "query.test.yml")
	if !assert.NoError(t, os.WriteFile(path, file, 0o600)) {
		return nil
	}
	out, _ := exec.CommandContext(t.Context(), promtool, "test", "rules", path).CombinedOutput()
	lines := promGotRE.FindAllStringSubmatch(string(out), -1)
	if !assert.Len(t, lines, len(groups), "%s\n%s", query, out) {
		return nil
	}
	var result []promSample
	for _, m := range promSampleRE.FindAllStringSubmatch(joinGot(lines), -1) {
		labels := map[string]string{}
		for _, l := range promLabelRE.FindAllStringSubmatch(m[1], -1) {
			labels[l[1]], err = strconv.Unquote(l[2])
			assert.NoError(t, err)
		}
		result = append(result, promSample{labels, m[2]})
	}
	return result
}
