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

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/sartorproj/sartor/api/openapi"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/accessrule"
	"github.com/sartorproj/sartor/internal/alertfix"
	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/messages"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/webhook"
)

// answerTimeout leaves room below the server's write timeout of 15s, so that a
// timeout is still answered.
const answerTimeout = 12 * time.Second

// maxBody is the largest body of a request.
const maxBody = 64 << 10

// samlRoute takes the answers of SAML identity providers, which are long for somebody in many groups.
const samlRoute = "POST " + auth.PathSAML + "{provider}/acs"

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
	// AlertLogs is nil without a database too.
	AlertLogs *alertlogs.Store
	// Integrations are those that this server has settings for, or nil if none are known.
	Integrations *checks.Checks
	// Alerts are those that the receivers got, or nil without a database.
	Alerts  *alerts.Alerts
	Version string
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
	// messages is nil without a database.
	messages *messages.Store
	// troubleshooter and alertRoutes are nil without a database.
	troubleshooter *troubleshoot.Troubleshooter
	alertRoutes    *troubleshoot.Routes
	// fixer is nil without clusters that are analyzed here too.
	fixer *alertfix.Fixer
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
	if h.Integrations == nil {
		h.Integrations = checks.New(&integration.Set{}, o.Database, logr.Discard())
	}
	if h.Alerts == nil && o.Database != nil {
		h.Alerts = alerts.New(alerts.Options{DB: o.Database, Integrations: h.Integrations.Set, Log: logr.Discard()})
	}
	if o.Database != nil {
		h.history, h.policies = history.NewReader(o.Database), policies.NewStore(o.Database)
		h.messages = messages.NewStore(o.Database, h.Integrations.Set)
		h.troubleshooter = troubleshoot.New(troubleshoot.Options{DB: o.Database, Integrations: h.Integrations.Set, Alerts: h.Alerts, Cluster: o.Cluster, Logs: logsOf(o.AlertLogs), Log: logr.Discard()})
		h.alertRoutes = troubleshoot.NewRoutes(o.Database, h.Integrations.Set)
		if o.Fleet != nil {
			h.fixer = alertfix.New(alertfix.Options{DB: o.Database, Fleet: o.Fleet, Evidence: h.troubleshooter.Evidence, Audit: o.Audit, Log: logr.Discard()})
		}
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

	mux.HandleFunc("POST "+auth.PathReceivers+"{receiver}", h.receiveAlerts)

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
		limit := int64(maxBody)
		switch {
		case strings.HasPrefix(route, "POST "+auth.PathReceivers):
			limit = maxDelivery
		case route == samlRoute:
			limit = signin.MaxSAMLResponse
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		r = r.WithContext(ctx)
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		mux.ServeHTTP(&answer{ResponseWriter: w}, r)
	})
}

// answer knows whether an answer has begun, so that no other one follows. Answers have to call
// WriteHeader before they write, because one that only writes isn't noticed.
type answer struct {
	http.ResponseWriter
	begun bool
}

func (a *answer) WriteHeader(status int) {
	a.begun = a.begun || status >= http.StatusOK
	a.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController find the connection.
func (a *answer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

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
	if a, ok := w.(*answer); ok && a.begun {
		// Mostly the client has hung up.
		log.FromContext(r.Context()).WithName("api").Info("Could not finish an answer", "path", r.URL.Path, "requestId", audit.RequestOf(r.Context()).ID, "reason", err.Error())
		return
	}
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
	var unusable *signin.IDPTokenError
	switch {
	case errors.As(err, &missing):
		return &auth.Problem{Status: http.StatusNotFound, Code: auth.CodeAtelierNotFound, Detail: err.Error()}
	case errors.As(err, &wrong):
		return invalid(err.Error())
	case errors.Is(err, database.ErrUnavailable):
		return databaseAway
	case errors.Is(err, signin.ErrSession):
		return &auth.Problem{Status: http.StatusUnauthorized, Code: auth.CodeSignInRequired, Detail: "The session has ended"}
	case errors.Is(err, signin.ErrToken):
		return &auth.Problem{Status: http.StatusUnauthorized, Code: auth.CodeTokenInvalid, Detail: "The personal token was revoked or has expired"}
	case errors.As(err, &unusable):
		return &auth.Problem{Status: http.StatusUnauthorized, Code: auth.CodeIDPTokenInvalid, Detail: "The token of the identity provider can't be used any more"}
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
	known := make([]string, 0, len(features))
	for _, f := range features {
		known = append(known, f.name)
		if reason := f.missing(h); reason != "" {
			info.Missing = append(info.Missing, MissingFeature{Feature: f.name, Reason: reason})
		}
	}
	slices.Sort(known)
	info.Features = &known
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
	if i.SyncNeeded {
		out.SyncNeeded = new(true)
	}
	if i.User != nil {
		out.Subject.Email, out.Subject.Provider = optional(i.User.Email), &i.User.Provider
		out.Groups, out.GroupDetails = list(append([]string{}, i.User.Groups...)), new(groupDetails(i.User))
	}
	if i.NoAccess != "" {
		out.NoAccess = &NoAccess{Code: i.NoAccess, Message: noAccess[i.NoAccess]}
	}
	return out
}

var noAccess = map[string]string{
	signin.NoMatchingRule: "You are signed in, but no access rule is about you or one of your groups. Ask an admin of Sartor for one.",
	signin.NoGroups:       "You are signed in, but the identity provider sent no groups, and no access rule is about you. An admin has to change that.",
	signin.SyncNeeded: "You are signed in, but the database of Sartor was restored from a backup, so groups give no rights until the identity provider " +
		"sends their members again. An admin has to let it send everything.",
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
