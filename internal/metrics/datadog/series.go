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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/safehttp"
)

// Aggregations, over time and over series.
const (
	aggMax = "max"
	aggMin = "min"
	aggAvg = "avg"
	aggSum = "sum"
)

const (
	// Datadog returns up to 1,500 points of a series, and larger intervals than asked
	// for if there would be more. Less is documented in some places, but a day in steps
	// of 5 minutes everywhere.
	maxPoints = 1440
	dayPoints = 288
	// minPoints is where splitting an answer that is too large ends.
	minPoints = 12

	maxCached = 64
)

// query is one metric. It is first aggregated over time for each series, and then over
// the series with the same tags.
type query struct {
	metric string
	scope  string
	by     []string
	// space combines series, and time the points of one within an interval.
	space, time string
}

func (q query) text(step time.Duration) string {
	by := ""
	if len(q.by) > 0 {
		by = " by {" + strings.Join(q.by, ",") + "}"
	}
	// Without fill(null), Datadog invents values in gaps of up to 5 minutes.
	return fmt.Sprintf("%s:%s{%s}%s.rollup(%s, %d).fill(null)", q.space, q.metric, q.scope, by, q.time, int64(step/time.Second))
}

// point is what a series was in the step that ends at end.
type point struct {
	end   int64
	value float64
}

type series struct {
	tags   map[string]string
	points []point
}

// answer has the series of each query.
type answer struct {
	step   time.Duration
	series [][]series
}

// part is the answer for a part of the time. Points have the start of their step here.
type part struct {
	step   int64
	series [][]series
}

// ask returns the series between from and to, which are multiples of step.
//
// Datadog can use a larger step than asked for. Long times are therefore asked for in
// parts, and in smaller ones if that happens anyway. If even a short time has a larger
// step, all of the answer gets it. A percentile of maxima is then too high, but never too
// low, because each value is at least as high as all those it stands for. Mixing steps
// would break that: a busy day with fewer points would count less than a quiet one.
func (c *Client) ask(ctx context.Context, queries []query, from, to time.Time, step time.Duration) (*answer, error) {
	seconds := int64(step / time.Second)
	merged := part{step: seconds, series: make([][]series, len(queries))}
	var parts []part
	// From the end, so that times with the same end share parts.
	for end := to.Unix(); end > from.Unix(); {
		start := max(end-c.partPoints()*seconds, from.Unix())
		got, err := c.askPart(ctx, queries, start, end, seconds)
		if err != nil {
			return nil, err
		}
		if got == nil {
			// The interval was larger. It is asked again, in smaller parts.
			continue
		}
		parts = append(parts, got...)
		end = start
	}
	for _, p := range parts {
		// Steps of 20 and 30 minutes only fit into 60.
		merged.step = merged.step / gcd(merged.step, p.step) * p.step
	}
	slices.Reverse(parts)
	for i, q := range queries {
		merged.series[i] = join(parts, i, q.time, merged.step)
	}
	return &answer{step: time.Duration(merged.step) * time.Second, series: merged.series}, nil
}

// askPart returns the latest part first, or nothing if the time is too long to get the
// step.
func (c *Client) askPart(ctx context.Context, queries []query, from, to, step int64) ([]part, error) {
	got, err := c.request(ctx, queries, from, to, step)
	points := (to - from) / step
	switch {
	case errors.Is(err, safehttp.ErrTooLarge) && points > minPoints:
	case err != nil:
		return nil, err
	case got.step > step && points > dayPoints:
		c.mu.Lock()
		c.inDays = true
		c.mu.Unlock()
		return nil, nil
	default:
		return []part{*got}, nil
	}
	middle := from + (points+1)/2*step
	late, err := c.askPart(ctx, queries, middle, to, step)
	if err != nil {
		return nil, err
	}
	early, err := c.askPart(ctx, queries, from, middle, step)
	if err != nil {
		return nil, err
	}
	if late == nil || early == nil {
		return nil, nil
	}
	return append(late, early...), nil
}

// partPoints is how many points to ask for at once.
func (c *Client) partPoints() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inDays {
		return dayPoints
	}
	return maxPoints
}

// join returns the series of a query from all parts, with one point for each step.
func join(parts []part, query int, agg string, step int64) []series {
	var out []series
	index := map[string]int{}
	for _, p := range parts {
		for _, s := range p.series[query] {
			key := tagsKey(s.tags)
			i, ok := index[key]
			if !ok {
				i = len(out)
				index[key], out = i, append(out, series{tags: s.tags})
			}
			out[i].points = append(out[i].points, s.points...)
		}
	}
	for i := range out {
		out[i].points = inSteps(out[i].points, agg, step)
	}
	return out
}

// inSteps combines points that are in the same step, and gives them its end.
func inSteps(points []point, agg string, step int64) []point {
	slices.SortStableFunc(points, func(a, b point) int { return int(a.end - b.end) })
	out := make([]point, 0, len(points))
	n := 0.0
	for _, p := range points {
		end := p.end - p.end%step + step
		if len(out) == 0 || out[len(out)-1].end != end {
			out, n = append(out, point{end: end, value: p.value}), 1
			continue
		}
		n++
		last := &out[len(out)-1].value
		switch agg {
		case aggMax:
			*last = max(*last, p.value)
		case aggMin:
			*last = min(*last, p.value)
		default:
			*last += (p.value - *last) / n
		}
	}
	return out
}

func tagsKey(tags map[string]string) string {
	names := make([]string, 0, len(tags))
	for name, value := range tags {
		names = append(names, name+":"+value)
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

type timeseriesQuery struct {
	Data struct {
		Type       string `json:"type"`
		Attributes struct {
			From     int64         `json:"from"`
			To       int64         `json:"to"`
			Interval int64         `json:"interval"`
			Queries  []metricQuery `json:"queries"`
			Formulas []formula     `json:"formulas"`
		} `json:"attributes"`
	} `json:"data"`
}

type metricQuery struct {
	DataSource string `json:"data_source"`
	Name       string `json:"name"`
	Query      string `json:"query"`
}

type formula struct {
	Formula string `json:"formula"`
}

type timeseriesAnswer struct {
	Data *struct {
		Attributes *struct {
			Series []struct {
				GroupTags  []string `json:"group_tags"`
				QueryIndex int      `json:"query_index"`
			} `json:"series"`
			Times  []int64      `json:"times"`
			Values [][]*float64 `json:"values"`
		} `json:"attributes"`
	} `json:"data"`
	Errors json.RawMessage `json:"errors"`
}

// failed tells whether the errors of an answer with the status 200 say anything.
func failed(text json.RawMessage) bool {
	return !slices.Contains([]string{"", "null", `""`, "[]"}, string(text))
}

func (c *Client) request(ctx context.Context, queries []query, from, to, step int64) (*part, error) {
	var q timeseriesQuery
	q.Data.Type = "timeseries_request"
	a := &q.Data.Attributes
	a.From, a.To, a.Interval = from*1000, to*1000, step*1000
	var key strings.Builder
	fmt.Fprint(&key, from, to, step)
	for i, query := range queries {
		name := fmt.Sprintf("q%d", i)
		text := query.text(time.Duration(step) * time.Second)
		a.Queries = append(a.Queries, metricQuery{DataSource: "metrics", Name: name, Query: text})
		a.Formulas = append(a.Formulas, formula{Formula: name})
		key.WriteString("\n" + text)
	}
	if p := c.cached(key.String()); p != nil {
		return p, nil
	}
	got, err := post[timeseriesAnswer](ctx, c.api, timeseriesPath, metricsScope, q)
	if err != nil {
		return nil, err
	}
	p, err := got.part(len(queries), from, to, step)
	if err != nil {
		return nil, fmt.Errorf("failed to ask Datadog: %w", err)
	}
	c.cache(key.String(), p)
	return p, nil
}

func (t *timeseriesAnswer) part(queries int, from, to, step int64) (*part, error) {
	if failed(t.Errors) {
		return nil, errPartial
	}
	if t.Data == nil || t.Data.Attributes == nil {
		return nil, errAnswer
	}
	a := t.Data.Attributes
	if len(a.Series) != len(a.Values) {
		return nil, errAnswer
	}
	times := make([]int64, len(a.Times))
	for i, at := range a.Times {
		// The specification says seconds, and its example has milliseconds.
		if at > 1e11 {
			at /= 1000
		}
		times[i] = at
	}
	p := &part{step: stepOf(times, step), series: make([][]series, queries)}
	for i, s := range a.Series {
		if s.QueryIndex < 0 || s.QueryIndex >= queries || len(a.Values[i]) != len(times) {
			return nil, errAnswer
		}
		out := series{tags: map[string]string{}}
		for _, tag := range s.GroupTags {
			if name, value, _ := strings.Cut(tag, ":"); value != "" && value != "N/A" {
				out.tags[name] = value
			}
		}
		for j, v := range a.Values[i] {
			if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
				continue
			}
			// A step that began before from has something from a time that nobody asked for.
			if times[j]+p.step > from && times[j] < to {
				out.points = append(out.points, point{end: times[j], value: *v})
			}
		}
		if len(out.points) > 0 {
			p.series[s.QueryIndex] = append(p.series[s.QueryIndex], out)
		}
	}
	return p, nil
}

// stepOf returns the step of the times if it is larger than the one asked for. Steps
// start at multiples of themselves. Times that are far apart because there is nothing
// between them usually don't, and if they do, the result is only less exact.
func stepOf(times []int64, step int64) int64 {
	if len(times) < 2 {
		return step
	}
	common := int64(0)
	for i := 1; i < len(times); i++ {
		common = gcd(common, times[i]-times[i-1])
	}
	if common <= step || times[0]%common != 0 {
		return step
	}
	return common
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return max(a, -a)
}

// An analysis asks for the same usage several times. Answers without anything are not
// kept, so that a service that recovers is noticed.
func (c *Client) cached(key string) *part {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.parts[key]
}

func (c *Client) cache(key string, p *part) {
	if !slices.ContainsFunc(p.series, func(s []series) bool { return len(s) > 0 }) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.parts) >= maxCached {
		clear(c.parts)
	}
	c.parts[key] = p
}

// upper returns a percentile of the values, which it sorts. Between two values it is the
// higher one, where other sources interpolate: a value that stands for a longer time than
// it should would otherwise make the result too low.
func upper(values []float64, quantile float64) float64 {
	slices.Sort(values)
	return values[int(math.Ceil(quantile*float64(len(values)-1)-1e-9))]
}

func median(values []float64) float64 {
	slices.Sort(values)
	middle := len(values) / 2
	if len(values)%2 == 1 {
		return values[middle]
	}
	return (values[middle-1] + values[middle]) / 2
}

func (s series) values() []float64 {
	out := make([]float64, len(s.points))
	for i, p := range s.points {
		out[i] = p.value
	}
	return out
}
