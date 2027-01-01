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
	"errors"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/incluster"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// clusters returns the clusters without their agents while the database is away.
func (h *handler) clusters(ctx context.Context) (clusters []Cluster, agentsAway bool, err error) {
	scope := readable(ctx)
	items, err := h.tailorings(ctx, scope)
	if err != nil {
		return nil, false, err
	}
	byName := map[string]*Cluster{h.Cluster: {Name: h.Cluster, Own: true}}
	for _, w := range h.workloadsOf(items) {
		c := byName[w.Cluster]
		if c == nil {
			c = &Cluster{Name: w.Cluster}
			byName[w.Cluster] = c
		}
		c.Workloads++
		if w.tailoring.Status.PRState == autoscalingv1alpha1.PRStateOpen {
			c.OpenPullRequests++
		}
		if a := w.tailoring.Status.LastAnalysis; a != nil && (c.LastAnalysis == nil || a.Timestamp.After(*c.LastAnalysis)) {
			c.LastAnalysis = utc(a.Timestamp.Time)
		}
	}
	if h.Agents != nil {
		withAgent, err := h.Agents.List(ctx, scope)
		agentsAway = errors.Is(err, database.ErrUnavailable)
		if err != nil && !agentsAway {
			return nil, false, err
		}
		if agentsAway {
			withAgent = nil // It can have some of them.
		}
		for _, a := range withAgent {
			if byName[a.Name] == nil {
				byName[a.Name] = &Cluster{Name: a.Name}
			}
			agent := agentOf(a, h.Version)
			if !scope.Includes(a.Name, "") {
				agent.ofNamespaces()
			}
			byName[a.Name].Agent = agent
			byName[a.Name].ChangesWithoutGit = slices.Contains(a.Capabilities, agentlink.CapabilityApply)
		}
		used, err := h.withoutGit(ctx, scope, agentsAway)
		if err != nil {
			return nil, false, err
		}
		for _, name := range used {
			if c := byName[name]; c != nil {
				c.ChangesWithoutGit = true
			}
		}
	}
	clusters = make([]Cluster, 0, len(byName))
	for name, c := range byName {
		if scope.Some(name) {
			clusters = append(clusters, *c)
		}
	}
	slices.SortFunc(clusters, func(a, b Cluster) int { return strings.Compare(a.Name, b.Name) })
	return clusters, agentsAway, nil
}

// withoutGit returns the clusters in which something was applied without Git, or paused or stopped.
func (h *handler) withoutGit(ctx context.Context, scope access.Scope, away bool) (clusters []string, err error) {
	if h.Database == nil || away {
		return nil, nil
	}
	places, err := incluster.Places(ctx, h.Database)
	for _, p := range places {
		if p.Namespace == "" && scope.Some(p.Cluster) || scope.Includes(p.Cluster, p.Namespace) {
			clusters = append(clusters, p.Cluster)
		}
	}
	return clusters, err
}

func (h *handler) ListClusters(ctx context.Context, _ ListClustersRequestObject) (ListClustersResponseObject, error) {
	clusters, agentsAway, err := h.clusters(ctx)
	if err != nil {
		return nil, err
	}
	list := ListClusters200JSONResponse{Items: clusters}
	if agentsAway {
		list.AgentsUnavailable = &agentsAway
	}
	return list, nil
}

func (h *handler) GetCluster(ctx context.Context, r GetClusterRequestObject) (GetClusterResponseObject, error) {
	if _, err := scopeOf(ctx, &[]string{r.Cluster}, nil); err != nil {
		return nil, err
	}
	clusters, agentsAway, err := h.clusters(ctx)
	if err != nil {
		return nil, err
	}
	if agentsAway {
		return nil, database.ErrUnavailable
	}
	i := slices.IndexFunc(clusters, func(c Cluster) bool { return c.Name == r.Cluster })
	if i < 0 {
		return nil, notFound("There is no cluster with this name that has an agent or a workload with a Tailoring")
	}
	return GetCluster200JSONResponse(clusters[i]), nil
}

// workloadPlace is the place of a workload in a list.
type workloadPlace struct {
	// Value is what the list is sorted by before the identity. Without one the
	// workload comes last, in either order.
	Value    *float64         `json:"v,omitempty"`
	Workload history.Workload `json:"w"`
}

func (a workloadPlace) compare(b workloadPlace, order SortOrder) int {
	switch {
	case a.Value == nil && b.Value != nil:
		return 1
	case a.Value != nil && b.Value == nil:
		return -1
	}
	c := compareIdentities(a.Workload, b.Workload)
	if a.Value != nil {
		c = cmp.Or(cmp.Compare(*a.Value, *b.Value), c)
	}
	if order == Desc {
		return -c
	}
	return c
}

func placeOf(w history.Workload, s service.WorkloadSavings, by WorkloadSort) workloadPlace {
	place := workloadPlace{Workload: w}
	switch {
	case by == WorkloadSortCPU && s.CPU != nil:
		place.Value = &s.CPU.NetCores
	case by == WorkloadSortMemory && s.Memory != nil:
		place.Value = &s.Memory.NetGiB
	case by == WorkloadSortCost && s.Cost != nil:
		place.Value = &s.Cost.NetPerMonth
	}
	return place
}

type workloadRow struct {
	managed
	savings service.WorkloadSavings
	place   workloadPlace
}

func (h *handler) ListWorkloads(ctx context.Context, r ListWorkloadsRequestObject) (ListWorkloadsResponseObject, error) {
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("workloads", p)
	last, err := decodePageToken[workloadPlace](token, query)
	if err != nil {
		return nil, err
	}
	items, err := h.selected(ctx, p.Cluster, p.Namespace)
	if err != nil {
		return nil, err
	}
	var prices service.SavingsPricing
	h.Service.AddDefaultPrices(ctx, &prices)

	var rows []workloadRow
	var matching []autoscalingv1alpha1.Tailoring
	for _, w := range h.workloadsOf(items) {
		savings := service.SavingsOf(w.tailoring, prices)
		if !matchesWorkload(p, w, savings) {
			continue
		}
		rows = append(rows, workloadRow{w, savings, placeOf(w.Workload, savings, value(p.Sort, WorkloadSortWorkload))})
		matching = append(matching, *w.tailoring)
	}
	order := value(p.Order, Asc)
	page, next, err := pageOf(rows, size, query, last,
		func(r workloadRow) workloadPlace { return r.place }, func(a, b workloadPlace) int { return a.compare(b, order) })
	if err != nil {
		return nil, err
	}
	report := service.BuildSavings(matching, prices)
	list := ListWorkloads200JSONResponse{Items: []Workload{}, Total: len(rows), Totals: report.Totals, Pricing: report.Pricing, NextPageToken: next}
	if value(p.Convertible, false) {
		for i := range matching {
			matching[i] = *service.Converted(&matching[i])
		}
		converted := service.BuildSavings(matching, prices)
		list.ConvertedTotals = &converted.Totals
	}
	found := make([]managed, 0, len(page))
	for _, row := range page {
		list.Items, found = append(list.Items, workloadOf(row.managed, row.savings, prices)), append(found, row.managed)
	}
	if err := h.addForecasts(ctx, list.Items, found, prices); err != nil {
		return nil, err
	}
	h.addFitProfiles(ctx, list.Items, found)
	return list, nil
}

// matchesWorkload tells whether the filters select w, besides cluster and
// namespace.
func matchesWorkload(p ListWorkloadsParams, w managed, s service.WorkloadSavings) bool {
	if kinds := value(p.Kind, nil); len(kinds) > 0 &&
		!slices.ContainsFunc(kinds, func(kind string) bool { return parseKind(kind).matches(w.Workload) }) {
		return false
	}
	if directions := value(p.Direction, nil); len(directions) > 0 &&
		(s.Direction == nil || !slices.Contains(directions, Direction(*s.Direction))) {
		return false
	}
	if wanted := value(p.Autoscaler, nil); len(wanted) > 0 &&
		(len(s.AutoscalerKinds) != 0 || !slices.Contains(wanted, None)) &&
		!slices.ContainsFunc(s.AutoscalerKinds, func(kind string) bool { return slices.Contains(wanted, AutoscalerFilter(kind)) }) {
		return false
	}
	if p.Managed != nil && *p.Managed == store.WithoutTailoring(w.tailoring) {
		return false
	}
	if p.Conflicts != nil && *p.Conflicts != (s.AutoscalerConflicts > 0) || p.Included != nil && *p.Included != s.Included {
		return false
	}
	if p.Convertible != nil && *p.Convertible != service.Convertible(w.tailoring, "") {
		return false
	}
	search := strings.ToLower(strings.TrimSpace(value(p.Search, "")))
	return strings.Contains(strings.ToLower(w.Name), search) ||
		!store.WithoutTailoring(w.tailoring) && strings.Contains(strings.ToLower(w.tailoring.Name), search)
}

func workloadOf(w managed, s service.WorkloadSavings, prices service.SavingsPricing) Workload {
	t := w.tailoring
	summary := service.SummaryOf(t)
	out := Workload{
		Cluster: w.Cluster, Namespace: w.Namespace, Group: w.Group, Kind: w.Kind, Name: w.Name, Component: optional(w.Component),
		Tailoring:           refOf(t),
		Paused:              summary.Paused,
		Ready:               stateOf(summary.ReadyCondition, summary.NotReadyReason, summary.NotReadyMessage),
		Analyzed:            stateOf(summary.AnalyzedCondition, summary.AnalyzedReason, summary.AnalyzedMessage),
		LastAnalysis:        lastAnalysis(t),
		NextAnalysis:        timeOf(t.Status.NextAnalysisTime),
		ConsecutiveFailures: int(summary.ConsecutiveFailures),
		Provisioning:        optional(summary.Provisioning),
		Containers:          summary.ContainerCount,
		Replicas:            s.Replicas,
		PodSecondsPerDay:    s.PodSecondsPerDay,
		Savings: WorkloadSavings{
			Included: s.Included, ExcludedReason: s.ExcludedReason, Direction: (*Direction)(s.Direction),
			CPU: s.CPU, Memory: s.Memory, Cost: s.Cost,
		},
		Autoscalers:         s.AutoscalerKinds,
		AutoscalerConflicts: s.AutoscalerConflicts,
		Autoscaling:         autoscalingOf(t, prices),
		PullRequest:         service.PullRequestOf(t),
		KeptInGit:           optional(engine.KeptInGit(t)),
		GitOps:              summary.GitOps,
	}
	if store.WithoutTailoring(t) {
		if a := t.Status.LastAnalysis; a != nil && a.Explanation != nil {
			out.Strategy = optional(a.Explanation.Strategy)
		}
	} else {
		out.FitProfile, out.FitProfileNamespace = &summary.FitProfile, new(fitProfileOf(t).Namespace)
	}
	if len(w.others) > 0 {
		out.OtherTailorings = &w.others
	}
	if c := meta.FindStatusCondition(t.Status.Conditions, engine.ConditionTypeTargetFound); c != nil {
		found := c.Status == metav1.ConditionTrue
		out.TargetFound = &found
	}
	if summary.ConfidenceScore != nil {
		out.Confidence = &ConfidenceSummary{Score: *summary.ConfidenceScore, Level: summary.ConfidenceLevel}
	}
	if t.Status.LastAnalysis != nil {
		out.Signals = &Signals{
			OomKills: summary.OOMKills, OomKillsAtLeast: optional(summary.OOMKillsAtLeast), MaxCPUThrottledPercent: summary.MaxCPUThrottledPercent,
			NoCPULimit: optional(summary.NoCPULimit), Incomplete: optional(summary.SignalsUnknown),
		}
	}
	if r := t.Status.ProfileRecommendation; r != nil {
		out.ProfileFit = &ProfileFit{Pattern: r.Pattern, Strategy: r.Strategy, Confidence: r.Confidence, MatchesActive: r.MatchesActive}
	}
	return out
}

func autoscalingOf(t *autoscalingv1alpha1.Tailoring, prices service.SavingsPricing) *Autoscaling {
	if t.Status.Scaling == nil || t.Status.Scaling.Conversion == nil {
		return nil
	}
	c := t.Status.Scaling.Conversion
	out := &Autoscaling{
		UtilizationTargets: c.UtilizationTargets, CPURequestFloor: c.CPURequestFloor, Message: optional(c.Message),
		Targets: make([]AutoscalingTarget, 0, len(c.Targets)), Containers: filled(c.Containers),
	}
	for i := range c.Targets {
		out.Targets = append(out.Targets, targetOf(&c.Targets[i]))
	}
	if s := service.ConversionSavingsOf(t, prices); s != nil {
		out.Savings = &AutoscalingSavings{Replicas: s.Replicas, CPUCores: s.CPUCores, MemoryGiB: s.MemoryGiB, Cost: s.Cost}
	}
	return out
}

func targetOf(t *autoscalingv1alpha1.ConversionTarget) AutoscalingTarget {
	target := AutoscalingTarget{
		Autoscaler: AutoscalerRef{Kind: string(t.Kind), Name: t.Name},
		Resource:   AutoscalingTargetResource(t.Resource), Container: optional(t.Container),
		Before: t.Before, After: t.After, State: AutoscalingTargetState(t.State), Reason: optional(t.Reason), Message: optional(t.Message),
	}
	if t.RequestBase != nil {
		target.RequestBase = new(t.RequestBase.String())
	}
	return target
}

func stateOf(status, reason, message string) *State {
	if status == "" {
		return nil
	}
	return &State{Status: status, Reason: optional(reason), Message: optional(message)}
}

func timeOf(t *metav1.Time) *time.Time {
	if t == nil {
		return nil
	}
	return utc(t.Time)
}

func lastAnalysis(t *autoscalingv1alpha1.Tailoring) *time.Time {
	if t.Status.LastAnalysis == nil {
		return nil
	}
	return timeOf(&t.Status.LastAnalysis.Timestamp)
}

func (h *handler) GetWorkload(ctx context.Context, r GetWorkloadRequestObject) (GetWorkloadResponseObject, error) {
	found, err := h.workloadAt(ctx, path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component})
	if err != nil {
		return nil, err
	}
	var prices service.SavingsPricing
	h.Service.AddDefaultPrices(ctx, &prices)
	one := []Workload{workloadOf(found, service.SavingsOf(found.tailoring, prices), prices)}
	if err := h.addForecasts(ctx, one, []managed{found}, prices); err != nil {
		return nil, err
	}
	h.addFitProfiles(ctx, one, []managed{found})
	w := one[0]
	status := found.tailoring.Status
	out := GetWorkload200JSONResponse{
		Cluster: w.Cluster, Namespace: w.Namespace, Group: w.Group, Kind: w.Kind, Name: w.Name, Component: w.Component,
		Tailoring: w.Tailoring, OtherTailorings: w.OtherTailorings, FitProfile: w.FitProfile, FitProfileNamespace: w.FitProfileNamespace, FitProfileFound: w.FitProfileFound, Strategy: w.Strategy, Paused: w.Paused,
		TargetFound: w.TargetFound, Ready: w.Ready, Analyzed: w.Analyzed, LastAnalysis: w.LastAnalysis, NextAnalysis: w.NextAnalysis,
		ConsecutiveFailures: w.ConsecutiveFailures, Provisioning: w.Provisioning, Containers: w.Containers,
		Replicas: w.Replicas, PodSecondsPerDay: w.PodSecondsPerDay, Savings: w.Savings, Confidence: w.Confidence,
		Autoscalers: w.Autoscalers, AutoscalerConflicts: w.AutoscalerConflicts, Autoscaling: w.Autoscaling, PullRequest: w.PullRequest, KeptInGit: w.KeptInGit, GitOps: w.GitOps,
		Signals: w.Signals, ProfileFit: w.ProfileFit,

		Conditions: status.Conditions, Scaling: status.Scaling, ProfileRecommendation: status.ProfileRecommendation,
	}
	spec := found.tailoring.Spec
	if spec.WriteBack.Repository != "" {
		spec.WriteBack.Repository = service.WithoutCredentials(spec.WriteBack.Repository)
		out.WriteBack = &spec.WriteBack
	}
	out.FitProfileMode = optional(string(cmp.Or(spec.FitProfileMode, autoscalingv1alpha1.FitProfileModeRecommend)))
	out.FitProfileMinConfidence = ptr.To(ptr.Deref(spec.FitProfileMinConfidence, autoscalingv1alpha1.DefaultFitProfileMinConfidence))
	if out.Conditions == nil {
		out.Conditions = []Condition{}
	}
	if len(status.Autoscalers) > 0 {
		out.AutoscalerDetails = &status.Autoscalers
	}
	if a := status.LastAnalysis; a != nil && len(a.Signals) > 0 {
		out.ContainerSignals = &a.Signals
	}
	if prices.Priced() || prices.Note != "" {
		out.Pricing = &prices
	}
	return out, nil
}

func (h *handler) GetRecommendation(ctx context.Context, r GetRecommendationRequestObject) (GetRecommendationResponseObject, error) {
	found, err := h.workloadAt(ctx, path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component})
	if err != nil {
		return nil, err
	}
	var recommendOnly *service.RecommendOnlyError
	if h.Fleet != nil {
		if err := h.Fleet.CheckWrites(ctx, store.ClusterOf(found.tailoring)); err != nil && !errors.As(err, &recommendOnly) {
			return nil, err
		}
	}
	rec := service.RecommendationOf(found.tailoring, recommendOnly)
	out := GetRecommendation200JSONResponse{
		Workload: identityOf(found.Workload), Tailoring: refOf(found.tailoring), AnalyzedAt: timeOf(rec.AnalyzedAt),
		Containers: rec.Containers, EstimatedSaving: rec.EstimatedSaving, Reason: rec.Reason, Confidence: rec.Confidence,
		Applicable: rec.Applicable, NotApplicableReason: optional(rec.NotApplicableReason),
		NotApplicableMessage: optional(rec.NotApplicableMessage), PullRequest: rec.PullRequest, KeptInGit: optional(engine.KeptInGit(found.tailoring)),
	}
	if a := found.tailoring.Status.LastAnalysis; a != nil {
		out.AnalysisWindow, out.Runs = optional(a.AnalysisWindow.Duration.String()), a.Runs
		var usage []ContainerUsage
		for _, c := range a.Containers {
			usage = append(usage, ContainerUsage{
				Name: c.Name, P95CPU: c.P95CPU, P99CPU: c.P99CPU, P95Memory: c.P95Memory, P99Memory: c.P99Memory,
			})
		}
		out.Usage = filled(usage)
		if a.Confidence != nil {
			out.ConfidenceWindows = filled(a.Confidence.Windows)
		}
		if a.Explanation != nil {
			out.Strategy, out.Explanation = optional(a.Explanation.Strategy), a.Explanation
		}
	}
	return out, nil
}
