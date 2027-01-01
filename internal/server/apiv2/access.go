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
	"strings"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin"
)

type (
	permittedKey struct{}
	requestKey   struct{}
)

// requestOf returns the request of ctx, for operations with access.SignIn, some of which need its cookies.
func requestOf(ctx context.Context) *http.Request { return ctx.Value(requestKey{}).(*http.Request) }

// permitted returns where the caller may use the operation of ctx.
func permitted(ctx context.Context) access.Scope {
	scope, _ := ctx.Value(permittedKey{}).(access.Scope)
	return scope
}

// authorize refuses callers who can't use the operation anywhere, and operations that
// aren't in access.V2.
func (h *handler) authorize(next StrictHandlerFunc, operation string) StrictHandlerFunc {
	allowed := h.allowed(next, operation)
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		answer, err := allowed(ctx, w, r, request)
		problem := asProblem(err)
		if problem != nil && problem.Status == http.StatusForbidden && !access.Reading(r.Method) && auth.CallerOf(ctx).Authenticated {
			h.Audit.Refused(ctx, operationID(operation))
		}
		return answer, err
	}
}

// operationID returns the name of an operation that isn't a GET as the specification has it.
func operationID(operation string) string { return strings.ToLower(operation[:1]) + operation[1:] }

func (h *handler) allowed(next StrictHandlerFunc, operation string) StrictHandlerFunc {
	needed, known := access.V2[operation]
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		if !known {
			return nil, forbidden("Nobody may use this")
		}
		if err := h.unavailable(operation, needed); err != nil {
			return nil, err
		}
		switch needed.Action {
		case access.SignIn:
			return next(context.WithValue(ctx, requestKey{}, r), w, r, request)
		case access.Own:
			if personWithSession(ctx) != nil {
				return next(ctx, w, r, request)
			}
			return nil, sessionRequired
		case access.Approve:
			if personWithSession(ctx) == nil {
				return nil, sessionRequired
			}
		}
		caller := auth.CallerOf(ctx)
		can := caller.Scope(needed.Action)
		scope := needed.Within(can)
		role := string(access.For(needed.Action))
		switch {
		case needed.Action == access.Halt && !caller.Authenticated:
			return nil, keyRequired("This always needs an API key with the role " + role)
		case !scope.Nowhere():
			return next(context.WithValue(ctx, permittedKey{}, scope), w, r, request)
		case needed.Action == access.Administer && !caller.Authenticated:
			return nil, keyRequired("This always needs an API key with the role " + role)
		case can.Nowhere():
			return nil, forbidden("This needs the role " + role)
		case needed.Reach == access.Everywhere:
			return nil, forbidden("This needs rights for all clusters")
		}
		return nil, forbidden("This needs rights for whole clusters")
	}
}

func keyRequired(why string) error {
	return &auth.Problem{Status: http.StatusUnauthorized, Code: auth.CodeKeyRequired,
		Detail: why + `, and this server has no API keys yet. "server keys create" makes one`}
}

var sessionRequired = &auth.Problem{Status: http.StatusForbidden, Code: auth.CodeSessionRequired,
	Detail: "Only somebody who is signed in with a browser can do this"}

// personWithSession returns who is signed in with a browser, or nil for everybody else.
func personWithSession(ctx context.Context) *signin.User {
	if i := auth.CallerOf(ctx).Identity; i != nil && i.Credential == signin.CredentialSession {
		return i.User
	}
	return nil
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
	case (operation == "ListUsers" || operation == "EndUserSessions") && h.SignIn == nil:
		return &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeSignInNeeded,
			Detail: "People can't sign in to this server: it was started without --sign-in-config"}
	case (operation == "ListGroups" || operation == "ListScimProviders") && !h.SignIn.UsesSCIM():
		return &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeSCIMNeeded,
			Detail: "No identity provider sends people and groups to this server: none has scim in the file of --sign-in-config"}
	case operation == "TestIntegration":
		return nil // It works without a database.
	case h.Database == nil:
		return needsDatabase("Policies, access rules, audit events, webhooks, alert routes and messages")
	}
	return nil
}

func needsDatabase(what string) error {
	return &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeDatabaseRequired,
		Detail: what + " need a PostgreSQL database, and this server has none"}
}
