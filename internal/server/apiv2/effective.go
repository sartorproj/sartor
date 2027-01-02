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
	"context"
	"errors"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// foundWorkload is a workload with what decides about it.
type foundWorkload struct {
	history.Workload
	annotations, ofNamespace map[string]string
	// tailoring and fitProfile are nil without one.
	tailoring  *autoscalingv1alpha1.Tailoring
	fitProfile *autoscalingv1alpha1.FitProfile
	// ignored is true after a pull request with the label sartor-ignore for a workload
	// without a Tailoring. The status of a Tailoring says so itself.
	ignored bool
	// open is true while there is a pull request.
	open bool
	// failed is that of engine.AutomaticFailed.
	failed bool
}

// gather returns the workloads in scope with a Tailoring, and those that the agents sent.
// name is empty for all.
func (h *handler) gather(ctx context.Context, scope access.Scope, name string) ([]foundWorkload, error) {
	items, err := h.tailorings(ctx, scope)
	if err != nil {
		return nil, err
	}
	// A workload can use one of any namespace.
	profiles, err := h.fitProfiles(ctx, access.Everything())
	if err != nil {
		return nil, err
	}
	profileOf := make(map[profileKey]*autoscalingv1alpha1.FitProfile, len(profiles))
	for i := range profiles {
		p := &profiles[i]
		profileOf[profileKey{p.Cluster, types.NamespacedName{Namespace: p.Namespace, Name: p.Name}}] = &p.FitProfile
	}
	var out []foundWorkload
	index := map[history.Workload]int{}
	for _, m := range h.workloadsOf(items) {
		w := m.Workload
		if name != "" && name != w.Name {
			continue
		}
		index[w] = len(out)
		if store.WithoutTailoring(m.tailoring) {
			out = append(out, foundWorkload{Workload: w, ignored: m.tailoring.Status.Ignored, open: fleet.PullRequestOpen(m.tailoring), failed: engine.AutomaticFailed(&m.tailoring.Status)})
			continue
		}
		out = append(out, foundWorkload{
			Workload: w, tailoring: m.tailoring, fitProfile: profileOf[profileKey{store.ClusterOf(m.tailoring), fitProfileOf(m.tailoring)}],
			open: fleet.PullRequestOpen(m.tailoring), failed: engine.AutomaticFailed(&m.tailoring.Status),
		})
	}
	if h.Agents != nil && h.Database != nil {
		sent, err := fleet.Workloads(ctx, h.Database, h.Service.TargetKinds, fleet.WorkloadFilter{Scope: scope, Name: name})
		if err != nil {
			return nil, err
		}
		for _, s := range sent {
			w := history.Workload(s.ID)
			if i, ok := index[w]; ok {
				out[i].annotations, out[i].ofNamespace = s.Annotations, s.NamespaceAnnotations
				continue
			}
			out = append(out, foundWorkload{Workload: w, annotations: s.Annotations, ofNamespace: s.NamespaceAnnotations})
		}
	}
	slices.SortFunc(out, func(a, b foundWorkload) int { return compareIdentities(a.Workload, b.Workload) })
	return out, nil
}

// find returns the workload at p, with a Tailoring or without.
func (h *handler) find(ctx context.Context, p path) (*foundWorkload, error) {
	scope, err := p.scope(ctx)
	if err != nil {
		return nil, err
	}
	all, err := h.gather(ctx, scope, p.name)
	if err != nil {
		return nil, err
	}
	workloads := make([]history.Workload, 0, len(all))
	for i := range all {
		workloads = append(workloads, all[i].Workload)
	}
	w, ok, err := p.one(workloads)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, p.unknown()
	}
	return &all[slices.Index(workloads, w)], nil
}

// unknown is the answer for a workload that nobody knows, or that the caller can't see.
func (p path) unknown() error {
	return notFound("There is no Tailoring for " + p.String() + ", and no agent has sent such a workload")
}

// count returns how many of the workloads a policy selects.
func count(workloads []foundWorkload, scope policies.Scope) (n int) {
	for i := range workloads {
		if scope.Matches(policies.Workload(workloads[i].Workload)) {
			n++
		}
	}
	return n
}

// atelier returns nil if there is none.
func (h *handler) atelier(ctx context.Context) (*autoscalingv1alpha1.Atelier, error) {
	atelier, err := h.Service.Atelier(ctx)
	var none *service.NotFoundError
	if errors.As(err, &none) {
		return nil, nil
	}
	return atelier, err
}

// input returns what decides about w, without policies and overrides.
func (w *foundWorkload) input(atelier *autoscalingv1alpha1.Atelier) policies.Input {
	in := policies.Input{
		Workload: policies.Workload(w.Workload), Annotations: w.annotations, NamespaceAnnotations: w.ofNamespace,
		Tailoring: w.tailoring, FitProfile: w.fitProfile, Atelier: atelier, PullRequestOpen: w.open,
	}
	if w.tailoring != nil {
		in.TailoringCluster = store.ClusterOf(w.tailoring)
	}
	return in
}

// inputOf returns everything that decides about w.
func (h *handler) inputOf(ctx context.Context, w *foundWorkload) (policies.Input, error) {
	atelier, err := h.atelier(ctx)
	in := w.input(atelier)
	if err != nil || h.policies == nil {
		return in, err
	}
	if in.Policies, err = h.policies.All(ctx); err != nil {
		return in, err
	}
	o, err := h.policies.Override(ctx, in.Workload)
	if errors.Is(err, policies.ErrOverrideNotFound) {
		return in, nil
	}
	in.Override = &o
	return in, err
}

// blocks returns what stops pull requests for a workload in this cluster, whatever
// its settings are.
func (h *handler) blocks(ctx context.Context, cluster string) (out []policies.Block, place *clusters.Place, err error) {
	if h.Agents != nil {
		places, err := h.Agents.Places(ctx)
		if err != nil {
			return nil, nil, err
		}
		place = fleet.PlaceNamed(places, cluster)
	}
	if place == nil || place.Controller {
		return []policies.Block{{Code: policies.BlockControllerRunning,
			Message: "A controller analyzes this workload. Policies and overrides only count once the agent of the cluster has replaced it"}}, place, nil
	}
	if h.Fleet == nil || !h.Fleet.WriteToGit {
		out = append(out, policies.Block{Code: policies.BlockWritesDisabled, Message: "This server changes nothing, because " + service.WritesOff})
	}
	if !place.Complete || !place.Connected {
		out = append(out, policies.Block{Code: policies.BlockClusterUnavailable,
			Message: "The agent of the cluster isn't connected, or hasn't sent everything yet"})
	}
	return out, place, nil
}

func (h *handler) GetEffectiveSettings(ctx context.Context, r GetEffectiveSettingsRequestObject) (GetEffectiveSettingsResponseObject, error) {
	w, err := h.find(ctx, path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component})
	if err != nil {
		return nil, err
	}
	in, err := h.inputOf(ctx, w)
	if err != nil {
		return nil, err
	}
	others, place, err := h.blocks(ctx, w.Cluster)
	if err != nil {
		return nil, err
	}
	resolved := policies.Resolve(in)
	if fleet.InGitInstead(&resolved, place, in.Workload, w.failed) {
		in.PullRequestOpen = true
		resolved = policies.Resolve(in)
	}
	if w.tailoring == nil && len(resolved.Policies) == 0 {
		others = append(others, policies.Block{Code: policies.BlockNoTailoring,
			Message: "The workload has no Tailoring and no policy applies to it, so it isn't analyzed"})
	}
	matching := policies.Matching(in.Policies, in.Workload)
	terms := policies.ApprovalFor(matching, in.Override, resolved.Agent)
	if terms != nil && !terms.Automatic && !h.canApprove() {
		others = append(others, policies.Block{Code: policies.BlockSignInRequired,
			Message: "A policy requires an approval, and nobody can approve anything, because people can't sign in to this server"})
	}
	if resolved.Agent && h.Database != nil && (place == nil || !place.Controller) {
		more, err := h.agentBlocks(ctx, place, in.Workload, matching, in.Override, terms)
		if err != nil {
			return nil, err
		}
		others = append(others, more...)
	}
	if w.ignored {
		others = append(others, policies.Block{Code: policies.BlockIgnored, Message: policies.IgnoredMessage})
	}
	out := GetEffectiveSettings200JSONResponse{
		Workload: identityOf(w.Workload), Policies: []AppliedPolicy{},
		Settings: append([]EffectiveSetting{}, resolved.Settings...), Guardrails: append([]EffectiveSetting{}, resolved.Guardrails...),
	}
	if w.tailoring != nil {
		out.Tailoring = refOf(w.tailoring)
	}
	for _, p := range resolved.Policies {
		out.Policies = append(out.Policies, AppliedPolicy{Name: p.Name, Priority: p.Priority, Mode: optional(p.Mode)})
	}
	blocks := append(append([]policies.Block{}, resolved.Blocks...), others...)
	out.Writes = EffectiveWrites{
		Enabled: len(blocks) == 0, ApplyWith: ApplyWith(resolved.ApplyWith()), BlockedBy: blocks, Automatic: optional(resolved.Agent && resolved.Automatic && terms != nil && terms.Automatic), WriteBack: resolved.WriteBack, WriteBackSource: resolved.WriteBackSource,
	}
	return out, nil
}
