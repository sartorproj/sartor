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
	return knownProblem(err, []known{
		{policies.ErrNotFound, http.StatusNotFound, auth.CodeNotFound},
		{policies.ErrOverrideNotFound, http.StatusNotFound, auth.CodeNotFound},
		{policies.ErrTooMany, http.StatusConflict, auth.CodeTooManyPolicies},
		{policies.ErrPriorityTaken, http.StatusConflict, auth.CodePriorityTaken},
		{policies.ErrRevision, http.StatusPreconditionFailed, auth.CodeRevisionMismatch},
		{policies.ErrOtherClusters, http.StatusForbidden, auth.CodeForbidden},
	})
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
	for _, p := range all {
		list.Items = append(list.Items, policyOf(p))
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
	revision, err := revisionIn(r.Params.IfMatch, policies.ErrRevision)
	if err != nil {
		return nil, policyProblem(err)
	}
	p, created, err := h.policies.Put(ctx, scope, r.Policy, revision, *r.Body)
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
	case !caller.May(auth.Write, auth.Object{Cluster: p.cluster}):
		return &auth.Problem{Status: http.StatusForbidden, Code: auth.CodeForbidden, Detail: "This needs the role operator"}
	}
	return nil
}

func (h *handler) PutOverride(ctx context.Context, r PutOverrideRequestObject) (PutOverrideResponseObject, error) {
	p := path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component}
	if err := h.mayOverride(ctx, p); err != nil {
		return nil, err
	}
	revision, err := revisionIn(r.Params.IfMatch, policies.ErrRevision)
	if err != nil {
		return nil, policyProblem(err)
	}
	found, err := h.find(ctx, p)
	if err != nil {
		return nil, err
	}
	if found.tailoring != nil && (r.Body.WriteBack != nil || r.Body.Settings.Strategy != nil) {
		return nil, invalid("writeBack and settings.strategy are only for workloads without a Tailoring. The Tailoring " +
			found.tailoring.Namespace + "/" + found.tailoring.Name + " decides about them")
	}
	o, created, err := h.policies.PutOverride(ctx, policies.Workload(found.Workload), revision, *r.Body)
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
