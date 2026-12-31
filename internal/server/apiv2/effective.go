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
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/snapshot"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// foundWorkload is a workload with what is known about it.
type foundWorkload struct {
	history.Workload
	// place is nil when its cluster has no agent.
	place       *clusters.Place
	annotations map[string]string
	// tailoring is nil without one. tailoringCluster is where it is.
	tailoring        *autoscalingv1alpha1.Tailoring
	tailoringCluster string
	fitProfile       *autoscalingv1alpha1.FitProfile
}

// find returns the workload at p, with a Tailoring or without. Of two Tailorings,
// that in the cluster of the workload wins, and then the older one.
func (h *handler) find(ctx context.Context, p path) (*foundWorkload, error) {
	if err := p.allowed(ctx); err != nil {
		return nil, err
	}
	place, err := h.placeOf(ctx, p.cluster)
	if err != nil {
		return nil, err
	}
	var candidates []history.Workload
	if place != nil && place.Complete {
		found, others, err := h.findInSnapshot(ctx, p, place)
		if err != nil || found != nil {
			return found, err
		}
		candidates = others
	}
	items, err := h.tailorings(ctx)
	if err != nil {
		return nil, err
	}
	workloads := h.workloadsOf(items)
	w, ok, err := p.one(slices.Concat(candidates, identities(workloads)))
	switch {
	case err != nil:
		return nil, err
	case !ok:
		return nil, notFound("There is no Tailoring for " + p.String() + ", and no such workload in what an agent sent")
	}
	out := &foundWorkload{Workload: w, place: place}
	if i := slices.IndexFunc(workloads, func(m managed) bool { return m.Workload == w }); i >= 0 {
		out.tailoring, out.tailoringCluster = workloads[i].tailoring, h.Cluster
		if out.fitProfile, err = fitProfileFrom(ctx, h.Service.Store.FitProfile, out.tailoring); err != nil {
			return nil, err
		}
	}
	if place != nil && place.Complete {
		reader, err := snapshot.Open(ctx, h.Database, place.ID)
		if err != nil {
			return nil, err
		}
		if out.annotations, err = annotationsOf(ctx, reader, w); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// placeOf returns the cluster if it has an agent.
func (h *handler) placeOf(ctx context.Context, cluster string) (*clusters.Place, error) {
	if h.Agents == nil {
		return nil, nil
	}
	places, err := h.Agents.Places(ctx)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(places, func(p clusters.Place) bool { return p.Name == cluster }); i >= 0 {
		return &places[i], nil
	}
	return nil, nil
}

// findInSnapshot returns the workload at p if a Tailoring in its own cluster is
// about it. Otherwise it returns the workloads there that p could mean.
func (h *handler) findInSnapshot(ctx context.Context, p path, place *clusters.Place) (*foundWorkload, []history.Workload, error) {
	reader, err := snapshot.Open(ctx, h.Database, place.ID)
	if err != nil {
		return nil, nil, err
	}
	var list autoscalingv1alpha1.TailoringList
	if err := reader.List(ctx, &list); err != nil && !meta.IsNoMatchError(err) {
		return nil, nil, fmt.Errorf("reading the Tailorings of the cluster %q: %w", p.cluster, err)
	}
	own := slices.DeleteFunc(list.Items, func(t autoscalingv1alpha1.Tailoring) bool {
		return t.Spec.Target.Cluster != "" && t.Spec.Target.Cluster != p.cluster
	})
	for i := range own {
		own[i].Spec.Target.Cluster = p.cluster
	}
	tailored := h.workloadsOf(own)
	candidates, err := h.sizable(ctx, reader, p)
	if err != nil {
		return nil, nil, err
	}
	w, ok, err := p.one(slices.Concat(candidates, identities(tailored)))
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(tailored, func(m managed) bool { return ok && m.Workload == w })
	if i < 0 {
		return nil, candidates, nil
	}
	store := fleet.NewStore(h.Database, place.ID, reader, h.Service.Store)
	out := &foundWorkload{Workload: w, place: place, tailoringCluster: p.cluster}
	// The list has no results.
	if out.tailoring, err = store.Tailoring(ctx, client.ObjectKeyFromObject(tailored[i].tailoring)); err != nil {
		return nil, nil, err
	}
	if out.fitProfile, err = fitProfileFrom(ctx, store.FitProfile, out.tailoring); err != nil {
		return nil, nil, err
	}
	out.annotations, err = annotationsOf(ctx, reader, w)
	return out, nil, err
}

// sizable returns the workloads at p that Sartor can size, one for each component.
func (h *handler) sizable(ctx context.Context, reader *snapshot.Reader, p path) ([]history.Workload, error) {
	objects, err := reader.Named(ctx, parseKind(p.kind).kind, client.ObjectKey{Namespace: p.namespace, Name: p.name})
	if err != nil {
		return nil, err
	}
	var out []history.Workload
	for _, o := range objects {
		gk := o.GroupVersionKind().GroupKind()
		w := history.Workload{Cluster: p.cluster, Namespace: p.namespace, Group: gk.Group, Kind: gk.Kind, Name: p.name}
		if targetkind.Builtin(gk.Kind) && gk.Group == "apps" {
			out = append(out, w)
			continue
		}
		if h.Service.TargetKinds == nil {
			continue
		}
		d := h.Service.TargetKinds.Lookup(gk)
		if d == nil {
			continue
		}
		views, err := d.View(o)
		if err != nil {
			return nil, err
		}
		for _, v := range views {
			if d.NeedsComponent() {
				w.Component = v.Name
			}
			out = append(out, w)
		}
	}
	return out, nil
}

func annotationsOf(ctx context.Context, reader *snapshot.Reader, w history.Workload) (map[string]string, error) {
	objects, err := reader.Named(ctx, w.Kind, client.ObjectKey{Namespace: w.Namespace, Name: w.Name})
	for _, o := range objects {
		if o.GroupVersionKind().Group == w.Group {
			return o.GetAnnotations(), err
		}
	}
	return nil, err
}

// fitProfileFrom returns the Fit Profile of t, or nil if it doesn't exist.
func fitProfileFrom(
	ctx context.Context, get func(context.Context, types.NamespacedName) (*autoscalingv1alpha1.FitProfile, error), t *autoscalingv1alpha1.Tailoring,
) (*autoscalingv1alpha1.FitProfile, error) {
	profile, err := get(ctx, fitProfileOf(t))
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the Fit Profile of %s/%s: %w", t.Namespace, t.Name, err)
	}
	return profile, nil
}

// blocks returns what stops pull requests for w, apart from its settings.
func (w *foundWorkload) blocks() []policies.Block {
	if w.place == nil || w.place.Controller {
		return []policies.Block{{Code: policies.BlockControllerRunning,
			Message: "A controller analyzes this workload. Policies and overrides only count once the agent of the cluster has replaced it"}}
	}
	out := []policies.Block{{Code: policies.BlockWritesDisabled, Message: "This server doesn't write to Git"}}
	if !w.place.Complete || !w.place.Connected {
		out = append(out, policies.Block{Code: policies.BlockClusterUnavailable, Message: "The agent of the cluster isn't connected, or hasn't sent everything yet"})
	}
	return out
}

func (h *handler) GetEffectiveSettings(ctx context.Context, r GetEffectiveSettingsRequestObject) (GetEffectiveSettingsResponseObject, error) {
	w, err := h.find(ctx, path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component})
	if err != nil {
		return nil, err
	}
	in := policies.Input{
		Workload: policies.Workload(w.Workload), Annotations: w.annotations,
		Tailoring: w.tailoring, TailoringCluster: w.tailoringCluster, FitProfile: w.fitProfile,
	}
	var none *service.NotFoundError
	if in.Atelier, err = h.Service.Atelier(ctx); errors.As(err, &none) {
		in.Atelier = nil
	} else if err != nil {
		return nil, err
	}
	if h.policies != nil {
		if in.Policies, err = h.policies.All(ctx); err != nil {
			return nil, err
		}
		o, err := h.policies.Override(ctx, in.Workload)
		if err == nil {
			in.Override = &o
		} else if !errors.Is(err, policies.ErrOverrideNotFound) {
			return nil, err
		}
	}
	resolved := policies.Resolve(in)
	out := GetEffectiveSettings200JSONResponse{
		Workload: identityOf(w.Workload), Policies: []AppliedPolicy{},
		Settings: append([]EffectiveSetting{}, resolved.Settings...), Guardrails: append([]EffectiveSetting{}, resolved.Guardrails...),
	}
	if w.tailoring != nil {
		out.Tailoring = new(refOf(w.tailoring))
	}
	for _, p := range resolved.Policies {
		out.Policies = append(out.Policies, AppliedPolicy{Name: p.Name, Priority: p.Priority, Mode: optional(p.Mode)})
	}
	blocks := slices.Concat(resolved.Blocks, w.blocks())
	out.Writes = EffectiveWrites{
		Enabled: len(blocks) == 0, BlockedBy: blocks, WriteBack: resolved.WriteBack, WriteBackSource: resolved.WriteBackSource,
	}
	return out, nil
}
