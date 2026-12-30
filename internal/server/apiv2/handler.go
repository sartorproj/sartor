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
	"net/http"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/sartorproj/sartor/api/openapi"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

// answerTimeout leaves room below the server's write timeout of 15s, so that a
// timeout is still answered.
const answerTimeout = 12 * time.Second

// Options configure the API.
type Options struct {
	Service *service.Service
	// Cluster is the name of the cluster Sartor runs in.
	Cluster string
	// Database has the history. Nil means that there is none besides the
	// status of the Tailorings.
	Database *database.DB
	// Agents are the clusters with an agent, or nil if none can connect.
	Agents  *clusters.Store
	Version string
}

type handler struct {
	Options
	lists   tailoringCache
	listAge time.Duration
	history *history.Reader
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
		h.history = history.NewReader(o.Database)
	}
	return h
}

func (h *handler) routes() http.Handler {
	mux := http.NewServeMux()
	HandlerWithOptions(NewStrictHandlerWithOptions(h, []StrictMiddlewareFunc{checkParameters}, StrictHTTPServerOptions{
		RequestErrorHandlerFunc: badRequest, ResponseErrorHandlerFunc: failed,
	}), StdHTTPServerOptions{BaseURL: auth.PathV2, BaseRouter: mux, ErrorHandlerFunc: badRequest})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, route := mux.Handler(r); route == "" {
			noRoute(mux, w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), answerTimeout)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func noRoute(mux *http.ServeMux, w http.ResponseWriter, r *http.Request) {
	get := r.Clone(r.Context())
	get.Method = http.MethodGet
	if _, route := mux.Handler(get); route != "" {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodHead)
		auth.WriteProblem(w, auth.Problem{
			Status: http.StatusMethodNotAllowed, Code: auth.CodeMethodNotAllowed, Detail: "Only GET is allowed here",
		})
		return
	}
	auth.WriteProblem(w, *notFound("There is nothing at this path"))
}

func badRequest(w http.ResponseWriter, _ *http.Request, err error) {
	auth.WriteProblem(w, *cmp.Or(asProblem(err), invalid(err.Error())))
}

// failed answers with the error of an operation.
func failed(w http.ResponseWriter, r *http.Request, err error) {
	problem := asProblem(err)
	if problem == nil {
		problem = problemOf(r.Context(), err)
	}
	if problem.Status == http.StatusInternalServerError {
		log.FromContext(r.Context()).WithName("api").Error(err, "request failed", "path", r.URL.Path)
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
	switch {
	case errors.As(err, &missing):
		return &auth.Problem{Status: http.StatusNotFound, Code: auth.CodeAtelierNotFound, Detail: err.Error()}
	case errors.As(err, &wrong):
		return invalid(err.Error())
	case errors.Is(err, database.ErrUnavailable):
		return databaseAway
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
	caller := auth.CallerOf(ctx)
	info := GetServerInfo200JSONResponse{
		Version: h.Version, Cluster: h.Cluster, Database: h.databaseState(ctx), Missing: []MissingFeature{},
		Caller: Caller{Role: string(cmp.Or(caller.Role, apikey.Viewer)), Authenticated: caller.Authenticated},
	}
	if caller.Clusters != nil {
		info.Caller.Clusters = &caller.Clusters
	}
	if h.Database == nil {
		info.Missing = append(info.Missing,
			MissingFeature{Feature: "apiKeys", Reason: "API keys with a role and an expiry date need a PostgreSQL database"},
			MissingFeature{Feature: "longHistory", Reason: "Without a PostgreSQL database there is only as much history as the status of a Tailoring has room for"},
		)
	}
	if h.Agents == nil {
		info.Missing = append(info.Missing, MissingFeature{Feature: "agents", Reason: "Agents in other clusters can't connect, because the server has no certificate authority for them"})
	}
	if _, err := h.Service.Discovery(); err != nil {
		info.Missing = append(info.Missing, MissingFeature{Feature: "discovery", Reason: "Workloads without a Tailoring aren't looked for: " + err.Error()})
	}
	return info, nil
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
