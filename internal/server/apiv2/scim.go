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

	"github.com/sartorproj/sartor/internal/signin"
)

func (h *handler) ListGroups(ctx context.Context, r ListGroupsRequestObject) (ListGroupsResponseObject, error) {
	size, err := pageSize(r.Params.PageSize)
	if err != nil {
		return nil, err
	}
	search, provider := value(r.Params.Search, ""), value(r.Params.Provider, "")
	query := queryHash("groups", [2]string{search, provider})
	last, err := decodePageToken[signin.UserPosition](r.Params.PageToken, query)
	if err != nil {
		return nil, err
	}
	groups, err := h.SignIn.SCIMGroups(ctx, permitted(ctx), search, provider, last, size+1)
	if err != nil {
		return nil, err
	}
	out := ListGroups200JSONResponse{Items: []Group{}}
	if len(groups) > size {
		groups = groups[:size]
		end := groups[size-1]
		if out.NextPageToken, err = encodePageToken(query, signin.UserPosition{Name: end.Name, ID: end.ID}); err != nil {
			return nil, err
		}
	}
	for _, g := range groups {
		out.Items = append(out.Items, Group{
			ID: g.ID, Provider: g.Provider, Name: g.Name, ExternalID: optional(g.ExternalID), Members: g.Members,
			AdminGroup: g.Admin, CreatedAt: g.CreatedAt.UTC(),
		})
	}
	return out, nil
}

func (h *handler) ListScimProviders(ctx context.Context, _ ListScimProvidersRequestObject) (ListScimProvidersResponseObject, error) {
	list, err := h.SignIn.SCIMProviders(ctx)
	if err != nil {
		return nil, err
	}
	out := ListScimProviders200JSONResponse{Items: []ScimProvider{}}
	for _, p := range list {
		item := ScimProvider{ID: p.ID, Name: p.Name, BaseURL: p.BaseURL, Users: p.Users, Groups: p.Groups, GroupRulesWithoutEffect: p.IdleRules}
		if p.LastRequestAt != nil {
			item.LastRequestAt = utc(*p.LastRequestAt)
		}
		if p.LimitedSince != nil {
			item.LimitedSince = utc(*p.LimitedSince)
		}
		if p.AdminGroup != nil {
			item.AdminGroupProblem = &AdminGroupProblem{Code: p.AdminGroup.Code, Message: p.AdminGroup.Message}
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func (h *handler) ConfirmScimSync(ctx context.Context, r ConfirmScimSyncRequestObject) (ConfirmScimSyncResponseObject, error) {
	err := h.SignIn.ConfirmSync(ctx, permitted(ctx), r.Provider)
	if errors.Is(err, signin.ErrNoSCIM) {
		return nil, notFound("There is no identity provider " + r.Provider + " that uses SCIM")
	}
	if err != nil {
		return nil, err
	}
	return ConfirmScimSync204Response{}, nil
}
