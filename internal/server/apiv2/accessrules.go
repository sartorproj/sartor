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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/accessrule"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func (h *handler) ListAPIKeys(ctx context.Context, r ListAPIKeysRequestObject) (ListAPIKeysResponseObject, error) {
	size, err := pageSize(r.Params.PageSize)
	if err != nil {
		return nil, err
	}
	query := queryHash("api-keys", nil)
	last, err := decodePageToken[apikey.Position](r.Params.PageToken, query)
	if err != nil {
		return nil, err
	}
	keys, err := h.keys.Page(ctx, permitted(ctx), last, size+1)
	if err != nil {
		return nil, err
	}
	out := ListAPIKeys200JSONResponse{Items: []APIKey{}}
	if len(keys) > size {
		keys = keys[:size]
		end := keys[size-1]
		if out.NextPageToken, err = encodePageToken(query, apikey.Position{CreatedAt: end.CreatedAt, ID: end.ID}); err != nil {
			return nil, err
		}
	}
	for i := range keys {
		out.Items = append(out.Items, apiKeyOf(&keys[i]))
	}
	return out, nil
}

func apiKeyOf(k *apikey.Key) APIKey {
	out := APIKey{
		ID: k.ID, Name: k.Name, Role: k.Role, Clusters: list(k.Clusters), Namespaces: list(k.Namespaces), State: APIKeyActive,
		CreatedAt: k.CreatedAt.UTC(), ExpiresAt: k.ExpiresAt.UTC(),
	}
	switch {
	case k.RevokedAt != nil:
		out.State, out.RevokedAt = APIKeyRevoked, utc(*k.RevokedAt)
	case !k.ExpiresAt.After(time.Now()):
		out.State = APIKeyExpired
	}
	return out
}

func ruleOf(r *accessrule.Rule) AccessRule {
	v := r.Revision
	return AccessRule{
		Name: r.Name, Description: optional(r.Description), Role: r.Role, Clusters: list(r.Clusters), Namespaces: list(r.Namespaces),
		Subject: AccessSubject{Type: r.Subject.Type, Provider: optional(r.Subject.Provider), ID: r.Subject.ID, Name: optional(r.Subject.Name)}, Source: r.Source, Revision: v.Number,
		CreatedAt: v.CreatedAt.UTC(), UpdatedAt: v.UpdatedAt.UTC(), CreatedBy: v.CreatedBy, UpdatedBy: v.UpdatedBy,
	}
}

func ruleProblem(err error) error {
	var wrong *accessrule.InvalidError
	if errors.As(err, &wrong) {
		return invalid(strings.ToUpper(err.Error()[:1]) + err.Error()[1:])
	}
	return knownProblem(err, []known{
		{accessrule.ErrNotFound, http.StatusNotFound, auth.CodeNotFound},
		{accessrule.ErrFromSettings, http.StatusForbidden, auth.CodeForbidden},
		{accessrule.ErrTooMany, http.StatusConflict, auth.CodeTooManyAccessRules},
		{apikey.ErrLastAdmin, http.StatusConflict, auth.CodeLastAdmin},
		{policies.ErrNoRevision, http.StatusPreconditionRequired, auth.CodeRevisionRequired},
		{policies.ErrRevision, http.StatusPreconditionFailed, auth.CodeRevisionMismatch},
	})
}

func (h *handler) ListAccessRules(ctx context.Context, _ ListAccessRulesRequestObject) (ListAccessRulesResponseObject, error) {
	rules, err := h.rules.List(ctx, permitted(ctx))
	if err != nil {
		return nil, err
	}
	out := ListAccessRules200JSONResponse{Items: []AccessRule{}}
	for i := range rules {
		out.Items = append(out.Items, ruleOf(&rules[i]))
	}
	return out, nil
}

func (h *handler) GetAccessRule(ctx context.Context, r GetAccessRuleRequestObject) (GetAccessRuleResponseObject, error) {
	rule, err := h.rules.Get(ctx, permitted(ctx), r.Rule)
	if err != nil {
		return nil, ruleProblem(err)
	}
	return GetAccessRule200JSONResponse{Body: ruleOf(&rule), Headers: GetAccessRule200ResponseHeaders{ETag: etag(rule.Revision.Number)}}, nil
}

// UnmarshalJSON refuses what isn't in the specification: with a misspelled "clusters", or
// null, the rule would be for all of them.
func (r *AccessRuleInput) UnmarshalJSON(data []byte) error {
	var given map[string]*json.RawMessage
	if err := json.Unmarshal(data, &given); err != nil {
		return err
	}
	if given == nil {
		return errors.New("null is not an access rule")
	}
	for name, value := range given {
		if value == nil {
			return fmt.Errorf("%q is null. Leave it out instead", name)
		}
	}
	type plain AccessRuleInput
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode((*plain)(r))
}

func (h *handler) PutAccessRule(ctx context.Context, r PutAccessRuleRequestObject) (PutAccessRuleResponseObject, error) {
	condition, err := conditionIn(r.Params.IfMatch, r.Params.IfNoneMatch)
	if err != nil {
		return nil, ruleProblem(err)
	}
	in := r.Body
	rule, created, err := h.rules.Put(ctx, permitted(ctx), r.Rule, condition, accessrule.Content{
		Description: value(in.Description, ""), Subject: accessrule.Subject{Type: in.Subject.Type, Provider: value(in.Subject.Provider, ""), ID: in.Subject.ID},
		Grant: access.Grant{Role: in.Role, Clusters: value(in.Clusters, nil), Namespaces: value(in.Namespaces, nil)},
	})
	if err != nil {
		return nil, ruleProblem(err)
	}
	tag := etag(rule.Revision.Number)
	if created {
		return PutAccessRule201JSONResponse{Body: ruleOf(&rule), Headers: PutAccessRule201ResponseHeaders{ETag: tag}}, nil
	}
	return PutAccessRule200JSONResponse{Body: ruleOf(&rule), Headers: PutAccessRule200ResponseHeaders{ETag: tag}}, nil
}

func (h *handler) DeleteAccessRule(ctx context.Context, r DeleteAccessRuleRequestObject) (DeleteAccessRuleResponseObject, error) {
	revision, err := revisionIn(r.Params.IfMatch, policies.ErrRevision)
	if err == nil {
		err = h.rules.Delete(ctx, permitted(ctx), r.Rule, revision)
	}
	if err != nil {
		return nil, ruleProblem(err)
	}
	return DeleteAccessRule204Response{}, nil
}
