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
	"net/http"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/server/auth"
)

type permittedKey struct{}

// permitted returns where the caller may use the operation of ctx.
func permitted(ctx context.Context) access.Scope {
	scope, _ := ctx.Value(permittedKey{}).(access.Scope)
	return scope
}

// authorize refuses callers who can't use the operation anywhere, and operations that
// aren't in access.V2.
func (h *handler) authorize(next StrictHandlerFunc, operation string) StrictHandlerFunc {
	needed, known := access.V2[operation]
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		if !known {
			return nil, forbidden("Nobody may use this")
		}
		if err := h.unavailable(operation, needed); err != nil {
			return nil, err
		}
		caller := auth.CallerOf(ctx)
		can := caller.Scope(needed.Action)
		scope := needed.Within(can)
		role := string(access.For(needed.Action))
		switch {
		case !scope.Nowhere():
			return next(context.WithValue(ctx, permittedKey{}, scope), w, r, request)
		case needed.Action == access.Administer && !caller.Authenticated:
			return nil, &auth.Problem{Status: http.StatusUnauthorized, Code: auth.CodeKeyRequired,
				Detail: "This always needs an API key with the role " + role + `, and this server has no API keys yet. "server keys create" makes one`}
		case can.Nowhere():
			return nil, forbidden("This needs the role " + role)
		case needed.Reach == access.Everywhere:
			return nil, forbidden("This needs an API key for all clusters")
		}
		return nil, forbidden("This needs an API key for whole clusters")
	}
}

func forbidden(detail string) *auth.Problem {
	return &auth.Problem{Status: http.StatusForbidden, Code: auth.CodeForbidden, Detail: detail}
}

// unavailable tells what an operation for admins needs that this server doesn't have.
func (h *handler) unavailable(operation string, needed access.Permission) error {
	switch {
	case needed.Action != access.Administer:
		return nil // Its handler says so.
	case operation == "CreateCluster" || operation == "CreateBootstrapToken":
		if h.Agents == nil {
			return &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeAgentsRequired,
				Detail: "Agents can't connect to this server: it was started without --agent-ca-dir"}
		}
	case h.Database == nil:
		return needsDatabase("Policies, access rules, audit events and webhooks")
	}
	return nil
}

func needsDatabase(what string) error {
	return &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeDatabaseRequired,
		Detail: what + " need a PostgreSQL database, and this server has none"}
}

var notYet = &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeInternal, Detail: "This server doesn't have this yet"}

func (h *handler) ListAPIKeys(context.Context, ListAPIKeysRequestObject) (ListAPIKeysResponseObject, error) {
	return nil, notYet
}

func (h *handler) ListAccessRules(context.Context, ListAccessRulesRequestObject) (ListAccessRulesResponseObject, error) {
	return nil, notYet
}

func (h *handler) GetAccessRule(context.Context, GetAccessRuleRequestObject) (GetAccessRuleResponseObject, error) {
	return nil, notYet
}

func (h *handler) PutAccessRule(context.Context, PutAccessRuleRequestObject) (PutAccessRuleResponseObject, error) {
	return nil, notYet
}

func (h *handler) DeleteAccessRule(context.Context, DeleteAccessRuleRequestObject) (DeleteAccessRuleResponseObject, error) {
	return nil, notYet
}

func (h *handler) ExportAuditEvents(context.Context, ExportAuditEventsRequestObject) (ExportAuditEventsResponseObject, error) {
	return nil, notYet
}
