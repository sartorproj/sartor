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

// Package apiv2 is the API v2. api/openapi/v2.yaml describes it, and the types
// and routes are generated from there.
package apiv2

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/sartorproj/sartor/api/openapi"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/accessrule"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/webhook"
)

// answerTimeout leaves room below the server's write timeout of 15s, so that a
// timeout is still answered.
const answerTimeout = 12 * time.Second

// maxBody is the largest body of a request.
const maxBody = 64 << 10

// Options configure the API.
type Options struct {
	Service *service.Service
	// Cluster is the name of the cluster Sartor runs in.
	Cluster string
	// Database has the history. Nil means that there is none besides the
	// status of the Tailorings.
	Database *database.DB
	// Agents are the clusters with an agent, or nil if none can connect.
	Agents *clusters.Store
	// AgentAccess is for new agents.
	AgentAccess AgentAccess
	// Fleet has the results of the clusters that are analyzed here, or is nil if
	// none is.
	Fleet *fleet.Fleet
	// Audit and Webhooks are nil without a database.
	Audit    *audit.Log
	Webhooks *webhook.Store
	Version  string
	// SecretKeys tells whether there are API keys in the Kubernetes Secret, which can do everything.
	SecretKeys bool
	// SignIn is nil when people can't sign in.
	SignIn *signin.Service
}

type handler struct {
	Options
	lists   tailoringCache
	listAge time.Duration
	history *history.Reader
	// policies is nil without a database.
	policies *policies.Store
	// rules and keys are nil without one too.
	rules *accessrule.Store
	keys  *apikey.Store
}

var _ StrictServerInterface = (*handler)(nil)

// New returns the handler of everything below auth.PathV2. It expects
// auth.Middleware around it.
func New(o Options) http.Handler {
	h := newHandler(o)
	return h.routes()
}

func newHandler(o Options) *handler {
	h := &handler{Options: o, listAge: maxListAge}
	if o.Database != nil {
		h.history, h.policies = history.NewReader(o.Database), policies.NewStore(o.Database)
		h.rules, h.keys = accessrule.NewStore(o.Database, o.SecretKeys || o.SignIn != nil), apikey.NewStore(o.Database)
	}
	if o.SignIn != nil {
		h.rules.UsePeople(func() (list []accessrule.Provider) {
			for _, p := range o.SignIn.Providers() {
				list = append(list, accessrule.Provider{ID: p.ID, Issuer: p.Issuer, SCIM: p.SCIM})
			}
			return list
		})
	}
	return h
}

func (h *handler) routes() http.Handler {
	mux := http.NewServeMux()
	HandlerWithOptions(NewStrictHandlerWithOptions(h, []StrictMiddlewareFunc{h.authorize, checkParameters}, StrictHTTPServerOptions{
		RequestErrorHandlerFunc: badRequest, ResponseErrorHandlerFunc: failed,
	}), StdHTTPServerOptions{BaseURL: auth.PathV2, BaseRouter: mux, ErrorHandlerFunc: badRequest})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, route := mux.Handler(r)
		timeout := answerTimeout
		switch route {
		case "":
			noRoute(mux, w, r)
			return
		case exportRoute:
			timeout = exportTimeout
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		r = r.WithContext(ctx)
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		mux.ServeHTTP(w, r)
	})
}

func noRoute(mux *http.ServeMux, w http.ResponseWriter, r *http.Request) {
	var allowed []string
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete} {
		other := r.Clone(r.Context())
		other.Method = method
		if _, route := mux.Handler(other); route != "" {
			allowed = append(allowed, method)
		}
	}
	if len(allowed) > 0 {
		methods := strings.Join(allowed, ", ")
		w.Header().Set("Allow", methods)
		auth.WriteProblem(w, auth.Problem{
			Status: http.StatusMethodNotAllowed, Code: auth.CodeMethodNotAllowed, Detail: "The only methods here are " + methods,
		})
		return
	}
	auth.WriteProblem(w, *notFound("There is nothing at this path"))
}

func badRequest(w http.ResponseWriter, _ *http.Request, err error) {
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		auth.WriteProblem(w, auth.Problem{Status: http.StatusRequestEntityTooLarge, Code: auth.CodeRequestTooLarge,
			Detail: fmt.Sprintf("The request is larger than %d bytes", large.Limit)})
		return
	}
	auth.WriteProblem(w, *cmp.Or(asProblem(err), invalid(err.Error())))
}

// failed answers with the error of an operation.
func failed(w http.ResponseWriter, r *http.Request, err error) {
	problem := asProblem(err)
	if problem == nil {
		problem = problemOf(r.Context(), err)
	}
	if problem.Status == http.StatusInternalServerError {
		log.FromContext(r.Context()).WithName("api").Error(err, "request failed", "path", r.URL.Path, "requestId", audit.RequestOf(r.Context()).ID)
	}
	auth.WriteProblem(w, *problem)
}

func asProblem(err error) *auth.Problem {
	var problem *auth.Problem
	errors.As(err, &problem)
	return problem
}

func problemOf(ctx context.Context, err error) *auth.Problem {
	var missing *service.NotFoundError
	var wrong *service.InvalidError
	var late *service.TimeoutError
	var source *fleet.SourceError
	switch {
	case errors.As(err, &missing):
		return &auth.Problem{Status: http.StatusNotFound, Code: auth.CodeAtelierNotFound, Detail: err.Error()}
	case errors.As(err, &wrong):
		return invalid(err.Error())
	case errors.Is(err, database.ErrUnavailable):
		return databaseAway
	case errors.Is(err, agents.ErrNotConnected):
		return &auth.Problem{Status: http.StatusServiceUnavailable, Code: auth.CodeAgentUnavailable, Detail: err.Error()}
	case errors.As(err, &source):
		return &auth.Problem{Status: http.StatusServiceUnavailable, Code: auth.CodeMetricsUnavailable, Detail: err.Error()}
	case errors.As(err, &late), ctx.Err() != nil:
		return &auth.Problem{Status: http.StatusGatewayTimeout, Code: auth.CodeTimeout, Detail: "It took too long: " + err.Error()}
	}
	return &auth.Problem{Status: http.StatusInternalServerError, Code: auth.CodeInternal, Detail: err.Error()}
}

var databaseAway = &auth.Problem{
	Status: http.StatusServiceUnavailable, Code: auth.CodeDatabaseUnavailable,
	Detail: "The database is not available at the moment",
}

func invalid(detail string) *auth.Problem {
	return &auth.Problem{Status: http.StatusBadRequest, Code: auth.CodeInvalidParameter, Detail: detail}
}

func notFound(detail string) *auth.Problem {
	return &auth.Problem{Status: http.StatusNotFound, Code: auth.CodeNotFound, Detail: detail}
}

func (h *handler) GetSpecification(context.Context, GetSpecificationRequestObject) (GetSpecificationResponseObject, error) {
	return GetSpecification200ApplicationYamlResponse{Body: bytes.NewReader(openapi.V2), ContentLength: int64(len(openapi.V2))}, nil
}

func (h *handler) GetServerInfo(ctx context.Context, _ GetServerInfoRequestObject) (GetServerInfoResponseObject, error) {
	info := GetServerInfo200JSONResponse{
		Version: h.Version, Cluster: h.Cluster, Database: h.databaseState(ctx), Missing: []MissingFeature{}, Caller: h.callerOf(ctx),
	}
	if h.SignIn == nil {
		info.Missing = append(info.Missing, MissingFeature{Feature: "signIn", Reason: "People can't sign in, because the server was started without --sign-in-config"})
	}
	if h.Database == nil {
		info.Missing = append(info.Missing,
			MissingFeature{Feature: "apiKeys", Reason: "API keys with a role and an expiry date need a PostgreSQL database"},
			MissingFeature{Feature: "longHistory", Reason: "Without a PostgreSQL database there is only as much history as the status of a Tailoring has room for"},
			MissingFeature{Feature: "auditEvents", Reason: "Keeping who did what needs a PostgreSQL database"},
			MissingFeature{Feature: "accessRules", Reason: "Access rules need a PostgreSQL database"},
			MissingFeature{Feature: "webhooks", Reason: "Webhooks need a PostgreSQL database"},
			MissingFeature{Feature: "policies", Reason: "Policies and overrides need a PostgreSQL database"},
		)
	} else if h.Webhooks == nil || !h.Webhooks.HasKey() {
		info.Missing = append(info.Missing, MissingFeature{Feature: "webhooks", Reason: "Webhooks need a key to encrypt their secrets, in " + webhook.KeyVariable})
	}
	if h.Agents == nil {
		info.Missing = append(info.Missing, MissingFeature{Feature: "agents", Reason: "Agents in other clusters can't connect, because the server has no certificate authority for them"})
	}
	if h.Fleet != nil && !h.Fleet.WriteToGit {
		info.Missing = append(info.Missing, MissingFeature{Feature: "gitWriteback", Reason: "The server only recommends for the clusters with an agent, because it was started without --enable-git-writeback"})
	}
	if h.Fleet != nil && info.Database == DatabaseReady {
		// The rest of the answer is worth more than this.
		if late, err := h.Fleet.Late(ctx); err == nil && late != nil {
			info.Problems = &[]ServerProblem{{Code: "analysesLate", Message: late.String()}}
		}
	}
	// It names the group, which is only for those who can change something about it.
	if h.SignIn.UsesSCIM() && info.Database == DatabaseReady && auth.CallerOf(ctx).Scope(access.Administer).All() {
		if list, err := h.SignIn.SCIMProviders(ctx); err == nil {
			for _, p := range list {
				if p.AdminGroup != nil {
					all := append(value(info.Problems, nil), ServerProblem{Code: "adminGroupMissing", Message: p.AdminGroup.Message})
					info.Problems = &all
				}
			}
		}
	}
	if _, err := h.Service.Discovery(); err != nil {
		info.Missing = append(info.Missing, MissingFeature{Feature: "discovery", Reason: "Workloads without a Tailoring aren't looked for: " + err.Error()})
	}
	if h.Fleet == nil {
		info.Missing = append(info.Missing, MissingFeature{Feature: "consolidation",
			Reason: "What keeps nodes from being removed is only looked for in clusters with an agent, by a server with --enable-analysis"})
	}
	return info, nil
}

func (h *handler) callerOf(ctx context.Context) Caller {
	caller := auth.CallerOf(ctx)
	out := Caller{Role: string(caller.Role()), Authenticated: caller.Authenticated, Grants: []Grant{}}
	var names []string
	for _, g := range caller.Grants {
		out.Grants = append(out.Grants, Grant{Role: g.Role, Clusters: list(g.Clusters), Namespaces: list(g.Namespaces)})
		names = append(names, g.Clusters...)
	}
	if !slices.ContainsFunc(caller.Grants, func(g access.Grant) bool { return g.Clusters == nil }) {
		slices.Sort(names)
		out.Clusters = list(append([]string{}, slices.Compact(names)...))
	}
	if !caller.Authenticated {
		return out
	}
	out.Credential = new(caller.Credential())
	out.Subject = &CallerSubject{Type: string(caller.Actor.Kind), ID: optional(caller.Actor.ID), Name: caller.Actor.Name}
	i := caller.Identity
	if i == nil {
		return out
	}
	out.ExpiresAt = utc(i.ExpiresAt)
	if i.User != nil {
		out.Subject.Email, out.Subject.Provider = optional(i.User.Email), &i.User.Provider
		out.Groups, out.GroupDetails = list(append([]string{}, i.User.Groups...)), new(groupDetails(i.User))
	}
	if i.NoAccess != "" {
		out.NoAccess = &NoAccess{Code: i.NoAccess, Message: noAccess[i.NoAccess]}
	}
	if i.Limited != "" {
		message := "Some of your rights are reduced to viewer until an admin confirms that the identity " +
			"provider has sent everybody again, because this database was restored from a backup."
		if h.SignIn != nil && h.SignIn.HasRecovery() {
			message += " The recovery key can confirm this."
		}
		message += " An admin whose rights don't come from a SCIM group can confirm this too."
		out.Limited = &Limited{Code: LimitedCode(i.Limited), Message: message}
	}
	return out
}

var noAccess = map[string]string{
	signin.NoMatchingRule: "You are signed in, but no access rule is about you or one of your groups. Ask an admin of Sartor for one.",
	signin.NoGroups:       "You are signed in, but the identity provider sent no groups, and no access rule is about you. An admin has to change that.",
	signin.TooManyGroups: "You are signed in, but you are in so many groups that the identity provider left them out. " +
		"An admin has to limit the groups that it sends, or add an access rule for you.",
}

// databaseState asks the database, because it can be away again after it was
// ready.
func (h *handler) databaseState(ctx context.Context) DatabaseState {
	if h.Database == nil {
		return DatabaseNone
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if h.Database.Ping(ctx) != nil {
		return DatabaseUnavailable
	}
	return DatabaseReady
}
