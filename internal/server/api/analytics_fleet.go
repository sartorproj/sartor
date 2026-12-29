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
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/workload"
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
	// RecommendedFrom is the first step with a recommended value (RFC 3339);
	// absent without any and while Partial.
	RecommendedFrom string `json:"recommendedFrom,omitempty"`
	FleetChanges
	// Errors lists the series that could not be read for some of the window.
	Errors []FleetError `json:"errors,omitempty"`
}

// FleetExcluded counts Tailorings whose workload is not totaled.
type FleetExcluded struct {
	// NotAnalyzed Tailorings have no last analysis, so their containers are
	// not known yet.
	NotAnalyzed int `json:"notAnalyzed"`
	// InvalidTarget Tailorings have a target that cannot be queried, for
	// example without a cluster although the Atelier sets a cluster label or
	// attribute.
	InvalidTarget int `json:"invalidTarget"`
	// TargetNotFound Tailorings have a workload that the last analysis did not
	// find, for example because it was deleted.
	TargetNotFound int `json:"targetNotFound"`
}

// FleetResource holds the totals of one resource, one value per timestamp;
// null where there is no data.
type FleetResource struct {
	Requested []*float64 `json:"requested"`
	Limits    []*float64 `json:"limits"`
	Usage     []*float64 `json:"usage"`
	// Recommended is Requested with the day's recommendations applied; absent
	// when none are recorded in the window.
	Recommended []*float64 `json:"recommended,omitempty"`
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

// matches reports whether the workload passes the filters.
func (q fleetQuery) matches(target autoscalingv1alpha1.TargetIdentity) bool {
	return (q.clusters == nil || q.clusters[target.Cluster]) &&
		(q.namespaces == nil || q.namespaces[target.Namespace])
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
	clusterLabel := factory.ClusterLabel(atelier)
	if clusterLabel == "" && len(q.clusters) > 0 {
		return nil, &statusError{
			status:  http.StatusBadRequest,
			message: "cluster needs an Atelier that sets prometheus.clusterLabel or metricsSource.clickhouse.clusterAttribute",
		}
	}
	items, err := h.listTailorings(ctx, "")
	if err != nil {
		return nil, internalError("Failed to list Tailorings: %v", err)
	}
	source, err := h.createPrometheusClient(ctx, atelier)
	if err != nil {
		return nil, internalError("Failed to create %s client: %v", factory.DisplayName(atelier), err)
	}
	// The generation changes with every edit of the Atelier's spec, so parts
	// read from another backend or cluster label are not reused.
	sourceKey := fmt.Sprintf("%s/%d", atelier.UID, atelier.Generation)
	// Read next to the series: OpenCost can take a while to answer.
	prices := make(chan SavingsPricing, 1)
	go func() {
		var p SavingsPricing
		h.addAtelierPrices(ctx, atelier, &p)
		prices <- p
	}()
	report, err := h.fleet.report(ctx, source, sourceKey, clusterLabel, items, q)
	if err != nil {
		return nil, err
	}
	if report.Savings != nil {
		report.Savings.addCost(<-prices)
	}
	return report, nil
}

// managedWorkload is a workload with a Tailoring.
type managedWorkload struct {
	metrics.WorkloadRef
	// history holds the daily recommendations of its Tailorings.
	history []autoscalingv1alpha1.RecommendationPoint
}

// workloadRefs is not nil even when empty: nil would select every pod.
func workloadRefs(workloads []managedWorkload) []metrics.WorkloadRef {
	refs := make([]metrics.WorkloadRef, 0, len(workloads))
	for _, w := range workloads {
		refs = append(refs, w.WorkloadRef)
	}
	return refs
}

// managedWorkloads returns the workloads of the given Tailorings with the
// containers of their last analysis, and counts the Tailorings left out. Two
// Tailorings with the same target are one workload.
func managedWorkloads(items []*autoscalingv1alpha1.Tailoring, clusterLabel string) ([]managedWorkload, FleetExcluded) {
	type target struct {
		namespace string
		metrics.Workload
	}
	byTarget := map[target]*managedWorkload{}
	var excluded FleetExcluded
	for _, t := range items {
		key := target{t.TargetNamespace(), workload.MetricsOf(t)}
		if t.Status.LastAnalysis == nil || len(t.Status.LastAnalysis.Containers) == 0 {
			excluded.NotAnalyzed++
			continue
		}
		if targetGone(t) {
			excluded.TargetNotFound++
			continue
		}
		if !validFleetTarget(key.namespace, key.Workload, clusterLabel, t.Status.LastAnalysis.Containers) {
			excluded.InvalidTarget++
			continue
		}
		w := byTarget[key]
		if w == nil {
			w = &managedWorkload{WorkloadRef: metrics.WorkloadRef{Namespace: key.namespace, Workload: key.Workload}}
			byTarget[key] = w
		}
		for _, c := range t.Status.LastAnalysis.Containers {
			w.Containers = append(w.Containers, c.Name)
		}
		w.history = append(w.history, t.Status.RecommendationHistory...)
	}

	workloads := make([]managedWorkload, 0, len(byTarget))
	for _, w := range byTarget {
		slices.Sort(w.Containers)
		w.Containers = slices.Compact(w.Containers)
		workloads = append(workloads, *w)
	}
	// A stable order keeps the cache key of the same workloads the same.
	slices.SortFunc(workloads, func(a, b managedWorkload) int {
		return slices.Compare(
			[]string{a.Cluster, a.Namespace, a.Kind, a.Name, string(a.Pods), a.Others},
			[]string{b.Cluster, b.Namespace, b.Kind, b.Name, string(b.Pods), b.Others})
	})
	return workloads, excluded
}

func validFleetTarget(namespace string, w metrics.Workload, clusterLabel string, containers []autoscalingv1alpha1.ContainerRecommendation) bool {
	// The rules for an attribute also accept every valid label name.
	if metrics.ValidateClusterAttribute(clusterLabel, w.Cluster) != nil {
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
// is done, and adds what the Tailorings recorded.
func (c *fleetCache) report(
	ctx context.Context, source metrics.Source, sourceKey, clusterLabel string,
	items []autoscalingv1alpha1.Tailoring, q fleetQuery,
) (*FleetReport, error) {
	matching := make([]*autoscalingv1alpha1.Tailoring, 0, len(items))
	for i := range items {
		if q.matches(items[i].TargetIdentity()) {
			matching = append(matching, &items[i])
		}
	}
	workloads, excluded := managedWorkloads(matching, clusterLabel)
	now := time.Now()
	start, end := q.window.timeRange(now)
	report := &FleetReport{
		Scope: q.scope, Workloads: len(workloads), Window: hours(q.window.length), Step: hours(q.window.step),
		Timestamps: []int64{},
	}
	if excluded != (FleetExcluded{}) {
		report.Excluded = &excluded
	}
	reader, ok := source.(metrics.FleetReader)
	if !ok {
		report.FleetChanges = fleetChanges(items, q, start, nil)
		return report, nil
	}
	report.Supported = true

	base := metrics.FleetQuery{
		Clusters: slices.Sorted(maps.Keys(q.clusters)), Namespaces: slices.Sorted(maps.Keys(q.namespaces)),
		Start: start, End: end, Step: q.window.step,
	}
	report.Timestamps = base.Steps()
	report.FleetChanges = fleetChanges(items, q, start, report.Timestamps)
	total := newFleetTotal(report.Timestamps)
	if q.scope == fleetScopeAll || len(workloads) > 0 {
		get := func(day metrics.FleetQuery) *fleetPart {
			finished := !now.Before(day.Start.Add(fleetDay))
			return c.get(fleetKey(sourceKey, day), finished, func(ctx context.Context) (*metrics.FleetSeries, error) {
				return reader.GetFleetSeries(ctx, day)
			})
		}
		if q.scope == fleetScopeManaged {
			base.Workloads = workloadRefs(workloads)
		}
		days := fleetDays(base)
		parts := make([]*fleetPart, len(days))
		for i, day := range days {
			parts[i] = get(day)
		}
		// Asked for last, so that the recommendations do not delay the rest.
		recommendations := make([]dayRecommendation, len(days))
		for i, day := range days {
			recommendations[i] = recommendationOn(day.Start, workloads)
			if refs := recommendations[i].counterpart(q.scope); len(refs) > 0 {
				day.Workloads, day.RequestedOnly, day.CountWithoutLimit = refs, true, false
				recommendations[i].part = get(day)
			}
		}
		for i := range days {
			for _, p := range []*fleetPart{parts[i], recommendations[i].part} {
				if p.wait(ctx) && p.err != nil {
					return nil, internalError("Failed to read the fleet series: %v", p.err)
				}
			}
			if parts[i].ready() {
				total.add(parts[i].series)
			}
			report.Partial = report.Partial || !parts[i].ready() || !recommendations[i].ready(q.scope)
			total.addRecommendation(days[i].Steps(), recommendations[i], q.scope)
		}
	}

	report.CPU, report.Memory = fleetResource(total.cpu, 1), fleetResource(total.memory, bytesPerGiB)
	report.Errors = total.errors
	if !report.Partial {
		report.DataFrom = fleetTime(firstFleetData(report.Timestamps, &total.cpu.FleetResource, &total.memory.FleetResource))
		report.RecommendedFrom = fleetTime(firstValue(report.Timestamps, total.cpu.recommended, total.memory.recommended))
	}
	return report, nil
}

// fleetTime formats a step, or returns "" when there is none.
func fleetTime(ts int64, ok bool) string {
	if !ok {
		return ""
	}
	return time.Unix(ts, 0).UTC().Format(time.RFC3339)
}

// wait waits for the part until ctx is done and reports whether it is ready.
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

// resourceTotal is the totals of one resource with the recommended ones,
// which are nil without any recommendation.
type resourceTotal struct {
	metrics.FleetResource
	recommended []*float64
}

// fleetTotal puts the parts of a window together.
type fleetTotal struct {
	index       map[int64]int
	cpu, memory resourceTotal
	errors      []FleetError
}

func newFleetTotal(timestamps []int64) *fleetTotal {
	t := &fleetTotal{index: make(map[int64]int, len(timestamps))}
	for i, ts := range timestamps {
		t.index[ts] = i
	}
	for _, r := range []*resourceTotal{&t.cpu, &t.memory} {
		for _, values := range fleetValueSlices(&r.FleetResource) {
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
	for _, r := range []struct {
		into *resourceTotal
		from *metrics.FleetResource
	}{{&t.cpu, &part.CPU}, {&t.memory, &part.Memory}} {
		from := fleetValueSlices(r.from)
		for s, into := range fleetValueSlices(&r.into.FleetResource) {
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
		t.addError(e.Resource, e.Series, e.Err)
	}
}

// addError keeps the first message of a series; the days usually fail alike.
func (t *fleetTotal) addError(resourceType, series string, err error) {
	if !slices.ContainsFunc(t.errors, func(e FleetError) bool { return e.Resource == resourceType && e.Series == series }) {
		t.errors = append(t.errors, FleetError{Resource: resourceType, Series: series, Message: strings.TrimSpace(err.Error())})
	}
}

// fleetResource converts r to its JSON form, divided by unit.
func fleetResource(r resourceTotal, unit float64) *FleetResource {
	scaled := func(values []*float64) []*float64 {
		if values == nil {
			return nil
		}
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
		Requested: scaled(r.Requested), Limits: scaled(r.Limits), Usage: scaled(r.Usage), Recommended: scaled(r.recommended),
		ContainersWithoutLimit: r.ContainersWithoutLimit,
	}
}

// fleetHasData reports whether any series of s has a value.
func fleetHasData(s *metrics.FleetSeries) bool {
	_, ok := firstFleetData(s.Timestamps, &s.CPU, &s.Memory)
	return ok
}

func firstFleetData(timestamps []int64, resources ...*metrics.FleetResource) (int64, bool) {
	var series [][]*float64
	for _, r := range resources {
		for _, values := range fleetValueSlices(r) {
			series = append(series, *values)
		}
	}
	return firstValue(timestamps, series...)
}

// firstValue returns the first timestamp at which any series has a value.
func firstValue(timestamps []int64, series ...[]*float64) (int64, bool) {
	for i, ts := range timestamps {
		for _, values := range series {
			if i < len(values) && values[i] != nil {
				return ts, true
			}
		}
	}
	return 0, false
}
