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

package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
)

const (
	fleetScopeManaged = "managed"
	fleetScopeAll     = "all"

	// fleetAnswerTimeout is when GetFleet answers with the parts that are
	// ready. It leaves room below the API server's write timeout of 15s.
	fleetAnswerTimeout = 12 * time.Second

	fleetDay = 24 * time.Hour
)

// fleetWindow is a supported window. Its step divides a day, so that the
// window can be read in parts of a day.
type fleetWindow struct{ length, step time.Duration }

// fleetWindows are the supported windows, the default first.
var fleetWindows = []fleetWindow{
	{168 * time.Hour, time.Hour},
	{336 * time.Hour, 2 * time.Hour},
	{720 * time.Hour, 4 * time.Hour},
}

func hours(d time.Duration) string { return fmt.Sprintf("%dh", int(d/time.Hour)) }

// FleetReport is the data returned by GetFleet.
type FleetReport struct {
	// Scope is managed or all.
	Scope string `json:"scope"`
	// Workloads is the number of workloads with a Tailoring that match the
	// filters and can be totaled; in scope managed, the ones totaled.
	Workloads int `json:"workloads"`
	// Excluded counts the other Tailorings that match the filters; absent
	// when there are none.
	Excluded *FleetExcluded `json:"excluded,omitempty"`
	Window   string         `json:"window"`
	Step     string         `json:"step"`
	// Supported is false when the metrics source has no fleet series; the
	// timestamps are then empty and the resources absent.
	Supported bool `json:"supported"`
	// Partial is true when some of the window was not read in time. The
	// steps concerned are null; a later request gets them.
	Partial bool `json:"partial"`
	// DataFrom is the first step with data (RFC 3339); absent without any and
	// while Partial.
	DataFrom string `json:"dataFrom,omitempty"`
	// Timestamps are the steps in Unix seconds.
	Timestamps []int64 `json:"timestamps"`
	// CPU is in cores, Memory in GiB.
	CPU    *FleetResource `json:"cpu,omitempty"`
	Memory *FleetResource `json:"memory,omitempty"`
	// Errors lists the series that could not be read for some of the window.
	Errors []FleetError `json:"errors,omitempty"`
}

// FleetExcluded counts Tailorings whose workload is not totaled.
type FleetExcluded struct {
	// NotAnalyzed Tailorings have no last analysis, so their containers are
	// not known yet.
	NotAnalyzed int `json:"notAnalyzed"`
	// InvalidTarget Tailorings have a target that cannot be queried, for
	// example without a cluster although the Atelier sets a clusterLabel.
	InvalidTarget int `json:"invalidTarget"`
}

// FleetResource holds the totals of one resource, one value per timestamp;
// null where there is no data.
type FleetResource struct {
	Requested []*float64 `json:"requested"`
	Limits    []*float64 `json:"limits"`
	Usage     []*float64 `json:"usage"`
	// ContainersWithoutLimit is counted at the last timestamp; absent when
	// unknown.
	ContainersWithoutLimit *int32 `json:"containersWithoutLimit,omitempty"`
}

// FleetError tells why values of a series are missing.
type FleetError struct {
	// Resource is cpu or memory.
	Resource string `json:"resource"`
	// Series is the field of the resource.
	Series  string `json:"series"`
	Message string `json:"message"`
}

// fleetQuery is the parsed query string of GetFleet.
type fleetQuery struct {
	scope                string
	window               fleetWindow
	clusters, namespaces map[string]bool
}

func parseFleetQuery(query url.Values) (fleetQuery, error) {
	q := fleetQuery{scope: fleetScopeManaged, window: fleetWindows[0]}
	if raw, ok, err := singleParam(query, "scope"); err != nil {
		return q, err
	} else if ok && raw != "" {
		if raw != fleetScopeManaged && raw != fleetScopeAll {
			return q, fmt.Errorf("invalid scope %q: must be managed or all", raw)
		}
		q.scope = raw
	}
	if raw, ok, err := singleParam(query, "window"); err != nil {
		return q, err
	} else if ok && raw != "" {
		i := slices.IndexFunc(fleetWindows, func(w fleetWindow) bool { return hours(w.length) == raw })
		if i < 0 {
			return q, fmt.Errorf("invalid window %q: must be 168h, 336h or 720h", raw)
		}
		q.window = fleetWindows[i]
	}
	var err error
	if q.clusters, err = setParam(query, "cluster", func(v string) (string, bool) { return v, true }, ""); err != nil {
		return q, err
	}
	q.namespaces, err = setParam(query, "namespace", func(v string) (string, bool) {
		return v, len(validation.IsDNS1123Label(v)) == 0
	}, "a Kubernetes namespace name")
	return q, err
}

// matches reports whether the workload of t passes the filters.
func (q fleetQuery) matches(t *autoscalingv1alpha1.Tailoring) bool {
	return (q.clusters == nil || q.clusters[t.Spec.Target.Cluster]) &&
		(q.namespaces == nil || q.namespaces[t.TargetNamespace()])
}

// timeRange returns the first and last step of the window up to now.
func (w fleetWindow) timeRange(now time.Time) (start, end time.Time) {
	end = now.UTC().Truncate(w.step)
	return end.Add(w.step - w.length), end
}

// GetFleet returns the total requests, limits and average usage over time of
// the workloads with a Tailoring (scope=managed) or of every pod (scope=all).
// The window is read in parts of one UTC day, which are cached; what is not
// ready within fleetAnswerTimeout is left out and finishes in the background.
func (h *Handler) GetFleet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "malformed query string: "+err.Error())
		return
	}
	q, err := parseFleetQuery(values)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), fleetAnswerTimeout)
	defer cancel()
	report, err := h.fleetReport(ctx, q)
	if err != nil {
		status := statusOf(err)
		var nf *notFoundError
		if errors.As(err, &nf) {
			status = http.StatusNotFound
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, Response{Success: true, Data: report})
}

func (h *Handler) fleetReport(ctx context.Context, q fleetQuery) (*FleetReport, error) {
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		return nil, err
	}
	clusterLabel := atelier.Spec.Prometheus.ClusterLabel
	if clusterLabel == "" && len(q.clusters) > 0 {
		return nil, &statusError{status: http.StatusBadRequest, message: "cluster needs an Atelier that sets prometheus.clusterLabel"}
	}
	items, err := h.listTailorings(ctx, "")
	if err != nil {
		return nil, internalError("Failed to list Tailorings: %v", err)
	}
	source, err := h.createPrometheusClient(ctx, atelier)
	if err != nil {
		return nil, internalError("Failed to create Prometheus client: %v", err)
	}
	// The generation changes with every edit of the Atelier's spec, so parts
	// read from another backend or cluster label are not reused.
	sourceKey := fmt.Sprintf("%s/%d", atelier.UID, atelier.Generation)
	return h.fleet.report(ctx, source, sourceKey, clusterLabel, items, q)
}

// managedWorkloads returns the workloads of the Tailorings that match q with
// the containers of their last analysis, and counts the Tailorings left out.
// Two Tailorings with the same target are one workload.
func managedWorkloads(items []autoscalingv1alpha1.Tailoring, clusterLabel string, q fleetQuery) ([]metrics.WorkloadRef, FleetExcluded) {
	type target struct {
		namespace string
		metrics.Workload
	}
	containers := map[target]map[string]bool{}
	var excluded FleetExcluded
	for i := range items {
		t := &items[i]
		if !q.matches(t) {
			continue
		}
		key := target{t.TargetNamespace(), metrics.Workload{
			Kind: t.Spec.Target.Kind, Name: t.Spec.Target.Name, Cluster: t.Spec.Target.Cluster,
		}}
		if t.Status.LastAnalysis == nil || len(t.Status.LastAnalysis.Containers) == 0 {
			excluded.NotAnalyzed++
			continue
		}
		if !validFleetTarget(key.namespace, key.Workload, clusterLabel, t.Status.LastAnalysis.Containers) {
			excluded.InvalidTarget++
			continue
		}
		if containers[key] == nil {
			containers[key] = map[string]bool{}
		}
		for _, c := range t.Status.LastAnalysis.Containers {
			containers[key][c.Name] = true
		}
	}

	// Not nil even when empty: nil would select every pod.
	refs := make([]metrics.WorkloadRef, 0, len(containers))
	for key, names := range containers {
		refs = append(refs, metrics.WorkloadRef{
			Namespace: key.namespace, Workload: key.Workload, Containers: slices.Sorted(maps.Keys(names)),
		})
	}
	// A stable order keeps the cache key of the same workloads the same.
	slices.SortFunc(refs, func(a, b metrics.WorkloadRef) int {
		return slices.Compare(
			[]string{a.Cluster, a.Namespace, a.Kind, a.Name},
			[]string{b.Cluster, b.Namespace, b.Kind, b.Name})
	})
	return refs, excluded
}

func validFleetTarget(namespace string, w metrics.Workload, clusterLabel string, containers []autoscalingv1alpha1.ContainerRecommendation) bool {
	if metrics.ValidateCluster(clusterLabel, w.Cluster) != nil {
		return false
	}
	if _, err := metrics.PodNameRegex(w); err != nil {
		return false
	}
	return !slices.ContainsFunc(containers, func(c autoscalingv1alpha1.ContainerRecommendation) bool {
		return c.Name == "" || metrics.ValidateQueryTarget(namespace, w, c.Name) != nil
	})
}

// report reads the fleet series of q from source, waiting for them until ctx
// is done.
func (c *fleetCache) report(
	ctx context.Context, source metrics.Source, sourceKey, clusterLabel string,
	items []autoscalingv1alpha1.Tailoring, q fleetQuery,
) (*FleetReport, error) {
	workloads, excluded := managedWorkloads(items, clusterLabel, q)
	report := &FleetReport{
		Scope: q.scope, Workloads: len(workloads), Window: hours(q.window.length), Step: hours(q.window.step),
		Timestamps: []int64{},
	}
	if excluded != (FleetExcluded{}) {
		report.Excluded = &excluded
	}
	reader, ok := source.(metrics.FleetReader)
	if !ok {
		return report, nil
	}
	report.Supported = true

	now := time.Now()
	start, end := q.window.timeRange(now)
	base := metrics.FleetQuery{
		Clusters: slices.Sorted(maps.Keys(q.clusters)), Namespaces: slices.Sorted(maps.Keys(q.namespaces)),
		Start: start, End: end, Step: q.window.step,
	}
	if q.scope == fleetScopeManaged {
		base.Workloads = workloads
	}
	report.Timestamps = base.Steps()
	total := newFleetTotal(report.Timestamps)
	if q.scope == fleetScopeAll || len(workloads) > 0 {
		var parts []*fleetPart
		for _, day := range fleetDays(base) {
			finished := !now.Before(day.Start.Add(fleetDay))
			parts = append(parts, c.get(fleetKey(sourceKey, day), finished, func(ctx context.Context) (*metrics.FleetSeries, error) {
				return reader.GetFleetSeries(ctx, day)
			}))
		}
		for _, p := range parts {
			if !p.wait(ctx) {
				report.Partial = true
				continue
			}
			if p.err != nil {
				return nil, internalError("Failed to read the fleet series: %v", p.err)
			}
			total.add(p.series)
		}
	}

	report.CPU, report.Memory = fleetResource(total.cpu, 1), fleetResource(total.memory, bytesPerGiB)
	report.Errors = total.errors
	if first, ok := firstFleetData(report.Timestamps, &total.cpu, &total.memory); ok && !report.Partial {
		report.DataFrom = time.Unix(first, 0).UTC().Format(time.RFC3339)
	}
	return report, nil
}

// wait waits for the part until ctx is done and reports whether it is ready.
// A part that was not started never is.
func (p *fleetPart) wait(ctx context.Context) bool {
	if p == nil {
		return false
	}
	select {
	case <-p.done:
	case <-ctx.Done():
	}
	return p.ready()
}

// fleetDays splits q into one query per UTC day, newest first. The first day
// is read whole, although q may start in the middle of it, so that the part
// is the same all day long. Only the newest one counts the containers without
// a limit.
func fleetDays(q metrics.FleetQuery) []metrics.FleetQuery {
	var out []metrics.FleetQuery
	for day := q.End.UTC().Truncate(fleetDay); day.Add(fleetDay).After(q.Start); day = day.Add(-fleetDay) {
		part := q
		part.Start, part.End = day, day.Add(fleetDay-q.Step)
		if part.End.After(q.End) {
			part.End = q.End
		}
		part.CountWithoutLimit = len(out) == 0
		out = append(out, part)
	}
	return out
}

// fleetKey identifies the result of q on a source.
func fleetKey(sourceKey string, q metrics.FleetQuery) string {
	h := sha256.New()
	// Nil and empty workloads differ in JSON too. Encoding plain strings and
	// times into a hash cannot fail.
	_ = json.NewEncoder(h).Encode(struct {
		Source string
		Query  metrics.FleetQuery
	}{sourceKey, q})
	return string(h.Sum(nil))
}

// fleetTotal puts the parts of a window together.
type fleetTotal struct {
	index       map[int64]int
	cpu, memory metrics.FleetResource
	errors      []FleetError
}

func newFleetTotal(timestamps []int64) *fleetTotal {
	t := &fleetTotal{index: make(map[int64]int, len(timestamps))}
	for i, ts := range timestamps {
		t.index[ts] = i
	}
	for _, r := range []*metrics.FleetResource{&t.cpu, &t.memory} {
		for _, values := range fleetValueSlices(r) {
			*values = make([]*float64, len(timestamps))
		}
	}
	return t
}

// fleetValueSlices returns the series of r, always in the same order.
func fleetValueSlices(r *metrics.FleetResource) [3]*[]*float64 {
	return [3]*[]*float64{&r.Requested, &r.Limits, &r.Usage}
}

func (t *fleetTotal) add(part *metrics.FleetSeries) {
	for _, r := range []struct{ into, from *metrics.FleetResource }{{&t.cpu, &part.CPU}, {&t.memory, &part.Memory}} {
		from := fleetValueSlices(r.from)
		for s, into := range fleetValueSlices(r.into) {
			for i, v := range *from[s] {
				if at, ok := t.index[part.Timestamps[i]]; ok {
					(*into)[at] = v
				}
			}
		}
		if r.from.ContainersWithoutLimit != nil {
			r.into.ContainersWithoutLimit = r.from.ContainersWithoutLimit
		}
	}
	for _, e := range part.Errors {
		// One message per series is enough; the days usually fail alike.
		if !slices.ContainsFunc(t.errors, func(f FleetError) bool { return f.Resource == e.Resource && f.Series == e.Series }) {
			t.errors = append(t.errors, FleetError{Resource: e.Resource, Series: e.Series, Message: strings.TrimSpace(e.Err.Error())})
		}
	}
}

// fleetResource converts r to its JSON form, divided by unit.
func fleetResource(r metrics.FleetResource, unit float64) *FleetResource {
	scaled := func(values []*float64) []*float64 {
		out := make([]*float64, len(values))
		for i, v := range values {
			if v != nil {
				s := *v / unit
				out[i] = &s
			}
		}
		return out
	}
	return &FleetResource{
		Requested: scaled(r.Requested), Limits: scaled(r.Limits), Usage: scaled(r.Usage),
		ContainersWithoutLimit: r.ContainersWithoutLimit,
	}
}

// fleetHasData reports whether any series of s has a value.
func fleetHasData(s *metrics.FleetSeries) bool {
	_, ok := firstFleetData(s.Timestamps, &s.CPU, &s.Memory)
	return ok
}

func firstFleetData(timestamps []int64, resources ...*metrics.FleetResource) (int64, bool) {
	for i, ts := range timestamps {
		for _, r := range resources {
			for _, values := range fleetValueSlices(r) {
				if i < len(*values) && (*values)[i] != nil {
					return ts, true
				}
			}
		}
	}
	return 0, false
}
