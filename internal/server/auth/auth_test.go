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

package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

const v1Path, v2Path = "/api/v1/tailorings", "/api/v2/server-info"

// seen answers with who the middleware says is asking.
var seen = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	c := CallerOf(r.Context())
	var clusters []string
	for _, g := range c.Grants {
		clusters = append(clusters, g.Clusters...)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"role": c.Role(), "clusters": clusters, "authenticated": c.Authenticated})
})

func ask(t *testing.T, h http.Handler, method, target string, headers ...string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	if isV2(r) && w.Code >= 400 {
		assert.Equal(t, "application/problem+json", w.Header().Get("Content-Type"))
		assert.InDelta(t, w.Code, body["status"], 0)
	}
	return w.Code, body
}

func newKey(t *testing.T, keys *apikey.Store, role access.Role, clusters ...string) (token, id string) {
	t.Helper()
	token, key, err := keys.Create(t.Context(), apikey.Key{Name: "test", Role: role, Clusters: clusters, CreatedBy: actor.Actor{Kind: actor.System}}, time.Hour)
	require.NoError(t, err)
	return token, key.ID
}

func TestMiddleware_NoKeys(t *testing.T) {
	for name, keys := range map[string]Keys{
		"no database": {},
		"database":    {Database: apikey.NewStore(databasetest.New(t))},
	} {
		for _, path := range []string{v1Path, v2Path, "/mcp"} {
			status, body := ask(t, Middleware(keys, seen), http.MethodPost, path, "X-API-Key", "something")
			assert.Equal(t, http.StatusOK, status, name)
			assert.Equal(t, map[string]any{"role": "admin", "clusters": nil, "authenticated": false}, body, name)
		}
	}
}

func TestMiddleware_FirstDatabaseKeyTurnsAuthenticationOn(t *testing.T) {
	db := databasetest.New(t)
	keys := apikey.NewStore(db)
	h := Middleware(Keys{Database: keys}, seen)
	status, _ := ask(t, h, http.MethodGet, v1Path)
	require.Equal(t, http.StatusOK, status)

	// Made by somebody else, for example with the keys command.
	token, id := newKey(t, apikey.NewStore(db), access.Viewer)
	status, body := ask(t, h, http.MethodGet, v1Path)
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Equal(t, map[string]any{"success": false, "error": "API key required"}, body)
	status, _ = ask(t, h, http.MethodGet, v1Path, "Authorization", "Bearer "+token)
	assert.Equal(t, http.StatusOK, status)

	require.NoError(t, keys.Revoke(t.Context(), id, actor.Actor{Kind: actor.System}))
	status, _ = ask(t, h, http.MethodGet, v1Path)
	assert.Equal(t, http.StatusUnauthorized, status, "without a usable key, nobody gets in")
}

func TestMiddleware_KeysThatDoNotWork(t *testing.T) {
	db := databasetest.New(t)
	keys := apikey.NewStore(db)
	revoked, id := newKey(t, keys, access.Admin)
	require.NoError(t, keys.RevokeAnyway(t.Context(), id, actor.Actor{Kind: actor.System}))
	expired, id := newKey(t, keys, access.Admin)
	_, err := db.Exec(t.Context(), "UPDATE api_keys SET expires_at = now() WHERE id = $1", id)
	require.NoError(t, err)
	valid, _ := newKey(t, keys, access.Admin)
	h := Middleware(Keys{Secret: map[string]bool{"secret": true}, Database: keys}, seen)

	for name, test := range map[string]struct {
		query, key string
		v1         int
		message    string
		code       string
	}{
		"none":            {"", "", http.StatusUnauthorized, "API key required", CodeKeyRequired},
		"other":           {"", "other", http.StatusForbidden, "Invalid API key", CodeKeyInvalid},
		"unknown":         {"", valid[:len(valid)-20] + revoked[len(revoked)-20:], http.StatusForbidden, "Invalid API key", CodeKeyInvalid},
		"revoked":         {"", revoked, http.StatusForbidden, "The API key was revoked", CodeKeyInvalid},
		"expired":         {"", expired, http.StatusForbidden, "The API key has expired", CodeKeyInvalid},
		"database in URL": {"?api_key=" + valid, "", http.StatusForbidden, "This API key can't be sent in the URL", CodeKeyRequired},
	} {
		status, body := ask(t, h, http.MethodGet, v1Path+test.query, "X-API-Key", test.key)
		assert.Equal(t, test.v1, status, name)
		assert.Equal(t, test.message, body["error"], name)
		status, body = ask(t, h, http.MethodGet, v2Path+test.query, "X-API-Key", test.key)
		assert.Equal(t, http.StatusUnauthorized, status, name)
		assert.Equal(t, test.code, body["code"], name)
		assert.NotContains(t, body["detail"], valid)
	}

	status, _ := ask(t, h, http.MethodGet, v1Path+"?api_key=secret")
	assert.Equal(t, http.StatusOK, status, "as before")
	status, body := ask(t, h, http.MethodGet, v2Path+"?api_key=secret")
	assert.Equal(t, http.StatusUnauthorized, status)
	assert.Contains(t, body["detail"], "not in the URL")
}

func TestMiddleware_Roles(t *testing.T) {
	keys := apikey.NewStore(databasetest.New(t))
	viewer, _ := newKey(t, keys, access.Viewer)
	operator, _ := newKey(t, keys, access.Operator)
	admin, _ := newKey(t, keys, access.Admin)
	limited, _ := newKey(t, keys, access.Admin, "a")
	h := Middleware(Keys{Secret: map[string]bool{"secret": true}, Database: keys}, seen)
	const sync = "/api/v1/argocd/apps/ns/name/sync"

	for _, test := range []struct {
		name, method, path, key string
		max                     []string
		want                    int
		role                    string
	}{
		{"viewer reads", http.MethodGet, v1Path, viewer, nil, http.StatusOK, "viewer"},
		{"viewer reads v2", http.MethodGet, v2Path, viewer, nil, http.StatusOK, "viewer"},
		{"viewer uses MCP", http.MethodPost, "/mcp", viewer, nil, http.StatusOK, "viewer"},
		{"viewer syncs", http.MethodPost, sync, viewer, nil, http.StatusForbidden, ""},
		{"viewer writes v2, which its handler refuses", http.MethodPut, v2Path, viewer, nil, http.StatusOK, "viewer"},
		{"operator syncs", http.MethodPost, sync, operator, nil, http.StatusOK, "operator"},
		{"admin syncs", http.MethodPost, sync, admin, nil, http.StatusOK, "admin"},
		{"Secret key syncs", http.MethodPost, sync, "secret", nil, http.StatusOK, "admin"},

		{"lowered", http.MethodGet, v1Path, "secret", []string{"viewer"}, http.StatusOK, "viewer"},
		{"lowered, syncs", http.MethodPost, sync, "secret", []string{"viewer"}, http.StatusForbidden, ""},
		{"never raised", http.MethodPost, sync, viewer, []string{"admin"}, http.StatusForbidden, ""},
		{"lowest counts", http.MethodGet, v2Path, "secret", []string{"admin", "operator, viewer"}, http.StatusOK, "viewer"},
		{"invalid", http.MethodGet, v2Path, "secret", []string{"nobody"}, http.StatusBadRequest, ""},
		{"empty", http.MethodGet, v1Path, "secret", []string{""}, http.StatusBadRequest, ""},

		{"limited to a cluster", http.MethodGet, v2Path, limited, nil, http.StatusOK, "admin"},
		{"limited, v1", http.MethodGet, v1Path, limited, nil, http.StatusForbidden, ""},
		{"limited, MCP", http.MethodPost, "/mcp", limited, nil, http.StatusForbidden, ""},
		{"limited, looks like v2", http.MethodGet, "/api/v2x", limited, nil, http.StatusForbidden, ""},
	} {
		headers := append(make([]string, 0, 2+2*len(test.max)), "X-API-Key", test.key)
		for _, limit := range test.max {
			headers = append(headers, maxRoleHeader, limit)
		}
		status, body := ask(t, h, test.method, test.path, headers...)
		assert.Equal(t, test.want, status, test.name)
		if test.role != "" {
			assert.Equal(t, test.role, body["role"], test.name)
		}
	}
	byCluster := Middleware(Keys{Database: keys, ByCluster: "/mcp"}, seen)
	for path, want := range map[string]int{"/mcp": http.StatusOK, "/mcp/x": http.StatusForbidden, v1Path: http.StatusForbidden} {
		status, _ := ask(t, byCluster, http.MethodPost, path, "X-API-Key", limited)
		assert.Equal(t, want, status, path)
	}
	// A proxy can also limit those who need no key.
	status, _ := ask(t, Middleware(Keys{}, seen), http.MethodPost, sync, maxRoleHeader, "viewer")
	assert.Equal(t, http.StatusForbidden, status)
}

func TestMiddleware_DatabaseAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db := databasetest.Connect(t, proxy.URL)
	token, _ := newKey(t, apikey.NewStore(db), access.Viewer)
	proxy.Cut()

	withSecret := Middleware(Keys{Secret: map[string]bool{"secret": true}, Database: apikey.NewStore(db)}, seen)
	for key, want := range map[string]int{
		"secret": http.StatusOK, "other": http.StatusForbidden, "": http.StatusUnauthorized, token: http.StatusServiceUnavailable,
	} {
		status, _ := ask(t, withSecret, http.MethodGet, v1Path, "X-API-Key", key)
		assert.Equal(t, want, status, key)
	}
	// Nobody knows whether requests need a key.
	onlyDatabase := Middleware(Keys{Database: apikey.NewStore(db)}, seen)
	status, body := ask(t, onlyDatabase, http.MethodGet, v2Path)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, CodeDatabaseUnavailable, body["code"])
	neverReady, err := database.Open("postgres://127.0.0.1:1/none")
	require.NoError(t, err)
	defer neverReady.Close()
	status, _ = ask(t, Middleware(Keys{Database: apikey.NewStore(neverReady)}, seen), http.MethodGet, v1Path)
	assert.Equal(t, http.StatusServiceUnavailable, status)

	proxy.Restore()
	status, _ = ask(t, onlyDatabase, http.MethodGet, v2Path, "X-API-Key", token)
	assert.Equal(t, http.StatusOK, status)
}

func TestBearerToken(t *testing.T) {
	tests := map[string]string{
		"Bearer secret":   "secret",
		"bearer secret":   "secret",
		"Bearer  secret ": "secret",
		"Basic secret":    "",
		"Bearer":          "",
		"":                "",
		"secret":          "",
	}
	for header, want := range tests {
		assert.Equal(t, want, bearerToken(header), header)
	}
}

func TestCaller_May(t *testing.T) {
	in := func(cluster string) Object { return Object{Cluster: cluster} }
	everywhere, limited := Caller{Grants: anywhere(access.Viewer)}, Caller{Grants: []access.Grant{{Role: access.Operator, Clusters: []string{"a"}}}}
	assert.True(t, everywhere.May(access.Read, in("a")))
	assert.True(t, everywhere.May(access.Read, Object{}))
	assert.False(t, everywhere.May(access.Write, in("a")))
	assert.True(t, limited.May(access.Write, in("a")))
	assert.False(t, limited.May(access.Read, in("b")))
	assert.False(t, limited.May(access.Read, Object{}), "it isn't only about its clusters")
	assert.False(t, Caller{Grants: []access.Grant{{Role: access.Admin, Clusters: []string{}}}}.May(access.Read, in("a")))

	assert.False(t, everywhere.Scope(access.Read).Nowhere())
	assert.True(t, everywhere.Scope(access.Write).Nowhere())
	assert.False(t, limited.Scope(access.Write).Nowhere())
	assert.True(t, limited.Scope(access.Administer).Nowhere())
	assert.True(t, Caller{Grants: []access.Grant{{Role: access.Admin, Clusters: []string{}}}}.Scope(access.Read).Nowhere())
	assert.False(t, Caller{}.May(access.Read, in("a")))
	assert.False(t, Caller{Grants: anywhere(access.Admin)}.May(access.Administer, in("a")), "it needs a key")
	assert.True(t, Caller{Grants: anywhere(access.Admin), Authenticated: true}.May(access.Administer, Object{}))
	assert.False(t, Caller{Grants: anywhere(access.Operator), Authenticated: true}.May(access.Administer, in("a")))

	both := Caller{Grants: append(anywhere(access.Viewer), access.Grant{Role: access.Operator, Clusters: []string{"prod-*"}, Namespaces: []string{"shop"}}), Authenticated: true}
	assert.True(t, both.May(access.Read, Object{}), "grants add up")
	assert.True(t, both.May(access.Write, Object{Cluster: "prod-1", Namespace: "shop"}))
	assert.False(t, both.May(access.Write, Object{Cluster: "prod-1", Namespace: "pay"}))
	assert.False(t, both.May(access.Write, in("prod-1")))
	assert.Equal(t, access.Operator, both.Role())
}

func TestMiddleware_Actor(t *testing.T) {
	keys := apikey.NewStore(databasetest.New(t))
	token, id := newKey(t, keys, access.Admin)
	var got actor.Actor
	var caller Caller
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got, caller = actor.From(r.Context()), CallerOf(r.Context())
	})
	h := Middleware(Keys{Secret: map[string]bool{"secret": true}, Database: keys}, next)
	send := func(h http.Handler, path, key string) actor.Actor {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-API-Key", key)
		h.ServeHTTP(httptest.NewRecorder(), r)
		return got
	}
	found, err := keys.Check(t.Context(), token)
	require.NoError(t, err)
	want := actor.Actor{Kind: actor.APIKey, ID: id, Name: found.Name, CredentialID: id, Origin: actor.OriginAPI}
	assert.Equal(t, want, send(h, v1Path, token))
	assert.Equal(t, CredentialAPIKey, caller.Credential())
	assert.Equal(t, found.CreatedBy, caller.CreatedBy)
	assert.NotEmpty(t, caller.CreatedBy)
	want.Origin = actor.OriginMCP
	assert.Equal(t, want, send(h, "/mcp", token))
	assert.Equal(t, actor.Actor{Kind: actor.APIKey, Name: "API key of the Secret", Origin: actor.OriginAPI}, send(h, v1Path, "secret"))
	assert.Equal(t, actor.Actor{Kind: actor.System, Name: "anonymous", Origin: actor.OriginAPI}, send(Middleware(Keys{}, next), v1Path, ""))
	assert.Empty(t, caller.Credential())
}

// Clients of the API v1 get exactly what they always got.
func TestMiddleware_V1Errors(t *testing.T) {
	h := Middleware(Keys{Secret: map[string]bool{"secret": true}}, seen)
	for key, want := range map[string]string{
		"":      `{"success":false,"error":"API key required"}` + "\n",
		"wrong": `{"success":false,"error":"Invalid API key"}` + "\n",
	} {
		r := httptest.NewRequest(http.MethodGet, v1Path, nil)
		r.Header.Set("X-API-Key", key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		assert.Equal(t, want, rec.Body.String())
	}
}
