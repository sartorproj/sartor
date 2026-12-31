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

// Package auth finds out who sends a request and what they may do. It also has
// the errors of the API v2, which it answers with itself.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
)

const (
	// PathV2 is where the API v2 is.
	PathV2 = "/api/v2"
	// maxRoleHeader is set by a proxy that adds its own API key to the
	// requests of others, so that they can't do everything the key can.
	maxRoleHeader = "X-Sartor-Max-Role"
	// PathReceivers is where services send alerts, followed by the name of one. They
	// have no API key: the handler checks what they sign or send themselves with.
	PathReceivers = PathV2 + "/alert-receivers/"
	keyQueryParam = "api_key"
)

// Keys says which API keys are valid. The zero value means that no request
// needs one.
type Keys struct {
	// Secret are the keys in the API key Secret. They can do everything and
	// don't expire. If there is one, every request needs a key.
	Secret map[string]bool
	// Database are the keys in the database, or nil without one. As soon
	// as there is one, every request needs a key, also when none of them can be
	// used any more.
	Database *apikey.Store
	// Required means that every request needs a key, even if there is none.
	Required bool
	// ByCluster is a path besides PathV2 that keys for some clusters can use,
	// because its handler checks the cluster of everything. It can be empty.
	ByCluster string
}

// Caller is who sent a request.
type Caller struct {
	Role apikey.Role
	// Clusters are the only ones the caller may see, or nil for all.
	Clusters []string
	// Authenticated is false when no request needs a key.
	Authenticated bool
	// Actor is the caller as the audit log names it.
	Actor actor.Actor
}

type callerKey struct{}

// CallerOf returns who sent the request of ctx. Without Middleware nobody
// has asked, so it is somebody who can only read.
func CallerOf(ctx context.Context) Caller {
	if c, ok := ctx.Value(callerKey{}).(Caller); ok {
		return c
	}
	return Caller{Role: apikey.Viewer}
}

// Action is something a caller can do.
type Action string

// What callers can do.
const (
	Read  Action = "read"
	Write Action = "write"
	// Administer is to see and change what is about Sartor itself, such as who
	// did what and where it is sent. It always needs an API key.
	Administer Action = "administer"
)

func (a Action) role() apikey.Role {
	switch a {
	case Read:
		return apikey.Viewer
	case Write:
		return apikey.Operator
	}
	return apikey.Admin
}

// Object is what a caller does something with.
type Object struct {
	// Cluster is empty for what isn't in a single one.
	Cluster string
	// Namespace is that of a workload. No key is limited to namespaces yet.
	Namespace string
}

// May tells whether the caller may do this. Everything that depends on who
// asks is decided here.
func (c Caller) May(a Action, o Object) bool {
	if a == Administer && !c.Authenticated {
		return false
	}
	return c.Role.Includes(a.role()) && (c.Clusters == nil || slices.Contains(c.Clusters, o.Cluster))
}

// MayInSome tells whether the caller may do this in at least one cluster.
func (c Caller) MayInSome(a Action) bool {
	return c.May(a, Object{}) || slices.ContainsFunc(c.Clusters, func(name string) bool { return c.May(a, Object{Cluster: name}) })
}

// refusal is why a request is refused.
type refusal struct {
	status int
	// code is for v2, message for all.
	code, message string
}

// Middleware refuses requests without an API key, if keys needs one, and
// those that need a role the key doesn't have.
func Middleware(keys Keys, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip auth for health endpoints
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || toReceiver(r) {
			next.ServeHTTP(w, r)
			return
		}
		c, refused := keys.admit(r)
		switch {
		case refused == nil:
			c.Actor.Origin = originOf(r)
			next.ServeHTTP(w, r.WithContext(actor.Into(context.WithValue(r.Context(), callerKey{}, c), c.Actor)))
		case isV2(r):
			if refused.status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", `Bearer realm="sartor"`)
			}
			WriteProblem(w, Problem{Status: refused.status, Code: refused.code, Detail: refused.message})
		default:
			status := refused.status
			if refused.code == CodeKeyInvalid {
				status = http.StatusForbidden // v1 has always answered this
			}
			writeV1Error(w, status, refused.message)
		}
	})
}

// toReceiver is exact about the path, so that nothing else can be reached this way.
func toReceiver(r *http.Request) bool {
	name, ok := strings.CutPrefix(r.URL.Path, PathReceivers)
	return ok && r.Method == http.MethodPost && r.URL.RawPath == "" && receiverRE.MatchString(name)
}

var receiverRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func originOf(r *http.Request) string {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return actor.OriginAPI
	}
	return actor.OriginMCP
}

func isV2(r *http.Request) bool {
	return r.URL.Path == PathV2 || strings.HasPrefix(r.URL.Path, PathV2+"/")
}

func (k Keys) admit(r *http.Request) (Caller, *refusal) {
	c, refused := k.identify(r)
	if refused != nil {
		return c, refused
	}
	for _, header := range r.Header.Values(maxRoleHeader) {
		for value := range strings.SplitSeq(header, ",") {
			limit, err := apikey.ParseRole(strings.TrimSpace(value))
			if err != nil {
				return c, &refusal{http.StatusBadRequest, CodeInvalidParameter, maxRoleHeader + ": " + err.Error()}
			}
			c.Role = c.Role.Weaker(limit)
		}
	}
	if c.Clusters != nil && !isV2(r) && (k.ByCluster == "" || r.URL.Path != k.ByCluster) {
		return c, &refusal{http.StatusForbidden, CodeForbidden,
			"This API key is limited to some clusters and can only be used with " + PathV2}
	}
	if needed := actionOf(r).role(); !c.Role.Includes(needed) {
		return c, &refusal{http.StatusForbidden, CodeForbidden, "This needs the role " + string(needed) + ", not only " + string(c.Role)}
	}
	return c, nil
}

// actionOf is what a request does at least. Its handler knows the object. MCP
// sends everything with POST and offers only the tools that the caller can use.
func actionOf(r *http.Request) Action {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return Read
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return Write
	}
	return Read
}

// identify finds out who sent the request.
func (k Keys) identify(r *http.Request) (Caller, *refusal) {
	anyone := Caller{Role: apikey.Admin, Actor: actor.Actor{Kind: actor.System, Name: "anonymous"}}
	key := r.Header.Get("X-API-Key")
	if key == "" {
		key = bearerToken(r.Header.Get("Authorization"))
	}
	inURL := false
	if key == "" {
		key = r.URL.Query().Get(keyQueryParam)
		inURL = key != ""
	}
	if inURL && isV2(r) {
		return Caller{}, &refusal{http.StatusUnauthorized, CodeKeyRequired,
			"Send the API key in the header Authorization or X-API-Key, not in the URL, where it ends up in logs"}
	}

	if len(k.Secret) == 0 && !k.Required {
		if k.Database == nil {
			return anyone, nil
		}
		switch needed, err := k.Database.Any(r.Context()); {
		case err != nil:
			return Caller{}, databaseAway
		case !needed:
			return anyone, nil
		}
	}
	switch {
	case key == "":
		return Caller{}, &refusal{http.StatusUnauthorized, CodeKeyRequired, "API key required"}
	case k.Secret[key]:
		return Caller{Role: apikey.Admin, Authenticated: true, Actor: actor.Actor{Kind: actor.APIKey, Name: "API key of the Secret"}}, nil
	case k.Database == nil || !apikey.Issued(key):
		return Caller{}, &refusal{http.StatusUnauthorized, CodeKeyInvalid, "Invalid API key"}
	case inURL:
		return Caller{}, &refusal{http.StatusUnauthorized, CodeKeyInvalid, "This API key can't be sent in the URL"}
	}
	found, err := k.Database.Check(r.Context(), key)
	switch {
	case errors.Is(err, apikey.ErrUnknown):
		return Caller{}, &refusal{http.StatusUnauthorized, CodeKeyInvalid, "Invalid API key"}
	case errors.Is(err, apikey.ErrExpired):
		return Caller{}, &refusal{http.StatusUnauthorized, CodeKeyInvalid, "The API key has expired"}
	case errors.Is(err, apikey.ErrRevoked):
		return Caller{}, &refusal{http.StatusUnauthorized, CodeKeyInvalid, "The API key was revoked"}
	case err != nil:
		return Caller{}, databaseAway
	}
	return Caller{
		Role: found.Role, Clusters: found.Clusters, Authenticated: true,
		Actor: actor.Actor{Kind: actor.APIKey, ID: found.ID, Name: found.Name, CredentialID: found.ID},
	}, nil
}

var databaseAway = &refusal{http.StatusServiceUnavailable, CodeDatabaseUnavailable,
	"API keys can't be checked at the moment, because the database is not available"}

// writeV1Error writes an error as the API v1 does.
func writeV1Error(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
	}{Error: message})
}

// bearerToken returns the token of an "Authorization: Bearer <token>" header
// value, or "" for any other value.
func bearerToken(header string) string {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}
