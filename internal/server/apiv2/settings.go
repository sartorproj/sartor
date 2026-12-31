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
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

func (h *handler) ListFitProfiles(ctx context.Context, r ListFitProfilesRequestObject) (ListFitProfilesResponseObject, error) {
	allowed, err := clustersOf(ctx, r.Params.Cluster)
	if err != nil {
		return nil, err
	}
	profiles, err := h.fitProfiles(ctx, allowed)
	if err != nil {
		return nil, err
	}
	used, err := h.fitProfileUse(ctx)
	if err != nil {
		return nil, err
	}
	list := ListFitProfiles200JSONResponse{Items: []FitProfile{}}
	namespaces := value(r.Params.Namespace, nil)
	for i := range profiles {
		if len(namespaces) == 0 || slices.Contains(namespaces, profiles[i].Namespace) {
			list.Items = append(list.Items, h.fitProfile(&profiles[i], used))
		}
	}
	slices.SortFunc(list.Items, func(a, b FitProfile) int {
		return cmp.Or(strings.Compare(a.Cluster, b.Cluster), strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
	})
	return list, nil
}

// fitProfiles returns the Fit Profiles of the allowed clusters, or of all when
// allowed is empty.
func (h *handler) fitProfiles(ctx context.Context, allowed []string) (list []fleet.FitProfile, err error) {
	if h.Fleet != nil {
		if list, err = h.Fleet.FitProfiles(ctx); err != nil {
			return nil, fmt.Errorf("listing the Fit Profiles of the clusters: %w", err)
		}
	}
	list = slices.DeleteFunc(list, func(p fleet.FitProfile) bool { return len(allowed) > 0 && !slices.Contains(allowed, p.Cluster) })
	if len(allowed) > 0 && !slices.Contains(allowed, h.Cluster) {
		return list, nil
	}
	own, err := h.Service.Store.FitProfiles(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("listing Fit Profiles: %w", err)
	}
	for _, p := range own {
		list = append(list, fleet.FitProfile{Cluster: h.Cluster, FitProfile: p})
	}
	return list, nil
}

func (h *handler) GetFitProfile(ctx context.Context, r GetFitProfileRequestObject) (GetFitProfileResponseObject, error) {
	if err := (path{cluster: r.Cluster}).allowed(ctx); err != nil {
		return nil, err
	}
	profiles, err := h.fitProfiles(ctx, []string{r.Cluster})
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(profiles, func(p fleet.FitProfile) bool { return p.Namespace == r.Namespace && p.Name == r.Name })
	if i < 0 {
		return nil, notFound(fmt.Sprintf("There is no Fit Profile %s/%s in the cluster %q", r.Namespace, r.Name, r.Cluster))
	}
	used, err := h.fitProfileUse(ctx)
	if err != nil {
		return nil, err
	}
	return GetFitProfile200JSONResponse(h.fitProfile(&profiles[i], used)), nil
}

// profileKey names a Fit Profile.
type profileKey struct {
	cluster string
	types.NamespacedName
}

// fitProfileUse counts the workloads by the Fit Profile they use, without those
// that the caller can't see.
func (h *handler) fitProfileUse(ctx context.Context) (map[profileKey]int, error) {
	items, err := h.tailorings(ctx)
	if err != nil {
		return nil, err
	}
	caller := auth.CallerOf(ctx)
	used := map[profileKey]int{}
	for _, w := range h.workloadsOf(items) {
		if !store.WithoutTailoring(w.tailoring) && caller.May(auth.Read, auth.Object{Cluster: w.Cluster}) {
			used[profileKey{store.ClusterOf(w.tailoring), fitProfileOf(w.tailoring)}]++
		}
	}
	return used, nil
}

// fitProfileOf returns which Fit Profile a Tailoring uses.
func fitProfileOf(t *autoscalingv1alpha1.Tailoring) types.NamespacedName {
	ref := t.Spec.FitProfileRef
	return types.NamespacedName{Namespace: cmp.Or(ref.Namespace, t.Namespace), Name: ref.Name}
}

func (h *handler) fitProfile(p *fleet.FitProfile, used map[profileKey]int) FitProfile {
	out := FitProfile{
		Cluster: p.Cluster, Namespace: p.Namespace, Name: p.Name,
		Strategy: p.Spec.Strategy, DisplayName: optional(p.Spec.DisplayName), Description: optional(p.Spec.Description),
		Priority: p.Spec.Priority, SafetyRails: p.Spec.SafetyRailsOverride,
		Workloads: used[profileKey{p.Cluster, types.NamespacedName{Namespace: p.Namespace, Name: p.Name}}],
	}
	if !p.CreationTimestamp.IsZero() {
		out.CreatedAt = utc(p.CreationTimestamp.Time)
	}
	if len(p.Spec.Labels) > 0 {
		out.Labels = &p.Spec.Labels
	}
	if raw := p.Spec.Parameters; raw != nil {
		var parameters map[string]any
		// The validation says so when they can't be read.
		if json.Unmarshal(raw.Raw, &parameters) == nil && parameters != nil {
			out.Parameters = &parameters
		}
	}
	if at := p.Status.LastValidated; at != nil {
		out.Validation = &FitProfileValidation{
			StrategyValid: p.Status.StrategyValid, ParametersValid: p.Status.ParametersValid,
			Message: optional(p.Status.ValidationMessage), CheckedAt: at.UTC(),
		}
	}
	if p.Cluster != h.Cluster {
		// No controller checks it there.
		var parameters []byte
		if p.Spec.Parameters != nil {
			parameters = p.Spec.Parameters.Raw
		}
		v := FitProfileValidation{CheckedAt: time.Now().UTC()}
		var message string
		v.StrategyValid, v.ParametersValid, message = recommender.NewCalculator().GetRegistry().Check(p.Spec.Strategy, parameters)
		v.Message, out.Validation = optional(message), &v
	}
	return out
}

func (h *handler) ListStrategies(context.Context, ListStrategiesRequestObject) (ListStrategiesResponseObject, error) {
	registry := recommender.NewCalculator().GetRegistry()
	list := ListStrategies200JSONResponse{Items: []Strategy{}}
	for _, name := range slices.Sorted(slices.Values(registry.List())) {
		if s, ok := registry.Get(name); ok {
			list.Items = append(list.Items, strategyOf(s))
		}
	}
	return list, nil
}

func (h *handler) GetStrategy(_ context.Context, r GetStrategyRequestObject) (GetStrategyResponseObject, error) {
	s, ok := recommender.NewCalculator().GetRegistry().Get(r.Name)
	if !ok {
		return nil, notFound(fmt.Sprintf("There is no strategy %q", r.Name))
	}
	return GetStrategy200JSONResponse(strategyOf(s)), nil
}

func strategyOf(s strategy.Strategy) Strategy {
	spec := s.GetDefaultFitProfileSpec()
	return Strategy{
		Name: spec.Strategy, DisplayName: spec.DisplayName, Description: spec.Description,
		ParametersSchema: spec.ParametersSchema, ExampleParameters: spec.ExampleParameters,
	}
}

func (h *handler) GetSettings(ctx context.Context, _ GetSettingsRequestObject) (GetSettingsResponseObject, error) {
	atelier, err := h.Service.Atelier(ctx)
	if err != nil {
		return nil, err
	}
	spec, status := atelier.Spec, atelier.Status
	out := GetSettings200JSONResponse{
		Name:          atelier.Name,
		MetricsSource: service.MetricsSourceSummaryOf(atelier),
		GitProvider:   GitProviderSettings{Type: string(spec.GitProvider.Type), Connected: status.GitProviderConnected},
		Flux:          Integration{Enabled: spec.Flux != nil && spec.Flux.Enabled},
		SafetyRails:   spec.SafetyRails, RecommendationPolicy: spec.RecommendationPolicy, PullRequests: spec.PRSettings,
	}
	reason, message := service.GitProviderNotice(atelier)
	out.GitProvider.Reason, out.GitProvider.Message = optional(reason), optional(message)
	if c := spec.ArgoCD; c != nil {
		out.ArgoCD = Integration{Enabled: c.Enabled, URL: optional(redact.URL(c.ServerURL))}
		if c.Enabled && status.LastArgoCDCheck != nil {
			out.ArgoCD.Connected = &status.ArgoCDConnected
		}
	}
	if c := spec.OpenCost; c != nil {
		out.OpenCost = Integration{Enabled: c.Enabled, URL: optional(redact.URL(c.URL))}
		if c.Enabled && status.LastOpenCostCheck != nil {
			out.OpenCost.Connected = &status.OpenCostConnected
		}
	}
	if w := spec.DefaultAnalysisWindow; w != nil {
		out.AnalysisWindow = optional(string(*w))
	}
	if len(status.TargetKinds) > 0 && auth.CallerOf(ctx).May(auth.Read, auth.Object{Cluster: h.Cluster}) {
		out.TargetKinds = &status.TargetKinds
	}
	return out, nil
}
