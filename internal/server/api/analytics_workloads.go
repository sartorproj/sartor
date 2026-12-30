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
	"cmp"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

const (
	defaultWorkloadsLimit = 50
	maxWorkloadsLimit     = 500
	maxSearchLength       = 253
	defaultWorkloadsSort  = "cluster"
)

// Directions of a workload's recommended request change: over-provisioned
// workloads get lower requests, under-provisioned ones higher requests.
const (
	directionOver      = "over"
	directionUnder     = "under"
	directionUnchanged = "unchanged"
	directionMixed     = "mixed"
)

// Autoscaler kinds of a workload. An HPA owned by a KEDA ScaledObject counts
// as KEDA, not HPA.
const (
	autoscalerHPA  = "HPA"
	autoscalerKEDA = "KEDA"
	autoscalerVPA  = "VPA"
	// autoscalerNone selects workloads without autoscalers in a filter.
	autoscalerNone = "none"
)

var (
	workloadDirections = []string{directionOver, directionUnder, directionUnchanged, directionMixed}
	autoscalerFilters  = []string{autoscalerHPA, autoscalerKEDA, autoscalerVPA, autoscalerNone}
	kindPattern        = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,62}$`)
)

// WorkloadCPU is the CPU request change of one workload in cores.
type WorkloadCPU struct {
	// CurrentPerPodCores sums the current requests of one pod.
	CurrentPerPodCores float64 `json:"currentPerPodCores"`
	// RecommendedPerPodCores is CurrentPerPodCores with the recommendation
	// applied; a container without both requests keeps its current request.
	RecommendedPerPodCores float64 `json:"recommendedPerPodCores"`
	// TotalRequestedCores and TotalRecommendedCores are the per-pod figures
	// x replicas.
	TotalRequestedCores   float64  `json:"totalRequestedCores"`
	TotalRecommendedCores float64  `json:"totalRecommendedCores"`
	ReclaimableCores      float64  `json:"reclaimableCores"`
	IncreaseCores         float64  `json:"increaseCores"`
	NetCores              float64  `json:"netCores"`
	NetPercent            *float64 `json:"netPercent"`
}

// WorkloadMemory is the memory request change of one workload in GiB.
type WorkloadMemory struct {
	CurrentPerPodGiB     float64  `json:"currentPerPodGiB"`
	RecommendedPerPodGiB float64  `json:"recommendedPerPodGiB"`
	TotalRequestedGiB    float64  `json:"totalRequestedGiB"`
	TotalRecommendedGiB  float64  `json:"totalRecommendedGiB"`
	ReclaimableGiB       float64  `json:"reclaimableGiB"`
	IncreaseGiB          float64  `json:"increaseGiB"`
	NetGiB               float64  `json:"netGiB"`
	NetPercent           *float64 `json:"netPercent"`
}

// WorkloadSavings is the request change of the workload of one Tailoring.
type WorkloadSavings struct {
	Cluster string `json:"cluster"`
	// Namespace and Tailoring name the Tailoring.
	Namespace    string `json:"namespace"`
	Tailoring    string `json:"tailoring"`
	WorkloadKind string `json:"workloadKind"`
	// WorkloadGroup is the API group of the kind, unless that is apps, and
	// WorkloadComponent the part of the workload that is sized, for kinds with
	// several.
	WorkloadGroup     string `json:"workloadGroup,omitempty"`
	WorkloadComponent string `json:"workloadComponent,omitempty"`
	WorkloadName      string `json:"workloadName"`
	WorkloadNamespace string `json:"workloadNamespace"`
	// Included tells whether the Tailoring counts in the savings totals.
	Included bool `json:"included"`
	// ExcludedReason is noAnalysis, targetNotFound, noReplicas or noCurrentRequest; null
	// when included.
	ExcludedReason *string `json:"excludedReason"`
	// Replicas is status.lastAnalysis.replicas; null when unknown.
	Replicas *int32 `json:"replicas"`
	// PodSecondsPerDay is status.lastAnalysis.podSecondsPerDay, for pods that
	// run to completion. The totals count the average number of pods.
	PodSecondsPerDay *int64 `json:"podSecondsPerDay,omitempty"`
	// Direction, CPU and Memory are null when the Tailoring is excluded.
	Direction *string         `json:"direction"`
	CPU       *WorkloadCPU    `json:"cpu"`
	Memory    *WorkloadMemory `json:"memory"`
	// Cost is only present for included Tailorings when a price or a pricing
	// provider is given.
	Cost *CostSavings `json:"cost,omitempty"`
	// AutoscalerKinds lists HPA, KEDA and VPA, in this order, when detected.
	AutoscalerKinds []string `json:"autoscalerKinds"`
	// AutoscalerConflicts is the number of entries in status.scaling.conflicts.
	AutoscalerConflicts int `json:"autoscalerConflicts"`
}

// WorkloadSavingsReport is the data returned by GetWorkloadSavings.
type WorkloadSavingsReport struct {
	// Workloads is one page of the matching rows.
	Workloads []WorkloadSavings `json:"workloads"`
	// Total is the number of matching rows over all pages.
	Total  int `json:"total"`
	Offset int `json:"offset"`
	Limit  int `json:"limit"`
	// NextOffset is the offset of the next page; null on the last page.
	NextOffset *int   `json:"nextOffset"`
	Sort       string `json:"sort"`
	Order      string `json:"order"`
	// Totals and Tailorings cover the matching rows over all pages.
	Totals     SavingsAmounts  `json:"totals"`
	Tailorings SavingsCounts   `json:"tailorings"`
	Pricing    *SavingsPricing `json:"pricing,omitempty"`
}

// autoscalerSummary returns the autoscaler kinds detected for a workload and
// the number of autoscaler conflicts. Unknown autoscaler kinds are ignored.
func autoscalerSummary(status *autoscalingv1alpha1.TailoringStatus) ([]string, int) {
	found := map[string]bool{autoscalerVPA: status.VPADetected}
	for _, a := range status.Autoscalers {
		switch {
		case a.Kind == autoscalingv1alpha1.AutoscalerKindScaledObject,
			a.Kind == autoscalingv1alpha1.AutoscalerKindHPA && a.ManagedBy != "":
			found[autoscalerKEDA] = true
		case a.Kind == autoscalingv1alpha1.AutoscalerKindHPA:
			found[autoscalerHPA] = true
		case a.Kind == autoscalingv1alpha1.AutoscalerKindVPA:
			found[autoscalerVPA] = true
		}
	}
	kinds := make([]string, 0, 3)
	for _, k := range []string{autoscalerHPA, autoscalerKEDA, autoscalerVPA} {
		if found[k] {
			kinds = append(kinds, k)
		}
	}
	conflicts := 0
	if status.Scaling != nil {
		conflicts = len(status.Scaling.Conflicts)
	}
	return kinds, conflicts
}

// workloadDirection classifies a workload by the sign of its per-pod net
// CPU and memory change (current - recommended).
func workloadDirection(netMilli, netBytes float64) string {
	switch {
	case netMilli > 0 && netBytes < 0, netMilli < 0 && netBytes > 0:
		return directionMixed
	case netMilli > 0 || netBytes > 0:
		return directionOver
	case netMilli < 0 || netBytes < 0:
		return directionUnder
	default:
		return directionUnchanged
	}
}

// buildWorkloadRow builds the row of Tailoring t from the result of
// evaluateSavings.
func buildWorkloadRow(t *autoscalingv1alpha1.Tailoring, ts tailoringSavings, reason string, prices SavingsPricing) WorkloadSavings {
	kinds, conflicts := autoscalerSummary(&t.Status)
	row := WorkloadSavings{
		Cluster:             t.Spec.Target.Cluster,
		Namespace:           t.Namespace,
		Tailoring:           t.Name,
		WorkloadKind:        t.Spec.Target.Kind,
		WorkloadGroup:       targetGroup(t),
		WorkloadComponent:   t.Spec.Target.Component,
		WorkloadName:        t.Spec.Target.Name,
		WorkloadNamespace:   t.TargetNamespace(),
		Included:            reason == "",
		AutoscalerKinds:     kinds,
		AutoscalerConflicts: conflicts,
	}
	if a := t.Status.LastAnalysis; a != nil && a.Replicas != nil && *a.Replicas >= 0 && reason != excludedTargetNotFound {
		replicas := *a.Replicas
		row.Replicas = &replicas
	}
	if a := t.Status.LastAnalysis; a != nil && a.PodSecondsPerDay != nil && reason != excludedTargetNotFound {
		seconds := *a.PodSecondsPerDay
		row.PodSecondsPerDay = &seconds
	}
	if reason != "" {
		row.ExcludedReason = &reason
		return row
	}

	var acc savingsAccumulator
	acc.add(ts)
	amounts := acc.amounts(prices)
	direction := workloadDirection(ts.perPodNetMilli, ts.perPodNetBytes)
	row.Direction = &direction
	row.CPU = &WorkloadCPU{
		CurrentPerPodCores:     ts.perPodRequestedMilli / 1000,
		RecommendedPerPodCores: (ts.perPodRequestedMilli - ts.perPodNetMilli) / 1000,
		TotalRequestedCores:    amounts.CPU.TotalRequestedCores,
		TotalRecommendedCores:  (acc.requestedMilli - acc.reclaimMilli + acc.increaseMilli) / 1000,
		ReclaimableCores:       amounts.CPU.ReclaimableCores,
		IncreaseCores:          amounts.CPU.IncreaseCores,
		NetCores:               amounts.CPU.NetCores,
		NetPercent:             amounts.CPU.NetPercent,
	}
	row.Memory = &WorkloadMemory{
		CurrentPerPodGiB:     ts.perPodRequestedBytes / bytesPerGiB,
		RecommendedPerPodGiB: (ts.perPodRequestedBytes - ts.perPodNetBytes) / bytesPerGiB,
		TotalRequestedGiB:    amounts.Memory.TotalRequestedGiB,
		TotalRecommendedGiB:  (acc.requestedBytes - acc.reclaimBytes + acc.increaseBytes) / bytesPerGiB,
		ReclaimableGiB:       amounts.Memory.ReclaimableGiB,
		IncreaseGiB:          amounts.Memory.IncreaseGiB,
		NetGiB:               amounts.Memory.NetGiB,
		NetPercent:           amounts.Memory.NetPercent,
	}
	row.Cost = amounts.Cost
	return row
}

// workloadSortKey is a sort parameter value: a text or a numeric row field.
type workloadSortKey struct {
	name   string
	text   func(*WorkloadSavings) string
	number func(*WorkloadSavings) *float64
	// needsPrice keys are only valid with a price parameter.
	needsPrice bool
}

func textSortKey(name string, f func(*WorkloadSavings) string) workloadSortKey {
	return workloadSortKey{name: name, text: f}
}

func cpuSortKey(name string, f func(*WorkloadCPU) *float64) workloadSortKey {
	return workloadSortKey{name: "cpu." + name, number: func(w *WorkloadSavings) *float64 {
		if w.CPU == nil {
			return nil
		}
		return f(w.CPU)
	}}
}

func memorySortKey(name string, f func(*WorkloadMemory) *float64) workloadSortKey {
	return workloadSortKey{name: "memory." + name, number: func(w *WorkloadSavings) *float64 {
		if w.Memory == nil {
			return nil
		}
		return f(w.Memory)
	}}
}

func costSortKey(name string, f func(*CostSavings) float64) workloadSortKey {
	return workloadSortKey{name: "cost." + name, needsPrice: true, number: func(w *WorkloadSavings) *float64 {
		if w.Cost == nil {
			return nil
		}
		v := f(w.Cost)
		return &v
	}}
}

// workloadSortKeyList lists the sort keys in the order of the row fields.
var workloadSortKeyList = []workloadSortKey{
	textSortKey("cluster", func(w *WorkloadSavings) string { return w.Cluster }),
	textSortKey("namespace", func(w *WorkloadSavings) string { return w.Namespace }),
	textSortKey("tailoring", func(w *WorkloadSavings) string { return w.Tailoring }),
	textSortKey("workloadKind", func(w *WorkloadSavings) string { return w.WorkloadKind }),
	textSortKey("workloadName", func(w *WorkloadSavings) string { return w.WorkloadName }),
	textSortKey("workloadNamespace", func(w *WorkloadSavings) string { return w.WorkloadNamespace }),
	{name: "replicas", number: func(w *WorkloadSavings) *float64 {
		if w.Replicas == nil {
			return nil
		}
		v := float64(*w.Replicas)
		return &v
	}},
	cpuSortKey("currentPerPodCores", func(c *WorkloadCPU) *float64 { return &c.CurrentPerPodCores }),
	cpuSortKey("recommendedPerPodCores", func(c *WorkloadCPU) *float64 { return &c.RecommendedPerPodCores }),
	cpuSortKey("totalRequestedCores", func(c *WorkloadCPU) *float64 { return &c.TotalRequestedCores }),
	cpuSortKey("totalRecommendedCores", func(c *WorkloadCPU) *float64 { return &c.TotalRecommendedCores }),
	cpuSortKey("reclaimableCores", func(c *WorkloadCPU) *float64 { return &c.ReclaimableCores }),
	cpuSortKey("increaseCores", func(c *WorkloadCPU) *float64 { return &c.IncreaseCores }),
	cpuSortKey("netCores", func(c *WorkloadCPU) *float64 { return &c.NetCores }),
	cpuSortKey("netPercent", func(c *WorkloadCPU) *float64 { return c.NetPercent }),
	memorySortKey("currentPerPodGiB", func(m *WorkloadMemory) *float64 { return &m.CurrentPerPodGiB }),
	memorySortKey("recommendedPerPodGiB", func(m *WorkloadMemory) *float64 { return &m.RecommendedPerPodGiB }),
	memorySortKey("totalRequestedGiB", func(m *WorkloadMemory) *float64 { return &m.TotalRequestedGiB }),
	memorySortKey("totalRecommendedGiB", func(m *WorkloadMemory) *float64 { return &m.TotalRecommendedGiB }),
	memorySortKey("reclaimableGiB", func(m *WorkloadMemory) *float64 { return &m.ReclaimableGiB }),
	memorySortKey("increaseGiB", func(m *WorkloadMemory) *float64 { return &m.IncreaseGiB }),
	memorySortKey("netGiB", func(m *WorkloadMemory) *float64 { return &m.NetGiB }),
	memorySortKey("netPercent", func(m *WorkloadMemory) *float64 { return m.NetPercent }),
	costSortKey("reclaimablePerHour", func(c *CostSavings) float64 { return c.ReclaimablePerHour }),
	costSortKey("increasePerHour", func(c *CostSavings) float64 { return c.IncreasePerHour }),
	costSortKey("netPerHour", func(c *CostSavings) float64 { return c.NetPerHour }),
	costSortKey("reclaimablePerMonth", func(c *CostSavings) float64 { return c.ReclaimablePerMonth }),
	costSortKey("increasePerMonth", func(c *CostSavings) float64 { return c.IncreasePerMonth }),
	costSortKey("netPerMonth", func(c *CostSavings) float64 { return c.NetPerMonth }),
	{name: "autoscalerConflicts", number: func(w *WorkloadSavings) *float64 {
		v := float64(w.AutoscalerConflicts)
		return &v
	}},
}

func lookupWorkloadSortKey(name string) (workloadSortKey, bool) {
	i := slices.IndexFunc(workloadSortKeyList, func(k workloadSortKey) bool { return strings.EqualFold(k.name, name) })
	if i < 0 {
		return workloadSortKey{}, false
	}
	return workloadSortKeyList[i], true
}

// compareWorkloads orders rows by key, nulls last in either order, then by
// cluster, workload namespace, Tailoring namespace and Tailoring name.
func compareWorkloads(a, b *WorkloadSavings, key workloadSortKey, desc bool) int {
	var c int
	if key.text != nil {
		c = strings.Compare(key.text(a), key.text(b))
	} else {
		va, vb := key.number(a), key.number(b)
		switch {
		case va == nil && vb != nil:
			return 1
		case va != nil && vb == nil:
			return -1
		case va != nil && vb != nil:
			c = cmp.Compare(*va, *vb)
		}
	}
	if desc {
		c = -c
	}
	if c != 0 {
		return c
	}
	return cmp.Or(
		strings.Compare(a.Cluster, b.Cluster),
		strings.Compare(a.WorkloadNamespace, b.WorkloadNamespace),
		strings.Compare(a.Namespace, b.Namespace),
		strings.Compare(a.Tailoring, b.Tailoring),
	)
}

// workloadQuery holds the parsed parameters of GetWorkloadSavings. A nil
// set or pointer does not filter.
type workloadQuery struct {
	clusters, namespaces, kinds, directions, autoscalers map[string]bool
	conflicts, included                                  *bool
	search                                               string
	sort                                                 workloadSortKey
	desc                                                 bool
	limit, offset                                        int
	pricing                                              SavingsPricing
}

// matches tells whether a row passes every filter of the query.
func (q *workloadQuery) matches(w *WorkloadSavings) bool {
	switch {
	case q.clusters != nil && !q.clusters[w.Cluster],
		q.namespaces != nil && !q.namespaces[w.WorkloadNamespace],
		q.kinds != nil && !q.kinds[strings.ToLower(w.WorkloadKind)],
		q.directions != nil && (w.Direction == nil || !q.directions[*w.Direction]),
		q.conflicts != nil && (w.AutoscalerConflicts > 0) != *q.conflicts,
		q.included != nil && w.Included != *q.included:
		return false
	}
	if q.autoscalers != nil {
		ok := len(w.AutoscalerKinds) == 0 && q.autoscalers[autoscalerNone]
		for _, k := range w.AutoscalerKinds {
			ok = ok || q.autoscalers[k]
		}
		if !ok {
			return false
		}
	}
	return q.search == "" ||
		strings.Contains(strings.ToLower(w.Tailoring), q.search) ||
		strings.Contains(strings.ToLower(w.WorkloadName), q.search)
}

// listParam returns the values of a filter parameter that may be repeated
// and may hold comma-separated values; empty values are dropped.
func listParam(query url.Values, name string) []string {
	var out []string
	for _, raw := range query[name] {
		for v := range strings.SplitSeq(raw, ",") {
			if v = strings.TrimSpace(v); v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

// setParam reads a list parameter whose values all pass check, keyed by
// the value check returns; nil when the parameter has no values.
func setParam(query url.Values, name string, check func(string) (string, bool), want string) (map[string]bool, error) {
	values := listParam(query, name)
	if len(values) == 0 {
		return nil, nil
	}
	set := make(map[string]bool, len(values))
	for _, v := range values {
		key, ok := check(v)
		if !ok {
			return nil, fmt.Errorf("invalid %s %q: must be %s", name, v, want)
		}
		set[key] = true
	}
	return set, nil
}

// enumParam reads a list parameter whose values are among allowed, ignoring
// case; the set holds the allowed spelling.
func enumParam(query url.Values, name string, allowed []string) (map[string]bool, error) {
	return setParam(query, name, func(v string) (string, bool) {
		i := slices.IndexFunc(allowed, func(a string) bool { return strings.EqualFold(a, v) })
		if i < 0 {
			return "", false
		}
		return allowed[i], true
	}, "one of "+strings.Join(allowed, ", "))
}

// singleParam reads a parameter that may be given at most once.
func singleParam(query url.Values, name string) (string, bool, error) {
	values, ok := query[name]
	if !ok {
		return "", false, nil
	}
	if len(values) > 1 {
		return "", false, fmt.Errorf("%s must be given at most once", name)
	}
	return values[0], true, nil
}

// boolParam reads an optional true or false parameter, ignoring case.
func boolParam(query url.Values, name string) (*bool, error) {
	raw, ok, err := singleParam(query, name)
	if err != nil || !ok {
		return nil, err
	}
	var v bool
	switch strings.ToLower(raw) {
	case "true":
		v = true
	case "false":
	default:
		return nil, fmt.Errorf("invalid %s %q: must be true or false", name, raw)
	}
	return &v, nil
}

// intParam reads an optional integer parameter from lo to hi.
func intParam(query url.Values, name string, lo, hi, def int) (int, error) {
	raw, ok, err := singleParam(query, name)
	if err != nil {
		return 0, err
	}
	if !ok {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("invalid %s %q: must be an integer from %d to %d", name, raw, lo, hi)
	}
	return n, nil
}

// parseWorkloadFilters reads the filter parameters into q.
func parseWorkloadFilters(query url.Values, q *workloadQuery) error {
	var err error
	q.clusters, _ = setParam(query, "cluster", func(v string) (string, bool) { return v, true }, "")
	if q.namespaces, err = setParam(query, "namespace", func(v string) (string, bool) {
		return v, len(validation.IsDNS1123Label(v)) == 0
	}, "a Kubernetes namespace name"); err != nil {
		return err
	}
	if q.kinds, err = setParam(query, "kind", func(v string) (string, bool) {
		return strings.ToLower(v), kindPattern.MatchString(v)
	}, "a Kubernetes kind such as Deployment, StatefulSet or DaemonSet"); err != nil {
		return err
	}
	if q.directions, err = enumParam(query, "direction", workloadDirections); err != nil {
		return err
	}
	if q.autoscalers, err = enumParam(query, "autoscalerKind", autoscalerFilters); err != nil {
		return err
	}
	if q.conflicts, err = boolParam(query, "conflicts"); err != nil {
		return err
	}
	if q.included, err = boolParam(query, "included"); err != nil {
		return err
	}
	search, _, err := singleParam(query, "search")
	if err != nil {
		return err
	}
	if len(search) > maxSearchLength {
		return fmt.Errorf("invalid search: must be at most %d characters", maxSearchLength)
	}
	q.search = strings.ToLower(strings.TrimSpace(search))
	return nil
}

// parseWorkloadPage reads the sort, order and pagination parameters into q.
func parseWorkloadPage(query url.Values, q *workloadQuery) error {
	sortName, ok, err := singleParam(query, "sort")
	if err != nil {
		return err
	}
	if !ok {
		sortName = defaultWorkloadsSort
	}
	if q.sort, ok = lookupWorkloadSortKey(sortName); !ok {
		names := make([]string, 0, len(workloadSortKeyList))
		for _, k := range workloadSortKeyList {
			names = append(names, k.name)
		}
		return fmt.Errorf("invalid sort %q: must be one of %s", sortName, strings.Join(names, ", "))
	}
	if q.sort.needsPrice && !q.pricing.Priced() {
		return fmt.Errorf("sort %s needs cpuPricePerCoreHour or memPricePerGiBHour, or pricingProvider, or spec.pricing in the Atelier", q.sort.name)
	}
	order, ok, err := singleParam(query, "order")
	if err != nil {
		return err
	}
	switch {
	case !ok, strings.EqualFold(order, "asc"):
	case strings.EqualFold(order, "desc"):
		q.desc = true
	default:
		return fmt.Errorf("invalid order %q: must be asc or desc", order)
	}
	if q.limit, err = intParam(query, "limit", 1, maxWorkloadsLimit, defaultWorkloadsLimit); err != nil {
		return err
	}
	q.offset, err = intParam(query, "offset", 0, math.MaxInt32, 0)
	return err
}

// parseWorkloadQuery reads the parameters of GetWorkloadSavings other than
// the prices, which decide the valid sort keys. Unknown parameters are ignored.
func parseWorkloadQuery(query url.Values, prices SavingsPricing) (workloadQuery, error) {
	q := workloadQuery{pricing: prices}
	if err := parseWorkloadFilters(query, &q); err != nil {
		return workloadQuery{}, err
	}
	if err := parseWorkloadPage(query, &q); err != nil {
		return workloadQuery{}, err
	}
	return q, nil
}

// buildWorkloadSavingsReport builds one row per Tailoring, keeps the rows
// that match the query, sorts them and returns the requested page with the
// totals of all matching rows.
func buildWorkloadSavingsReport(items []autoscalingv1alpha1.Tailoring, q workloadQuery) WorkloadSavingsReport {
	var acc savingsAccumulator
	var counts SavingsCounts
	rows := make([]WorkloadSavings, 0, len(items))
	for i := range items {
		t := &items[i]
		ts, reason := evaluateSavings(t)
		row := buildWorkloadRow(t, ts, reason, q.pricing)
		if !q.matches(&row) {
			continue
		}
		counts.add(reason)
		if reason == "" {
			acc.add(ts)
		}
		rows = append(rows, row)
	}
	slices.SortStableFunc(rows, func(a, b WorkloadSavings) int { return compareWorkloads(&a, &b, q.sort, q.desc) })

	total := len(rows)
	start := min(q.offset, total)
	end := start + min(q.limit, total-start)
	report := WorkloadSavingsReport{
		Workloads:  rows[start:end],
		Total:      total,
		Offset:     q.offset,
		Limit:      q.limit,
		Sort:       q.sort.name,
		Order:      "asc",
		Totals:     acc.amounts(q.pricing),
		Tailorings: counts,
	}
	if q.desc {
		report.Order = "desc"
	}
	if end < total {
		report.NextOffset = &end
	}
	if q.pricing.Priced() || q.pricing.Note != "" {
		report.Pricing = &q.pricing
	}
	return report
}

// GetWorkloadSavings returns one savings row per Tailoring, computed like
// GetSavings, with filters, sorting and pagination; see the API reference.
func (h *Handler) GetWorkloadSavings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "malformed query string: "+err.Error())
		return
	}
	prices, err := parsePricing(query)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.service.addDefaultPrices(r.Context(), &prices)
	q, err := parseWorkloadQuery(query, prices)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, ok := h.listTailoringsForAnalytics(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, Response{Success: true, Data: buildWorkloadSavingsReport(items, q)})
}
