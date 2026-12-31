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

package apiv2

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/scan"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

func (h *handler) GetDiscovery(ctx context.Context, r GetDiscoveryRequestObject) (GetDiscoveryResponseObject, error) {
	allowed, err := clustersOf(ctx, r.Params.Cluster)
	if err != nil {
		return nil, err
	}
	clusters, _, err := h.clusters(ctx)
	if err != nil {
		return nil, err
	}
	scans, off, err := h.discoveries(ctx)
	if err != nil {
		return nil, err
	}
	out := GetDiscovery200JSONResponse{Items: []ClusterDiscovery{}}
	for _, c := range clusters {
		if len(allowed) > 0 && !slices.Contains(allowed, c.Name) {
			continue
		}
		item := ClusterDiscovery{Cluster: c.Name}
		d, scanned := scans[c.Name]
		switch {
		case scanned:
			describe(&item, d)
		case off != "":
			item.State, item.Message = DiscoveryOff, &off
		case c.Agent == nil:
			item.State, item.Message = DiscoveryOff, optional("Only the cluster that Sartor runs in and clusters with an agent are scanned")
		case h.Fleet == nil:
			item.State, item.Message = DiscoveryOff, optional("Clusters with an agent are only scanned with --enable-analysis")
		default:
			item.State = DiscoveryPending
		}
		if auth.CallerOf(ctx).Clusters != nil {
			item.Gpu = nil
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// discoveries returns the scans of each cluster that has some, or why there are none.
func (h *handler) discoveries(ctx context.Context) (scans map[string]service.Discovery, off string, err error) {
	own, err := h.Service.Discovery()
	if err != nil {
		return nil, err.Error(), nil
	}
	if h.Fleet != nil {
		if scans, err = h.Fleet.Discoveries(ctx); err != nil {
			return nil, "", err
		}
	}
	if scans == nil {
		scans = map[string]service.Discovery{}
	}
	scans[h.Cluster] = own
	return scans, "", nil
}

func describe(out *ClusterDiscovery, d service.Discovery) {
	if d.Report == nil && d.FailedAt.IsZero() {
		out.State = DiscoveryPending
		return
	}
	if !d.FailedAt.IsZero() {
		out.Message, out.FailedAt = &d.Error, utc(d.FailedAt)
	}
	report := d.Report
	if report == nil {
		out.State = DiscoveryFailed
		return
	}
	out.State, out.GeneratedAt, out.Window = DiscoveryReady, utc(report.GeneratedAt), &report.Window
	out.ComparisonWindow, out.Partial = optional(report.ComparisonWindow), &report.Partial
	out.MetricsSource, out.Totals, out.Gpu = optional(report.MetricsSource), &report.Totals, report.GPU
	if report.Pricing.Priced() || report.Pricing.Note != "" {
		out.Pricing = &report.Pricing
	}
	if len(report.Warnings) > 0 {
		out.Warnings = &report.Warnings
	}
}

// lastScans returns the last report on each of the asked clusters that has one.
func (h *handler) lastScans(ctx context.Context, clusters *[]string) (map[string]*scan.Report, error) {
	allowed, err := clustersOf(ctx, clusters)
	if err != nil {
		return nil, err
	}
	scans, _, err := h.discoveries(ctx)
	if err != nil {
		return nil, err
	}
	reports := map[string]*scan.Report{}
	for name, d := range scans {
		if d.Report != nil && (len(allowed) == 0 || slices.Contains(allowed, name)) {
			reports[name] = d.Report
		}
	}
	return reports, nil
}

// workloadOfScan identifies a workload of a scan, which leaves out the group apps.
func workloadOfScan(cluster, namespace, group, kind, name, component string) history.Workload {
	return history.Workload{
		Cluster: cluster, Namespace: namespace, Group: cmp.Or(group, "apps"), Kind: kind, Name: name, Component: component,
	}
}

func matchesPlace(w history.Workload, namespaces, kinds *[]string) bool {
	if wanted := value(namespaces, nil); len(wanted) > 0 && !slices.Contains(wanted, w.Namespace) {
		return false
	}
	wanted := value(kinds, nil)
	return len(wanted) == 0 || slices.ContainsFunc(wanted, func(kind string) bool { return parseKind(kind).matches(w) })
}

type scannedRow struct {
	found     *scan.Workload
	tailoring *service.TailoringRef
	place     workloadPlace
}

func (h *handler) ListDiscoveredWorkloads(ctx context.Context, r ListDiscoveredWorkloadsRequestObject) (ListDiscoveredWorkloadsResponseObject, error) {
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("discovery/workloads", p)
	last, err := decodePageToken[workloadPlace](token, query)
	if err != nil {
		return nil, err
	}
	reports, err := h.lastScans(ctx, p.Cluster)
	if err != nil {
		return nil, err
	}
	items, err := h.tailorings(ctx)
	if err != nil {
		return nil, err
	}
	tailorings := map[history.Workload]service.TailoringRef{}
	for _, w := range h.workloadsOf(items) {
		if ref := refOf(w.tailoring); ref != nil {
			tailorings[w.Workload] = *ref
		}
	}

	search := strings.ToLower(strings.TrimSpace(value(p.Search, "")))
	var rows []scannedRow
	for cluster, report := range reports {
		for i := range report.Workloads {
			found := &report.Workloads[i]
			w := workloadOfScan(cluster, found.Namespace, found.Group, found.Kind, found.Name, found.Component)
			ref, managed := tailorings[w]
			if !matchesPlace(w, p.Namespace, p.Kind) || !strings.Contains(strings.ToLower(w.Name), search) ||
				(p.Managed != nil && *p.Managed != managed) {
				continue
			}
			row := scannedRow{found: found, place: workloadPlace{Workload: w, Value: sortedBy(found, value(p.Sort, WorkloadSortWorkload))}}
			if managed {
				row.tailoring = &ref
			}
			rows = append(rows, row)
		}
	}
	order := value(p.Order, Asc)
	page, next, err := pageOf(rows, size, query, last,
		func(r scannedRow) workloadPlace { return r.place }, func(a, b workloadPlace) int { return a.compare(b, order) })
	if err != nil {
		return nil, err
	}
	list := ListDiscoveredWorkloads200JSONResponse{Items: []DiscoveredWorkload{}, Total: len(rows), NextPageToken: next}
	for _, row := range page {
		list.Items = append(list.Items, discovered(row))
	}
	return list, nil
}

func sortedBy(found *scan.Workload, by WorkloadSort) *float64 {
	switch by {
	case WorkloadSortCPU:
		return &found.CPUCores
	case WorkloadSortMemory:
		return &found.MemoryGiB
	case WorkloadSortCost:
		if found.Cost != nil {
			return &found.Cost.NetPerMonth
		}
	}
	return nil
}

func discovered(row scannedRow) DiscoveredWorkload {
	w, f := row.place.Workload, row.found
	out := DiscoveredWorkload{
		Cluster: w.Cluster, Namespace: w.Namespace, Group: w.Group, Kind: w.Kind, Name: w.Name, Component: optional(w.Component),
		Tailoring: row.tailoring, Replicas: f.Replicas, PodSecondsPerDay: f.PodSecondsPerDay,
		Containers:   make([]ContainerRecommendation, 0, len(f.Containers)),
		Provisioning: string(f.Provisioning), Reason: optional(f.Reason), Message: optional(f.Message),
		Protected: f.Protected, Savings: f.Savings, Notes: f.Notes,
	}
	for _, c := range f.Containers {
		out.Containers = append(out.Containers, ContainerRecommendation{
			Name: c.Name, Role: c.Role, Current: c.Current, Recommended: c.Recommended,
		})
	}
	if len(f.Signals) > 0 {
		out.Signals = &f.Signals
	}
	if c := f.Confidence; c != nil {
		out.Confidence = &Confidence{Score: c.Score, Level: string(c.Level), Reasons: c.Reasons}
	}
	if out.Notes == nil {
		out.Notes = []string{}
	}
	return out
}

func (h *handler) ListSkippedWorkloads(ctx context.Context, r ListSkippedWorkloadsRequestObject) (ListSkippedWorkloadsResponseObject, error) {
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("discovery/skipped", p)
	last, err := decodePageToken[history.Workload](token, query)
	if err != nil {
		return nil, err
	}
	reports, err := h.lastScans(ctx, p.Cluster)
	if err != nil {
		return nil, err
	}
	type skipped struct {
		workload history.Workload
		why      scan.Skipped
	}
	identity := func(s skipped) history.Workload { return s.workload }
	var rows []skipped
	for cluster, report := range reports {
		for _, s := range report.Skipped {
			w := workloadOfScan(cluster, s.Namespace, s.Group, s.Kind, s.Name, s.Component)
			if matchesPlace(w, p.Namespace, p.Kind) {
				rows = append(rows, skipped{w, s})
			}
		}
	}
	page, next, err := pageOf(rows, size, query, last, identity, compareIdentities)
	if err != nil {
		return nil, err
	}
	list := ListSkippedWorkloads200JSONResponse{Items: []SkippedWorkload{}, Total: len(rows), NextPageToken: next}
	for _, s := range page {
		list.Items = append(list.Items, SkippedWorkload{
			Workload: identityOf(s.workload), Reason: s.why.Reason, Message: optional(s.why.Message),
		})
	}
	return list, nil
}
