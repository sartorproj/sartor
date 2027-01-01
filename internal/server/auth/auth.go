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

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/signin"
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
	// None is the role of somebody who signed in and has no rights.
	None access.Role = "none"
)

// PathLogin, PathCallback and PathSAML are below PathV2, with the id of an identity provider behind them.
const (
	PathLogin    = PathV2 + "/auth/login/"
	PathCallback = PathV2 + "/auth/callback/"
	PathSAML     = PathV2 + "/saml/"
)

// public are the paths for who hasn't signed in yet.
var public = []string{PathV2 + "/auth/session", PathV2 + "/auth/logout", PathV2 + "/auth/recovery"}

func isPublic(path string) bool {
	if slices.Contains(public, path) {
		return true
	}
	for _, prefix := range []string{PathLogin, PathCallback} {
		if id, ok := strings.CutPrefix(path, prefix); ok {
			return id != "" && id != "." && id != ".." && !strings.Contains(id, "/")
		}
	}
	_, saml := samlRoute(path)
	return saml
}

// samlRoute splits a path below PathSAML into the provider and acs or metadata.
func samlRoute(path string) (kind string, ok bool) {
	rest, found := strings.CutPrefix(path, PathSAML)
	if !found {
		return "", false
	}
	id, kind, found := strings.Cut(rest, "/")
	if !found || id == "" || id == "." || id == ".." || (kind != "acs" && kind != "metadata") {
		return "", false
	}
	return kind, true
}

// isSAMLACS tells whether path is where a SAML identity provider sends its answer.
func isSAMLACS(path string) bool {
	kind, ok := samlRoute(path)
	return ok && kind == "acs"
}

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
	// SignIn is nil when people can't sign in. If they can, every request needs a key, a
	// session or a personal token.
	SignIn *signin.Service
	// Origins are the addresses, or "*" for all, whose pages can send an API key when people can sign in.
	Origins []string
	// ByCluster is a path besides PathV2 that keys for some clusters or namespaces can
	// use, because its handler checks where everything is. It can be empty.
	ByCluster string
	// Refused is called when somebody with a key lacks the right to change something, with
	// the name of the operation. It can be nil. PathV2 does the same itself.
	Refused func(ctx context.Context, operation string)
}

// Caller is who sent a request.
type Caller struct {
	// Grants add up.
	Grants []access.Grant
	// Authenticated is false when no request needs a key, and for who isn't signed in yet.
	Authenticated bool
	// Actor is the caller as the audit log names it.
	Actor actor.Actor
	// Identity is nil for everybody without a session or a personal token.
	Identity *signin.Identity
	// CreatedBy is who created the API key of the caller. It is empty for everybody else, and for
	// the keys of the Secret. Its ID is that of a person only when a person created the key.
	CreatedBy actor.Actor
}

// CredentialAPIKey is the Credential of an API key. The others are in the package signin.
const CredentialAPIKey = "apiKey"

// Credential returns what the caller has shown: a session, a personal token, the recovery key or
// an API key. It is empty for who has shown nothing.
func (c Caller) Credential() string {
	switch {
	case c.Identity != nil:
		return c.Identity.Credential
	case c.Authenticated:
		return CredentialAPIKey
	}
	return ""
}

type callerKey struct{}

// CallerOf returns who sent the request of ctx. Without Middleware nobody
// has asked, so it is somebody who can only read.
func CallerOf(ctx context.Context) Caller {
	if c, ok := ctx.Value(callerKey{}).(Caller); ok {
		return c
	}
	return Caller{Grants: anywhere(access.Viewer)}
}

// WithCaller returns ctx for a request that c has sent.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return actor.Into(context.WithValue(ctx, callerKey{}, c), c.Actor)
}

func anywhere(role access.Role) []access.Grant { return []access.Grant{{Role: role}} }

// Object is what a caller does something with.
type Object struct {
	// Cluster is empty for what isn't in a single one.
	Cluster string
	// Namespace is empty for a whole cluster.
	Namespace string
}

// Scope returns where the caller may do this. Everything that depends on who asks is
// decided here.
func (c Caller) Scope(a access.Action) access.Scope {
	var scope access.Scope
	if a == access.Administer && !c.Authenticated {
		return scope
	}
	for _, g := range c.Grants {
		scope = scope.Or(g.Scope(a))
	}
	return scope
}

// Role returns the strongest role that the caller has anywhere, or None.
func (c Caller) Role() access.Role {
	role := None
	for _, g := range c.Grants {
		if slices.Index(access.Roles, g.Role) > slices.Index(access.Roles, role) {
			role = g.Role
		}
	}
	return role
}

// May tells whether the caller may do this.
func (c Caller) May(a access.Action, o Object) bool {
	return c.Scope(a).Includes(o.Cluster, o.Namespace)
}

// refusal is why a request is refused.
type refusal struct {
	status int
	// code is for v2, message for all.
	code, message string
}

// Middleware refuses requests without an API key, a session or a personal token, if keys needs
// one, and those that need a role the caller doesn't have.
func Middleware(keys Keys, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip auth for health endpoints
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || toReceiver(r) {
			next.ServeHTTP(w, r)
			return
		}
		c, refused := keys.admit(r)
		again := func() (Caller, error) {
			c, refused := keys.admit(r)
			if refused != nil {
				return Caller{}, errors.New(refused.message)
			}
			return c, nil
		}
		c.Actor.Origin = originOf(r)
		if c.fromBrowser() {
			c.Actor.Origin = actor.OriginUI
		}
		if c.fromBrowser() || isPublic(r.URL.Path) {
			// Nothing between the server and the browser may keep it for somebody else.
			w.Header().Set("Cache-Control", "no-store")
		}
		if refused != nil && refused.code == CodeForbidden && !access.Reading(r.Method) && keys.Refused != nil {
			keys.Refused(WithCaller(r.Context(), c), r.Method+" "+operationV1(r.URL.Path))
		}
		if refused != nil && refused.status == http.StatusUnauthorized && !isV1(r) {
			keys.challenge(w, r, refused)
		}
		switch {
		case refused == nil:
			ctx := context.WithValue(WithCaller(r.Context(), c), againKey{}, again)
			if c.Identity != nil {
				// It can end while the request is served.
				ctx = database.WithCheck(ctx, keys.SignIn.Check(c.Identity))
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		case isV2(r):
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

// operationV1 returns the path without the names in it, which anybody can choose.
func operationV1(path string) string {
	for _, route := range access.V1 {
		if path == route || strings.HasSuffix(route, "/") && strings.HasPrefix(path, route) {
			for _, verb := range []string{"/sync", "/refresh"} {
				if strings.HasSuffix(path, verb) {
					return route + verb[1:]
				}
			}
			return route
		}
	}
	return "other"
}

func originOf(r *http.Request) string {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return actor.OriginAPI
	}
	return actor.OriginMCP
}

// fromBrowser tells whether the caller has a session.
func (c Caller) fromBrowser() bool {
	return c.Identity != nil && c.Identity.FromBrowser()
}

// challenge says how to authenticate. A client of MCP finds the way to sign in with it.
func (k Keys) challenge(w http.ResponseWriter, r *http.Request, refused *refusal) {
	text := `Bearer realm="sartor"`
	if k.SignIn != nil && k.SignIn.Challenge() != "" {
		if refused.code == CodeIDPTokenInvalid {
			text += `, error="invalid_token"`
		}
		text += ", " + k.SignIn.Challenge()
	} else if !isV2(r) {
		return
	}
	w.Header().Set("WWW-Authenticate", text)
}

type againKey struct{}

// Again finds out once more who sent the request of ctx, for one that takes long. It returns an error
// if the caller couldn't send it any more.
func Again(ctx context.Context) (Caller, error) {
	if again, ok := ctx.Value(againKey{}).(func() (Caller, error)); ok {
		return again()
	}
	return CallerOf(ctx), nil
}

func isV1(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/api/") && !isV2(r) }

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
			limit, err := access.ParseRole(strings.TrimSpace(value))
			if err != nil {
				return c, &refusal{http.StatusBadRequest, CodeInvalidParameter, maxRoleHeader + ": " + err.Error()}
			}
			for i := range c.Grants {
				c.Grants[i].Role = c.Grants[i].Role.Capped(limit)
			}
		}
	}
	if !isV2(r) && c.Role() == None {
		return c, &refusal{http.StatusForbidden, CodeForbidden, "You have no rights yet. An admin of Sartor can give you some"}
	}
	// Other paths know nothing of clusters and namespaces.
	limited := !isV2(r) && (k.ByCluster == "" || r.URL.Path != k.ByCluster)
	if can := c.Scope(access.Read); limited && !can.All() {
		some := "clusters"
		if !can.Whole() {
			some = "namespaces"
		}
		return c, &refusal{http.StatusForbidden, CodeForbidden, "You have access only to some " + some + ", which can only be used with " + PathV2}
	}
	if isV2(r) {
		// Its handler knows what each operation needs, and records who is refused.
		return c, nil
	}
	needed := actionOf(r)
	switch can := c.Scope(needed); {
	case !can.Nowhere() && limited && !can.All():
		return c, &refusal{http.StatusForbidden, CodeForbidden, "This needs the role " + string(access.For(needed)) + " for all clusters"}
	case can.Nowhere():
		return c, &refusal{http.StatusForbidden, CodeForbidden, "This needs the role " + string(access.For(needed)) + ", not only " + string(c.Role())}
	}
	return c, nil
}

// actionOf is what a request does at least. Its handler knows the object. MCP
// sends everything with POST and offers only the tools that the caller can use.
func actionOf(r *http.Request) access.Action {
	if access.Reading(r.Method) || !strings.HasPrefix(r.URL.Path, "/api/") {
		return access.Read
	}
	return access.Write
}

// identify finds out who sent the request.
func (k Keys) identify(r *http.Request) (Caller, *refusal) {
	var c Caller
	var refused *refusal
	if k.SignIn != nil {
		c, refused = k.signedIn(r)
	} else {
		c, refused = k.withKey(r)
	}
	if refused != nil && refused.status == http.StatusUnauthorized && isPublic(r.URL.Path) {
		return Caller{Actor: actor.Actor{Kind: actor.System, Name: "anonymous"}}, nil
	}
	return c, refused
}

// signedIn finds out who sent a request to a server where people can sign in.
func (k Keys) signedIn(r *http.Request) (Caller, *refusal) {
	sessions := k.SignIn.SessionCookies(r)
	others := len(r.Header.Values("X-API-Key")) + len(r.Header.Values("Authorization")) + len(r.URL.Query()[keyQueryParam])
	bearer := bearerToken(r.Header.Get("Authorization"))
	if !isV2(r) && others == 0 {
		// A browser sends cookies on its own, also for pages of others, and nothing in MCP
		// protects against those. The API v1 doesn't know people.
		sessions = nil
	}
	switch {
	// The answer of a SAML identity provider comes from another address by design.
	case (len(sessions) > 0 || isV2(r) && isPublic(r.URL.Path)) && !access.Reading(r.Method) && !k.sameOrigin(r) && !isSAMLACS(r.URL.Path):
		return Caller{}, &refusal{http.StatusForbidden, CodeCrossOrigin, "Only a page of " + k.SignIn.PublicURL() + " can do this"}
	case len(sessions)+others > 1:
		return Caller{}, &refusal{http.StatusBadRequest, CodeSeveralCredentials,
			"The request has several credentials. Send only one of a session, a personal token and an API key"}
	case len(sessions) == 1:
		i, err := k.SignIn.Session(r.Context(), sessions[0])
		return identified(i, err, CodeSignInRequired)
	case others == 0 && strings.HasPrefix(r.URL.Path, "/api/") && !isV2(r):
		return Caller{}, &refusal{http.StatusUnauthorized, CodeKeyRequired, "API key required"}
	case others == 0:
		return Caller{}, &refusal{http.StatusUnauthorized, CodeSignInRequired, "Sign in, or send a personal token or an API key"}
	case signin.Issued(r.Header.Get("X-API-Key")), signin.Issued(r.URL.Query().Get(keyQueryParam)):
		return Caller{}, &refusal{http.StatusUnauthorized, CodeTokenInvalid, "Send a personal token only as Authorization: Bearer"}
	case signin.Issued(bearer) && strings.HasPrefix(r.URL.Path, "/api/") && !isV2(r):
		return Caller{}, &refusal{http.StatusForbidden, CodeForbidden, "Personal tokens can only be used with " + PathV2 + " and MCP"}
	case signin.Issued(bearer):
		i, err := k.SignIn.PersonalToken(r.Context(), bearer)
		return identified(i, err, CodeTokenInvalid)
	case !k.Secret[bearer] && k.SignIn.TakesIDPToken(bearer) && strings.HasPrefix(r.URL.Path, "/api/") && !isV2(r):
		return Caller{}, &refusal{http.StatusForbidden, CodeForbidden, "Tokens of an identity provider can only be used with " + PathV2 + " and MCP"}
	case !k.Secret[bearer] && k.SignIn.TakesIDPToken(bearer):
		i, err := k.SignIn.IDPToken(r.Context(), bearer)
		return identified(i, err, CodeIDPTokenInvalid)
	case len(r.Header.Values("Sec-Fetch-Site")) > 0 && !k.withOwnKey(r):
		// Pages of Sartor send no key, so a proxy adds one, with which everybody would be the same.
		return Caller{}, &refusal{http.StatusForbidden, CodeForbidden,
			"A proxy adds an API key to the requests of browsers. Remove it from the proxy, because people sign in here"}
	}
	k.Required = true
	return k.withKey(r)
}

// withOwnKey tells whether the page of a browser can have an API key of its own.
func (k Keys) withOwnKey(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return !k.sameOrigin(r) && origin != "" && slices.ContainsFunc(k.Origins, func(allowed string) bool {
		return allowed == "*" || strings.TrimSuffix(allowed, "/") == origin
	})
}

// sameOrigin tells whether a page of Sartor sends the request. Each browser says that in one of
// these headers, and only browsers send the cookie.
func (k Keys) sameOrigin(r *http.Request) bool {
	if from := r.Header.Values("Sec-Fetch-Site"); len(from) > 0 {
		return len(from) == 1 && from[0] == "same-origin"
	}
	from := r.Header.Values("Origin")
	return len(from) == 1 && from[0] == k.SignIn.PublicURL()
}

func identified(i *signin.Identity, err error, code string) (Caller, *refusal) {
	var unusable *signin.IDPTokenError
	switch {
	case errors.Is(err, signin.ErrIDPAway):
		return Caller{}, &refusal{http.StatusServiceUnavailable, CodeProviderUnavailable, "The identity provider doesn't answer, so its tokens can't be checked at the moment"}
	case errors.As(err, &unusable), errors.Is(err, signin.ErrSession), errors.Is(err, signin.ErrToken), errors.Is(err, signin.ErrAbsent):
		message := err.Error()
		return Caller{}, &refusal{http.StatusUnauthorized, code, strings.ToUpper(message[:1]) + message[1:]}
	case err != nil:
		return Caller{}, databaseAway
	}
	return Caller{Grants: i.Grants, Authenticated: true, Actor: i.Actor(), Identity: i}, nil
}

// withKey finds out who sent a request with an API key, or without one if that is enough.
func (k Keys) withKey(r *http.Request) (Caller, *refusal) {
	anyone := Caller{Grants: anywhere(access.Admin), Actor: actor.Actor{Kind: actor.System, Name: "anonymous"}}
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
		return Caller{Grants: anywhere(access.Admin), Authenticated: true, Actor: actor.Actor{Kind: actor.APIKey, Name: "API key of the Secret"}}, nil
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
		Grants: found.Grants(), Authenticated: true,
		Actor:     actor.Actor{Kind: actor.APIKey, ID: found.ID, Name: found.Name, CredentialID: found.ID},
		CreatedBy: found.CreatedBy,
	}, nil
}

var databaseAway = &refusal{http.StatusServiceUnavailable, CodeDatabaseUnavailable,
	"Nobody can be recognized at the moment, because the database is not available"}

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
