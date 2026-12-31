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

package datadog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

const (
	testSite = "datadoghq.eu"
	testAPI  = "invented-api-key"
	testApp  = "invented-app-key"
)

var testKeys = Keys{API: testAPI, Application: testApp}

type sample struct {
	at    int64
	value float64
}

// raw is a series as the Agent sent it.
type raw struct {
	metric  string
	tags    map[string]string
	samples []sample
}

type fakeLog struct {
	at         time.Time
	message    string
	attributes map[string]any
	tags       []string
}

// fakeDatadog answers queries about points that were invented, the way the documentation
// describes it. It refuses requests that don't match the specification.
type fakeDatadog struct {
	t    *testing.T
	spec *openapi3.T

	raw  []raw
	logs []fakeLog
	// points is how many a series can have before the interval gets larger.
	points int64
	// scopes are those of the application key.
	scopes []string
	// seconds makes it answer with times in seconds instead of milliseconds.
	seconds bool
	// change is called with every answer, to break it.
	change func(path string, answer map[string]any)
	// before can answer instead, and returns true if it did.
	before func(w http.ResponseWriter, r *http.Request) bool

	mu      sync.Mutex
	queries []string
}

func newFakeDatadog(t *testing.T) *fakeDatadog {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromFile("testdata/openapi.yaml")
	require.NoError(t, err)
	require.NoError(t, doc.Validate(t.Context()))
	return &fakeDatadog{t: t, spec: doc, points: 1500, scopes: []string{metricsScope, logsScope}}
}

// start returns a client of the fake, with now as the time.
func (f *fakeDatadog) start(now time.Time, clusterTag string) (*Client, *integrationtest.Fake) {
	f.t.Helper()
	server := integrationtest.NewFake(f.t, f)
	c, err := NewClient(server.Deps().HTTP, Config{Site: testSite, Keys: testKeys, ClusterTag: clusterTag})
	require.NoError(f.t, err)
	c.now = func() time.Time { return now }
	return c, server
}

// asked returns the queries since the last call.
func (f *fakeDatadog) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.queries
	f.queries = nil
	return out
}

func refuse(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"errors": ["text-of-the-answer"]}`)
}

func (f *fakeDatadog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.before != nil && f.before(w, r) {
		return
	}
	path := f.spec.Paths.Value(r.URL.Path)
	if !assert.NotNil(f.t, path, r.URL.Path) || !assert.Equal(f.t, http.MethodPost, r.Method) {
		refuse(w, http.StatusNotFound)
		return
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	input := &openapi3filter.RequestValidationInput{Request: r, Route: &routers.Route{
		Spec: f.spec, Path: r.URL.Path, PathItem: path, Method: r.Method, Operation: path.Post,
	}}
	if !assert.NoError(f.t, openapi3filter.ValidateRequest(r.Context(), input)) {
		refuse(w, http.StatusBadRequest)
		return
	}
	scope := map[string]string{timeseriesPath: metricsScope, logsPath: logsScope}[r.URL.Path]
	switch {
	case r.Host != "api."+testSite, r.Header.Get("DD-API-KEY") != testAPI, r.Header.Get("DD-APPLICATION-KEY") != testApp,
		!slices.Contains(f.scopes, scope):
		refuse(w, http.StatusForbidden)
		return
	}
	var answer map[string]any
	if r.URL.Path == logsPath {
		answer = f.searchLogs(body)
	} else {
		answer = f.timeseries(body)
	}
	content, err := json.Marshal(answer)
	assert.NoError(f.t, err)
	header := http.Header{"Content-Type": {"application/json"}}
	assert.NoError(f.t, openapi3filter.ValidateResponse(r.Context(), &openapi3filter.ResponseValidationInput{
		RequestValidationInput: input, Status: http.StatusOK, Header: header, Body: io.NopCloser(bytes.NewReader(content)),
	}))
	if f.change != nil {
		var changed map[string]any
		assert.NoError(f.t, json.Unmarshal(content, &changed))
		f.change(r.URL.Path, changed)
		content, _ = json.Marshal(changed)
	}
	maps.Copy(w.Header(), header)
	_, _ = w.Write(content)
}

var (
	queryRE = regexp.MustCompile(`^(max|min|avg|sum):([\w.]+)\{([^}]*)\}(?: by \{([^}]*)\})?(?:\.rollup\((max|min|avg|sum), (\d+)\)\.fill\(null\))?$`)
	// intervals are those that Datadog uses by itself.
	intervals = []int64{20, 60, 120, 300, 600, 1200, 1800, 3600, 7200, 14400, 21600, 43200, 86400}
)

// defaultInterval is what the documentation has for a query without a rollup.
func defaultInterval(window int64) int64 {
	for _, d := range []struct{ window, interval int64 }{
		{3600, 20}, {4 * 3600, 60}, {24 * 3600, 300}, {48 * 3600, 600}, {7 * 24 * 3600, 3600}, {31 * 24 * 3600, 4 * 3600},
	} {
		if window <= d.window {
			return d.interval
		}
	}
	return 12 * 3600
}

func (f *fakeDatadog) timeseries(body []byte) map[string]any {
	var q timeseriesQuery
	assert.NoError(f.t, json.Unmarshal(body, &q))
	a := q.Data.Attributes
	from, to := a.From/1000, a.To/1000
	all := make([]map[string]map[int64]float64, 0, len(a.Queries))
	at := map[int64]bool{}
	for _, query := range a.Queries {
		f.mu.Lock()
		f.queries = append(f.queries, query.Query)
		f.mu.Unlock()
		groups := f.evaluate(query.Query, from, to)
		all = append(all, groups)
		for _, points := range groups {
			for start := range points {
				at[start] = true
			}
		}
	}
	times := slices.Sorted(maps.Keys(at))
	list, values := []any{}, []any{}
	for i, groups := range all {
		for _, tags := range slices.Sorted(maps.Keys(groups)) {
			row := make([]any, len(times))
			for j, start := range times {
				if v, ok := groups[tags][start]; ok {
					row[j] = v
				}
			}
			group := []string{}
			if tags != "" {
				group = strings.Split(tags, ",")
			}
			list, values = append(list, map[string]any{"group_tags": group, "query_index": i, "unit": nil}), append(values, row)
		}
	}
	if !f.seconds {
		for i := range times {
			times[i] *= 1000
		}
	}
	return map[string]any{"data": map[string]any{
		"type": "timeseries_response", "attributes": map[string]any{"series": list, "times": append([]int64{}, times...), "values": values},
	}}
}

// evaluate returns the values of a query by tags and by the start of the interval.
func (f *fakeDatadog) evaluate(text string, from, to int64) map[string]map[int64]float64 {
	m := queryRE.FindStringSubmatch(text)
	if !assert.NotNil(f.t, m, "%s is not a query", text) {
		return nil
	}
	space, metric, scope, by, over := m[1], m[2], m[3], m[4], m[5]
	interval := defaultInterval(to - from)
	if over == "" {
		over = aggAvg
	} else {
		interval, _ = strconv.ParseInt(m[6], 10, 64)
	}
	for _, larger := range intervals {
		if (to-from)/interval > f.points && larger > interval {
			interval = larger
		}
	}
	groups := map[string]map[int64][]float64{}
	for _, r := range f.raw {
		if r.metric != metric || !matches(r.tags, scope) {
			continue
		}
		var tags []string
		if by != "" {
			for name := range strings.SplitSeq(by, ",") {
				value := r.tags[name]
				if value == "" {
					value = "N/A"
				}
				tags = append(tags, name+":"+value)
			}
		}
		key := strings.Join(tags, ",")
		if groups[key] == nil {
			groups[key] = map[int64][]float64{}
		}
		buckets := map[int64][]float64{}
		for _, s := range r.samples {
			if s.at >= from && s.at < to {
				buckets[s.at-s.at%interval] = append(buckets[s.at-s.at%interval], s.value)
			}
		}
		for start, values := range buckets {
			groups[key][start] = append(groups[key][start], aggregate(over, values))
		}
	}
	out := map[string]map[int64]float64{}
	for key, buckets := range groups {
		if len(buckets) == 0 {
			continue
		}
		out[key] = map[int64]float64{}
		for start, values := range buckets {
			out[key][start] = aggregate(space, values)
		}
	}
	return out
}

func aggregate(how string, values []float64) float64 {
	total := 0.0
	for _, v := range values {
		total += v
	}
	switch how {
	case aggMax:
		return slices.Max(values)
	case aggMin:
		return slices.Min(values)
	case aggSum:
		return total
	}
	return total / float64(len(values))
}

var inRE = regexp.MustCompile(`^(\w+) IN \(([^)]+)\)$`)

func matches(tags map[string]string, scope string) bool {
	if scope == "*" {
		return true
	}
	for filter := range strings.SplitSeq(scope, " AND ") {
		if m := inRE.FindStringSubmatch(filter); m != nil {
			if !slices.Contains(strings.Split(m[2], ","), tags[m[1]]) {
				return false
			}
			continue
		}
		if name, value, _ := strings.Cut(filter, ":"); tags[name] != value {
			return false
		}
	}
	return true
}

func (f *fakeDatadog) searchLogs(body []byte) map[string]any {
	var s logSearch
	assert.NoError(f.t, json.Unmarshal(body, &s))
	f.mu.Lock()
	f.queries = append(f.queries, s.Filter.Query)
	f.mu.Unlock()
	from, err := time.Parse(time.RFC3339Nano, s.Filter.From)
	assert.NoError(f.t, err)
	to, err := time.Parse(time.RFC3339Nano, s.Filter.To)
	assert.NoError(f.t, err)
	assert.Equal(f.t, "-timestamp", s.Sort)

	var found []fakeLog
	for _, l := range f.logs {
		if !l.at.Before(from) && !l.at.After(to) && f.matchesLog(l, s.Filter.Query) {
			found = append(found, l)
		}
	}
	slices.SortStableFunc(found, func(a, b fakeLog) int { return b.at.Compare(a.at) })
	start, _ := strconv.Atoi(s.Page.Cursor)
	end := min(start+s.Page.Limit, len(found))
	meta := map[string]any{"status": "done"}
	if end < len(found) {
		meta["page"] = map[string]any{"after": strconv.Itoa(end)}
	}
	data := make([]any, 0, end-start)
	for i, l := range found[start:end] {
		attributes := map[string]any{"timestamp": l.at.Format("2006-01-02T15:04:05.000Z"), "tags": append([]string{}, l.tags...)}
		if l.message != "" {
			attributes["message"] = l.message
		}
		if l.attributes != nil {
			attributes["attributes"] = l.attributes
		}
		data = append(data, map[string]any{"id": fmt.Sprint("log-", start+i), "type": "log", "attributes": attributes})
	}
	return map[string]any{"data": data, "meta": meta}
}

func (f *fakeDatadog) matchesLog(l fakeLog, query string) bool {
	if query == "*" {
		return true
	}
	for filter := range strings.SplitSeq(query, " AND ") {
		if name, ok := strings.CutPrefix(filter, "-"); ok {
			if tagOf(l.tags, strings.TrimSuffix(name, ":*")) != "" {
				return false
			}
			continue
		}
		name, values, ok := strings.Cut(strings.TrimSuffix(filter, `")`), `:("`)
		if !assert.True(f.t, ok, "%s is not a filter", filter) {
			return false
		}
		if !slices.Contains(strings.Split(values, `" OR "`), tagOf(l.tags, name)) {
			return false
		}
	}
	return true
}

// every returns the values of f at each interval in the time before now.
func every(interval, window time.Duration, now time.Time, f func(at int64) float64) []sample {
	var out []sample
	for at := now.Add(-window).Unix(); at < now.Unix(); at += int64(interval / time.Second) {
		if v := f(at); !math.IsNaN(v) {
			out = append(out, sample{at, v})
		}
	}
	return out
}

func constant(v float64) func(int64) float64 { return func(int64) float64 { return v } }

// tagged returns the tags of a container of the Deployment web in the namespace apps.
func tagged(pod string, more ...string) map[string]string {
	tags := map[string]string{tagNamespace: "apps", "kube_deployment": "web", tagContainer: "app", tagPod: pod, tagCluster: "one"}
	for i := 0; i+1 < len(more); i += 2 {
		tags[more[i]] = more[i+1]
	}
	return tags
}
