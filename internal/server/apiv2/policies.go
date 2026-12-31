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
	"net/http"
	"strings"

	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/auth"
)

// policyReader returns the only clusters whose policies the caller may see, or nil
// for all.
func (h *handler) policyReader(ctx context.Context) ([]string, error) {
	if h.policies == nil {
		return nil, needsDatabase("Policies and overrides")
	}
	return clustersOf(ctx, nil)
}

func (h *handler) policyWriter(ctx context.Context) ([]string, error) {
	if h.policies == nil {
		return nil, needsDatabase("Policies and overrides")
	}
	return administrator(ctx)
}

func policyProblem(err error) error {
	var wrong *policies.InvalidError
	if errors.As(err, &wrong) {
		return invalid(strings.ToUpper(err.Error()[:1]) + err.Error()[1:])
	}
	var taken *policies.PriorityTakenError
	if errors.As(err, &taken) {
		return &auth.Problem{Status: http.StatusConflict, Code: auth.CodePriorityTaken, Policy: taken.Policy,
			Detail: strings.ToUpper(err.Error()[:1]) + err.Error()[1:]}
	}
	return knownProblem(err, []known{
		{policies.ErrNotFound, http.StatusNotFound, auth.CodeNotFound},
		{policies.ErrOverrideNotFound, http.StatusNotFound, auth.CodeNotFound},
		{policies.ErrTooMany, http.StatusConflict, auth.CodeTooManyPolicies},
		{policies.ErrNoRevision, http.StatusPreconditionRequired, auth.CodeRevisionRequired},
		{policies.ErrRevision, http.StatusPreconditionFailed, auth.CodeRevisionMismatch},
		{policies.ErrOtherClusters, http.StatusForbidden, auth.CodeForbidden},
	})
}

// conditionIn returns what the headers of a PUT ask for.
func conditionIn(match, noneMatch *string) (c policies.Condition, err error) {
	if noneMatch != nil {
		if *noneMatch != "*" || match != nil {
			return c, invalid("If-None-Match can only be *, without If-Match")
		}
		c.New = true
	}
	c.Revision, err = revisionIn(match, policies.ErrRevision)
	return c, err
}

func policyOf(p policies.Policy) Policy {
	r := p.Revision
	return Policy{
		Name: p.Name, Description: optional(p.Description), Priority: p.Priority, Enabled: p.Enabled, Scope: p.Scope, Mode: optional(p.Mode),
		Preset: optional(p.Preset), Settings: p.Settings, Guardrails: p.Guardrails, Revision: r.Number,
		CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(), CreatedBy: r.CreatedBy, UpdatedBy: r.UpdatedBy,
	}
}

func (h *handler) ListPolicies(ctx context.Context, _ ListPoliciesRequestObject) (ListPoliciesResponseObject, error) {
	scope, err := h.policyReader(ctx)
	if err != nil {
		return nil, err
	}
	all, err := h.policies.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	list := ListPolicies200JSONResponse{Items: []Policy{}}
	if len(all) == 0 {
		return list, nil
	}
	workloads, err := h.gather(ctx, scope, "", "")
	if err != nil {
		return nil, err
	}
	for _, p := range all {
		item := policyOf(p)
		item.Matching = new(count(workloads, p.Scope))
		list.Items = append(list.Items, item)
	}
	return list, nil
}

func (h *handler) GetPolicy(ctx context.Context, r GetPolicyRequestObject) (GetPolicyResponseObject, error) {
	scope, err := h.policyReader(ctx)
	if err != nil {
		return nil, err
	}
	p, err := h.policies.Get(ctx, scope, r.Policy)
	if err != nil {
		return nil, policyProblem(err)
	}
	return GetPolicy200JSONResponse{Body: policyOf(p), Headers: GetPolicy200ResponseHeaders{ETag: etag(p.Revision.Number)}}, nil
}

func (h *handler) PutPolicy(ctx context.Context, r PutPolicyRequestObject) (PutPolicyResponseObject, error) {
	scope, err := h.policyWriter(ctx)
	if err != nil {
		return nil, err
	}
	condition, err := conditionIn(r.Params.IfMatch, r.Params.IfNoneMatch)
	if err != nil {
		return nil, policyProblem(err)
	}
	p, created, err := h.policies.Put(ctx, scope, r.Policy, condition, *r.Body)
	if err != nil {
		return nil, policyProblem(err)
	}
	tag := etag(p.Revision.Number)
	if created {
		return PutPolicy201JSONResponse{Body: policyOf(p), Headers: PutPolicy201ResponseHeaders{ETag: tag}}, nil
	}
	return PutPolicy200JSONResponse{Body: policyOf(p), Headers: PutPolicy200ResponseHeaders{ETag: tag}}, nil
}

func (h *handler) DeletePolicy(ctx context.Context, r DeletePolicyRequestObject) (DeletePolicyResponseObject, error) {
	scope, err := h.policyWriter(ctx)
	if err != nil {
		return nil, err
	}
	revision, err := revisionIn(r.Params.IfMatch, policies.ErrRevision)
	if err == nil {
		err = h.policies.Delete(ctx, scope, r.Policy, revision)
	}
	if err != nil {
		return nil, policyProblem(err)
	}
	return DeletePolicy204Response{}, nil
}

func (h *handler) ListPolicyPresets(context.Context, ListPolicyPresetsRequestObject) (ListPolicyPresetsResponseObject, error) {
	return ListPolicyPresets200JSONResponse{Items: policies.Presets()}, nil
}

func overrideOf(o policies.Override) Override {
	r := o.Revision
	return Override{
		Workload: identityOf(history.Workload(o.Workload)), Reason: optional(o.Reason), Paused: o.Paused, Settings: o.Settings,
		WriteBack: o.WriteBack, Revision: r.Number,
		CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(), CreatedBy: r.CreatedBy, UpdatedBy: r.UpdatedBy,
	}
}

func (h *handler) ListOverrides(ctx context.Context, r ListOverridesRequestObject) (ListOverridesResponseObject, error) {
	if h.policies == nil {
		return nil, needsDatabase("Policies and overrides")
	}
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("overrides", p)
	last, err := decodePageToken[policies.Workload](token, query)
	if err != nil {
		return nil, err
	}
	q := policies.OverrideQuery{Namespaces: value(p.Namespace, nil), After: last, Limit: size + 1}
	if q.Clusters, err = clustersOf(ctx, p.Cluster); err != nil {
		return nil, err
	}
	overrides, err := h.policies.Overrides(ctx, q)
	if err != nil {
		return nil, err
	}
	list := ListOverrides200JSONResponse{Items: []Override{}}
	if len(overrides) > size {
		overrides = overrides[:size]
		if list.NextPageToken, err = encodePageToken(query, overrides[size-1].Workload); err != nil {
			return nil, err
		}
	}
	for _, o := range overrides {
		list.Items = append(list.Items, overrideOf(o))
	}
	return list, nil
}

// overrideAt returns the override at p, also when the workload is gone.
func (h *handler) overrideAt(ctx context.Context, p path) (policies.Override, error) {
	if h.policies == nil {
		return policies.Override{}, needsDatabase("Policies and overrides")
	}
	if err := p.allowed(ctx); err != nil {
		return policies.Override{}, err
	}
	overrides, err := h.policies.Overrides(ctx, policies.OverrideQuery{
		Clusters: []string{p.cluster}, Namespaces: []string{p.namespace}, Kind: new(parseKind(p.kind).kind), Name: &p.name,
	})
	if err != nil {
		return policies.Override{}, err
	}
	workloads := make([]history.Workload, 0, len(overrides))
	for _, o := range overrides {
		workloads = append(workloads, history.Workload(o.Workload))
	}
	found, ok, err := p.one(workloads)
	if err != nil {
		return policies.Override{}, err
	}
	for _, o := range overrides {
		if ok && history.Workload(o.Workload) == found {
			return o, nil
		}
	}
	return policies.Override{}, policies.ErrOverrideNotFound
}

func (h *handler) GetOverride(ctx context.Context, r GetOverrideRequestObject) (GetOverrideResponseObject, error) {
	o, err := h.overrideAt(ctx, path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component})
	if err != nil {
		return nil, policyProblem(err)
	}
	return GetOverride200JSONResponse{Body: overrideOf(o), Headers: GetOverride200ResponseHeaders{ETag: etag(o.Revision.Number)}}, nil
}

// mayOverride tells whether the caller may change the override at p.
func (h *handler) mayOverride(ctx context.Context, p path) error {
	if h.policies == nil {
		return needsDatabase("Policies and overrides")
	}
	if err := p.allowed(ctx); err != nil {
		return err
	}
	caller := auth.CallerOf(ctx)
	switch {
	case !caller.Authenticated:
		return &auth.Problem{Status: http.StatusUnauthorized, Code: auth.CodeKeyRequired,
			Detail: `This always needs an API key with the role operator, and this server has no API keys yet. "server keys create" makes one`}
	case !caller.May(auth.Write, auth.Object{Cluster: p.cluster, Namespace: p.namespace}):
		return &auth.Problem{Status: http.StatusForbidden, Code: auth.CodeForbidden, Detail: "This needs the role operator"}
	}
	return nil
}

func (h *handler) PutOverride(ctx context.Context, r PutOverrideRequestObject) (PutOverrideResponseObject, error) {
	p := path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component}
	if err := h.mayOverride(ctx, p); err != nil {
		return nil, err
	}
	condition, err := conditionIn(r.Params.IfMatch, r.Params.IfNoneMatch)
	if err != nil {
		return nil, policyProblem(err)
	}
	found, err := h.find(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := found.takes(r.Body); err != nil {
		return nil, err
	}
	o, created, err := h.policies.PutOverride(ctx, policies.Workload(found.Workload), condition, *r.Body)
	if err != nil {
		return nil, policyProblem(err)
	}
	tag := etag(o.Revision.Number)
	if created {
		return PutOverride201JSONResponse{Body: overrideOf(o), Headers: PutOverride201ResponseHeaders{ETag: tag}}, nil
	}
	return PutOverride200JSONResponse{Body: overrideOf(o), Headers: PutOverride200ResponseHeaders{ETag: tag}}, nil
}

func (h *handler) DeleteOverride(ctx context.Context, r DeleteOverrideRequestObject) (DeleteOverrideResponseObject, error) {
	p := path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component}
	if err := h.mayOverride(ctx, p); err != nil {
		return nil, err
	}
	revision, err := revisionIn(r.Params.IfMatch, policies.ErrRevision)
	if err != nil {
		return nil, policyProblem(err)
	}
	o, err := h.overrideAt(ctx, p)
	if err == nil {
		err = h.policies.DeleteOverride(ctx, o.Workload, revision)
	}
	if err != nil {
		return nil, policyProblem(err)
	}
	return DeleteOverride204Response{}, nil
}

// takes tells whether the workload can have such an override.
func (w *foundWorkload) takes(o *policies.OverrideContent) error {
	if w.tailoring != nil && (o.WriteBack != nil || o.Settings.Strategy != nil) {
		return invalid(fmt.Sprintf("writeBack and settings.strategy are only for workloads without a Tailoring. The Tailoring %s/%s decides about them",
			w.tailoring.Namespace, w.tailoring.Name))
	}
	return nil
}

// maxPreview is how many workloads a preview shows.
const maxPreview = 200

func (h *handler) PreviewPolicy(ctx context.Context, r PreviewPolicyRequestObject) (PreviewPolicyResponseObject, error) {
	scope, err := h.policyWriter(ctx)
	if err != nil {
		return nil, err
	}
	before, after, err := h.policies.Replaced(ctx, scope, r.Body.Name, r.Body.Policy)
	if err != nil {
		return nil, policyProblem(err)
	}
	workloads, err := h.gather(ctx, scope, "", "")
	if err != nil {
		return nil, err
	}
	overrides, err := h.policies.Overrides(ctx, policies.OverrideQuery{Clusters: scope})
	if err != nil {
		return nil, err
	}
	of := make(map[policies.Workload]*policies.Override, len(overrides))
	for i := range overrides {
		of[overrides[i].Workload] = &overrides[i]
	}
	atelier, err := h.atelier(ctx)
	if err != nil {
		return nil, err
	}
	out := PreviewPolicy200JSONResponse{Items: []PolicyPreviewItem{}}
	if r.Body.Policy != nil && r.Body.Policy.Enabled {
		out.Matching = count(workloads, r.Body.Policy.Scope)
	}
	for i := range workloads {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		in := workloads[i].input(atelier)
		in.Override, in.Policies = of[in.Workload], before
		old := policies.Resolve(in)
		in.Policies = after
		differences := policies.Differences(old, policies.Resolve(in))
		if len(differences) == 0 {
			continue
		}
		if out.Changed++; out.Changed <= maxPreview {
			out.Items = append(out.Items, PolicyPreviewItem{Workload: identityOf(workloads[i].Workload), Changes: differences})
		}
	}
	return out, nil
}

func (h *handler) PreviewOverride(ctx context.Context, r PreviewOverrideRequestObject) (PreviewOverrideResponseObject, error) {
	p := path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component}
	if err := h.mayOverride(ctx, p); err != nil {
		return nil, err
	}
	w, err := h.find(ctx, p)
	if err != nil {
		return nil, err
	}
	in, err := h.inputOf(ctx, w)
	if err != nil {
		return nil, err
	}
	old := policies.Resolve(in)
	in.Override = nil
	if o := r.Body.Override; o != nil {
		if err := o.Check(); err != nil {
			return nil, policyProblem(err)
		}
		if err := w.takes(o); err != nil {
			return nil, err
		}
		in.Override = &policies.Override{Workload: in.Workload, OverrideContent: *o}
	}
	return PreviewOverride200JSONResponse{
		Workload: identityOf(w.Workload), Changes: policies.Differences(old, policies.Resolve(in)),
	}, nil
}
