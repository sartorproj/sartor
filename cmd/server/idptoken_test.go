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

package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

const discoveryPath = "/.well-known/openid-configuration"

// newMCPSignIn is a server without SCIM that takes access tokens of the first identity provider.
func newMCPSignIn(t *testing.T, more ...func(*handlerOptions)) *signedIn {
	s := &signedIn{main: signintest.NewProvider(t, "main"), other: signintest.NewProvider(t, "other")}
	s.settings = signintest.NewSettings(t, s.main, s.other)
	s.settings.WriteFile(t, signintest.Config(s.main, s.other)+signintest.MCPConfig(s.main))
	s.guarded = newGuardedOn(t, databasetest.New(t), &s.settings, testKeys, more...)
	return s
}

// status is the answer of the API v2 to this token.
func (g *guarded) status(token string) (int, string) {
	rec := do(g, http.MethodGet, "/api/v2/clusters", bearer(token), "")
	return rec.Code, codeOf(rec)
}

func (g *guarded) works(token string, name ...any) {
	g.Helper()
	code, _ := g.status(token)
	assert.Equal(g, http.StatusOK, code, name...)
	assert.Equal(g, http.StatusOK, do(g, http.MethodPost, mcpPath, bearer(token), initializeBody).Code, name...)
}

func (g *guarded) invalid(token string, name ...any) {
	g.Helper()
	status, code := g.status(token)
	assert.Equal(g, http.StatusUnauthorized, status, name...)
	assert.Equal(g, auth.CodeIDPTokenInvalid, code, name...)
	assert.Equal(g, http.StatusUnauthorized, do(g, http.MethodPost, mcpPath, bearer(token), initializeBody).Code, name...)
}

func TestIDPToken(t *testing.T) {
	s := newMCPSignIn(t)
	srv := httptest.NewServer(s)
	defer srv.Close()
	token := s.main.AccessToken(map[string]any{"sub": "alice"})
	s.invalid(token, "nobody has signed in yet")
	alice := s.as(admins)
	s.works(token)

	caller := s.caller(bearer(token))
	assert.Equal(t, signin.CredentialIDPToken, *caller.Credential)
	assert.Equal(t, "admin", caller.Role)
	assert.Equal(t, *s.session(alice).Caller.Subject.ID, *caller.Subject.ID)
	session, err := connect(t, srv.URL+mcpPath, bearer(token))
	require.NoError(t, err)
	assert.True(t, slices.Contains(listToolNames(t, session), applyTool))
	rec := do(s, http.MethodPut, "/api/v2/access-rules/shop", bearer(token), groupRule("viewer", "group", "shop"))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	created := s.events(audit.Query{Object: "shop"})
	require.Len(t, created, 1)
	assert.Equal(t, "Alice", created[0].Actor.Name)
	assert.Equal(t, actor.OriginAPI, created[0].Actor.Origin)

	// It isn't a session, and nothing more than MCP and the API v2 takes it.
	for _, r := range allRoutes(t) {
		switch {
		case strings.HasPrefix(r.path, "/api/v2/auth/tokens"):
			rec := do(s, r.method, r.path, bearer(token), `{"name": "another"}`)
			assert.Equal(t, auth.CodeSessionRequired, codeOf(rec), r.path)
		case strings.HasPrefix(r.path, "/api/v1"):
			assert.Equal(t, http.StatusForbidden, do(s, r.method, r.path, bearer(token), "").Code, r.path)
		}
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"X-API-Key": do(s, http.MethodGet, "/api/v2/clusters", map[string]string{"X-API-Key": token}, ""),
		"URL":       do(s, http.MethodGet, "/api/v2/clusters?api_key="+token, nil, ""),
		"session":   alice.Send(http.MethodGet, "/api/v2/clusters", "", "Authorization", "Bearer "+token),
	} {
		assert.Contains(t, []int{http.StatusBadRequest, http.StatusUnauthorized}, rec.Code, name)
	}
	assert.EqualValues(t, "viewer", s.caller(map[string]string{"Authorization": "Bearer " + token,
		"X-Sartor-Max-Role": "viewer"}).Role)

	// The groups are those of the last sign-in, not of the token.
	s.as(map[string]any{"sub": "alice", "groups": []string{"others"}})
	assert.Equal(t, "none", s.caller(bearer(s.main.AccessToken(map[string]any{"sub": "alice",
		"groups": []string{signintest.AdminGroup}}))).Role)
	s.as(admins)
	_, err = s.db.Exec(t.Context(), "UPDATE users SET last_sign_in_at = now() - interval '8 days'")
	require.NoError(t, err)
	s.invalid(token, "she was away for too long")
}

// TestAttack_IDPToken sends access tokens that aren't for this server, or not valid.
func TestAttack_IDPToken(t *testing.T) {
	s := newMCPSignIn(t)
	alice := s.as(admins)
	stranger := signintest.NewKey(t)
	now := time.Now().Unix()
	claims := map[string]any{"iss": s.main.URL, "aud": signintest.Resource, "sub": "alice", "iat": now, "exp": now + 300,
		"scope": signintest.Scope}
	with := func(more map[string]any) string {
		more = maps.Clone(more)
		more["sub"] = "alice"
		return s.main.AccessToken(more)
	}
	typed := func(kind string) string { return signintest.SignAs(kind, s.main.Key, "first", claims) }
	part := func(v any) string { return encodePart(t, v) }
	valid := with(map[string]any{})
	parts := strings.Split(valid, ".")
	root := maps.Clone(claims)
	root["sub"] = "root"
	for name, token := range map[string]string{
		"no signature":           part(map[string]any{"alg": "none"}) + "." + part(claims) + ".",
		"HMAC":                   signintest.SignHMAC(publicPEM(t, s.main), "first", claims),
		"another key":            signintest.SignWith(stranger, "first", claims),
		"key in the header":      signintest.SignWithOwnKey(stranger, claims),
		"changed after signing":  parts[0] + "." + part(root) + "." + parts[2],
		"cut":                    valid[:len(valid)-4],
		"another issuer":         with(map[string]any{"iss": s.other.URL}),
		"of the other provider":  s.other.AccessToken(map[string]any{"sub": "alice"}),
		"other, with our issuer": s.other.AccessToken(map[string]any{"sub": "alice", "iss": s.main.URL}),
		"issuer with a slash":    with(map[string]any{"iss": s.main.URL + "/"}),
		"no issuer":              with(map[string]any{"iss": nil}),
		"for another app":        with(map[string]any{"aud": "other-app"}),
		"for Sartor's sign-in":   with(map[string]any{"aud": signintest.ClientID}),
		"for the address":        with(map[string]any{"aud": signintest.PublicURL}),
		"audience with a slash":  with(map[string]any{"aud": signintest.Resource + "/"}),
		"no audience":            with(map[string]any{"aud": nil}),
		"no scope":               with(map[string]any{"scope": nil}),
		"another scope":          with(map[string]any{"scope": "openid sartor-other xsartor"}),
		"scope in capitals":      with(map[string]any{"scope": "SARTOR"}),
		"scope isn't a text":     with(map[string]any{"scope": map[string]any{signintest.Scope: true}}),
		"nonce":                  with(map[string]any{"nonce": "x"}),
		"empty nonce":            with(map[string]any{"nonce": ""}),
		"at_hash":                with(map[string]any{"at_hash": "x"}),
		"typ is ID":              with(map[string]any{"typ": "ID"}),
		"typ is Refresh":         with(map[string]any{"typ": "Refresh"}),
		"sign-out token":         typed("logout+jwt"),
		"event token":            typed("application/secevent+jwt"),
		"proof of a client":      typed("dpop+jwt"),
		"expired":                with(map[string]any{"exp": now - 90}),
		"no expiry":              with(map[string]any{"exp": nil}),
		"no time of issue":       with(map[string]any{"iat": nil}),
		"issued in the future":   with(map[string]any{"iat": now + 90}),
		"valid in the future":    with(map[string]any{"nbf": now + 90}),
		"nobody":                 s.main.AccessToken(map[string]any{"sub": nil}),
		"empty subject":          s.main.AccessToken(map[string]any{"sub": ""}),
		"subject is a list":      s.main.AccessToken(map[string]any{"sub": []string{"alice"}}),
		"the id in Sartor":       s.main.AccessToken(map[string]any{"sub": *s.session(alice).Caller.Subject.ID}),
		"the email": s.main.AccessToken(map[string]any{"sub": "x", "email": "alice@example.com",
			"preferred_username": "alice"}),
		"somebody unknown": s.main.AccessToken(map[string]any{"sub": "root"}),
		"very long":        with(map[string]any{"x": strings.Repeat("a", 20_000)}),
		"the ID token":     s.main.Issued(),
	} {
		s.invalid(token, name)
	}
	for name, token := range map[string]string{
		"valid": valid, "at+jwt": typed("at+jwt"), "application/at+jwt": typed("application/AT+JWT"), "no type": typed(""),
		"typ is Bearer":     with(map[string]any{"typ": "Bearer"}),
		"scp as a list":     with(map[string]any{"scope": nil, "scp": []string{"openid", signintest.Scope}}),
		"scp as a text":     with(map[string]any{"scope": nil, "scp": "openid " + signintest.Scope}),
		"several audiences": with(map[string]any{"aud": []string{"other", signintest.Resource}}),
		"any client":        with(map[string]any{"azp": "https://client.example.com/id.json"}),
		"just expired":      with(map[string]any{"exp": now - 30}),
	} {
		s.works(token, name)
	}
	var users int
	require.NoError(t, s.db.Query(t.Context(), scanInto(&users), "SELECT count(*) FROM users"))
	assert.Equal(t, 1, users)

	// An ID token of an app that is Sartor's sign-in and its API at once has the same audience.
	s.settings.WriteFile(t, signintest.Config(s.main, s.other)+strings.Replace(signintest.MCPConfig(s.main), "}",
		", audience: "+signintest.ClientID+"}", 1))
	s.guarded = newGuardedOn(t, s.db, &s.settings, nil)
	s.as(admins)
	s.invalid(s.main.Issued())
	s.works(with(map[string]any{"aud": signintest.ClientID}))
}

// TestAttack_IDPToken_UnknownKeys sends thousands of tokens, each with a key that nobody knows.
func TestAttack_IDPToken_UnknownKeys(t *testing.T) {
	s := newMCPSignIn(t)
	s.as(admins)
	valid := s.main.AccessToken(map[string]any{"sub": "alice"})
	stranger := signintest.NewKey(t)
	random := func(i int, issuer, audience string) string {
		one := signintest.SignWith(stranger, "KID", map[string]any{"iss": issuer, "aud": audience, "sub": "alice",
			"scope": signintest.Scope,
			"iat":   time.Now().Unix(), "exp": time.Now().Unix() + 300})
		return encodePart(t, map[string]any{"alg": "RS256", "kid": fmt.Sprint(i)}) + one[strings.Index(one, "."):]
	}
	discovered := s.main.Requests(discoveryPath)
	for i := range 50 {
		s.invalid(random(i, s.other.URL, signintest.Resource))
		s.invalid(random(i, s.main.URL, "other"))
	}
	assert.Equal(t, 2, s.main.Requests("/keys"), "once for the sign-in, and once for all of these")

	// The database isn't asked about them.
	_, err := s.db.Exec(t.Context(), "ALTER TABLE users RENAME TO away")
	require.NoError(t, err)
	s.invalid(random(0, s.main.URL, signintest.Resource))
	status, _ := s.status(valid)
	assert.GreaterOrEqual(t, status, http.StatusInternalServerError)
	_, err = s.db.Exec(t.Context(), "ALTER TABLE away RENAME TO users")
	require.NoError(t, err)

	var all sync.WaitGroup
	for w := range 20 {
		all.Go(func() {
			for i := range 150 {
				status, _ := s.status(random(w*1000+i, s.main.URL, signintest.Resource))
				assert.Equal(t, http.StatusUnauthorized, status)
				if i%50 == 0 {
					status, _ = s.status(valid)
					assert.Equal(t, http.StatusOK, status)
				}
			}
		})
	}
	all.Wait()
	assert.Equal(t, 2, s.main.Requests("/keys"), "the server waits a minute before it asks again")
	assert.LessOrEqual(t, s.main.Requests(discoveryPath)-discovered, 1)
	assert.Empty(t, s.events(audit.Query{Action: string(audit.AccessRefused)}))
}

// TestIDPToken_ProviderAway has an identity provider that doesn't answer, or changes its keys.
func TestIDPToken_ProviderAway(t *testing.T) {
	s := newMCPSignIn(t)
	s.as(admins)
	second := newGuardedOn(t, s.db, &s.settings, nil)
	token := s.main.AccessToken(map[string]any{"sub": "alice"})
	s.works(token)
	s.main.Set(func(p *signintest.Provider) { p.Down = true })
	s.works(token, "the keys are known")
	status, code := second.status(token)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, auth.CodeProviderUnavailable, code)
	assert.Equal(t, http.StatusServiceUnavailable, do(second, http.MethodPost, mcpPath, bearer(token),
		initializeBody).Code)
	requests := s.main.Requests(discoveryPath)
	for range 50 {
		second.status(token)
	}
	assert.Equal(t, requests, s.main.Requests(discoveryPath))

	// A new server learns the new key with the first token that has it.
	s.main.Set(func(p *signintest.Provider) { p.Down, p.Key, p.Kid = false, signintest.NewKey(t), "second" })
	third := newGuardedOn(t, s.db, &s.settings, nil)
	third.works(s.main.AccessToken(map[string]any{"sub": "alice"}))
	third.invalid(token, "its key was withdrawn")
}

// TestIDPToken_Ended ends what somebody has. Older tokens of the identity provider then don't count.
func TestIDPToken_Ended(t *testing.T) {
	s := newMCPSignIn(t)
	alice, bob := s.as(admins), s.as(map[string]any{"sub": "bob", "groups": []string{signintest.AdminGroup}})
	at := func(sub string, seconds int64) string {
		return s.main.AccessToken(map[string]any{"sub": sub, "iat": time.Now().Unix() + seconds})
	}
	old, other := at("bob", 0), at("alice", 0)
	s.works(old)
	require.Equal(t, http.StatusNoContent, alice.Send(http.MethodDelete,
		"/api/v2/users/"+*s.session(bob).Caller.Subject.ID+"/sessions", "").Code)
	s.invalid(old)
	s.works(other, "only his were ended")
	s.works(at("bob", 1), "he got a new one")
	_, _, err := signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System, Name: "test"}, false)
	require.NoError(t, err)
	s.invalid(other)
	s.works(at("alice", 1))
}

// TestIDPToken_SCIM needs only the person that the identity provider has sent, and no sign-in.
func TestIDPToken_SCIM(t *testing.T) {
	s := newProvisioned(t)
	token := func(sub string) string {
		return s.main.AccessToken(map[string]any{"sub": sub, "groups": []string{signintest.AdminGroup},
			"iat": time.Now().Unix() + 1})
	}
	s.invalid(token("alice"))
	id := s.user("alice")
	assert.Equal(t, "none", s.caller(bearer(token("alice"))).Role)
	s.group("Platform admins", signintest.AdminGroup, id)
	assert.Equal(t, "admin", s.caller(bearer(token("alice"))).Role)
	s.works(token("alice"))
	require.Equal(t, http.StatusOK, s.patch("/Users/"+id, `{"op": "replace", "path": "active", "value": false}`).Code)
	s.invalid(token("alice"), "a new token of somebody disabled")
	require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Users/"+id, "").Code)
	s.invalid(token("alice"))
	assert.NotContains(t, s.scim(http.MethodGet, "/Users", "").Body.String(), "alice")
}

// TestProtectedResource is how clients of MCP find the identity provider.
func TestProtectedResource(t *testing.T) {
	s := newMCPSignIn(t)
	for _, path := range []string{signin.PathResource, signin.PathResource + "/mcp"} {
		rec := do(s, http.MethodGet, path, nil, "")
		require.Equal(t, http.StatusOK, rec.Code, path)
		assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
		assert.JSONEq(t, fmt.Sprintf(`{"resource": %q, "resource_name": "Sartor", "authorization_servers": [%q],
			"scopes_supported": ["sartor"], "bearer_methods_supported": ["header"]}`,
			signintest.Resource, s.main.URL), rec.Body.String())
		assert.Equal(t, http.StatusNoContent, do(s, http.MethodOptions, path, nil, "").Code)
		assert.Equal(t, http.StatusMethodNotAllowed, do(s, http.MethodPost, path, nil, "{}").Code)
	}
	assert.Equal(t, http.StatusUnauthorized, do(s, http.MethodGet, signin.PathResource+"/other", nil, "").Code)

	challenge := fmt.Sprintf(`resource_metadata="%s%s/mcp", scope="sartor"`, signintest.PublicURL, signin.PathResource)
	for _, path := range []string{mcpPath, "/api/v2/clusters"} {
		rec := do(s, http.MethodPost, path, nil, initializeBody)
		assert.Equal(t, `Bearer realm="sartor", `+challenge, rec.Header().Get("WWW-Authenticate"), path)
		rec = do(s, http.MethodPost, path, bearer("eyJ.x.y"), initializeBody)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Equal(t, `Bearer realm="sartor", error="invalid_token", `+challenge, rec.Header().Get("WWW-Authenticate"),
			path)
	}
	assert.Empty(t, do(s, http.MethodGet, "/api/v1/strategies", nil, "").Header().Get("WWW-Authenticate"))
}

// TestSCIM_NoSecrets looks for every secret in the logs, the database and the answers.
func TestSCIM_NoSecrets(t *testing.T) {
	s := newProvisioned(t)
	alice, _, _ := s.admin()
	valid := s.main.AccessToken(map[string]any{"sub": "alice"})
	foreign := signintest.SignWith(signintest.NewKey(t), "first",
		map[string]any{"iss": s.main.URL, "aud": signintest.Resource, "sub": "x"})
	expired := s.main.AccessToken(map[string]any{"sub": "alice", "exp": 1})
	answers := ""
	for _, token := range []string{valid, foreign, expired, signintest.SCIMToken("main"), "eyJ.wrong-token-with-text.x"} {
		for _, path := range []string{"/api/v2/clusters", "/api/v2/server-info", "/scim/v2/main/Users",
			"/scim/v2/other/Users", "/scim/v2/main/none"} {
			answers += do(s, http.MethodGet, path, bearer(token), "").Body.String()
		}
		answers += do(s, http.MethodPost, mcpPath, bearer(token), initializeBody).Body.String()
	}
	s.exec("ALTER TABLE scim_groups RENAME TO away")
	answers += s.scim(http.MethodPost, "/Groups", groupBody("G", "g")).Body.String()
	s.exec("ALTER TABLE away RENAME TO scim_groups")
	for _, path := range []string{"/audit-events", "/users", "/groups", "/scim-providers", "/server-info"} {
		answers += alice.Send(http.MethodGet, "/api/v2"+path, "").Body.String()
	}
	for _, table := range []string{"users", "sessions", "personal_tokens", "audit_events", "server_settings",
		"scim_groups",
		"scim_group_members", "scim_providers"} {
		var text string
		require.NoError(t, s.db.Query(t.Context(), scanInto(&text),
			"SELECT coalesce(string_agg(r::text, ' '), '') FROM "+table+" r"))
		answers += text
	}
	logs := s.logs.String()
	assert.Contains(t, logs, "Could not do what an identity provider sent over SCIM")
	assert.Contains(t, logs, "A token of an identity provider can't be used")
	assert.NotContains(t, answers, "SQLSTATE")
	for name, secret := range map[string]string{
		"access token": valid, "foreign": foreign, "expired": expired, "SCIM token": signintest.SCIMToken("main"),
		"other SCIM token": signintest.SCIMToken("other"), "wrong token": "wrong-token-with-text",
		"session": alice.Cookies[sessionCookie].Value,
	} {
		assert.NotContains(t, answers, secret[len(secret)/3:], name)
		assert.NotContains(t, logs, secret[len(secret)/3:], name)
	}
}

// TestAttack_IDPToken_EndedMeanwhile begins a request with a token of the identity provider, ends all of its
// owner, and then sends the rest. Nothing is created.
func TestAttack_IDPToken_EndedMeanwhile(t *testing.T) {
	s := newMCPSignIn(t)
	admin := s.as(admins)
	for how, end := range map[string]func(id string){
		"end the person": func(id string) {
			require.Equal(t, http.StatusNoContent, admin.Send(http.MethodDelete, "/api/v2/users/"+id+"/sessions", "").Code)
		},
		"end all": func(string) {
			_, _, err := signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System}, false)
			require.NoError(t, err)
			admin = s.as(admins)
		},
		"disabled": func(id string) {
			_, err := s.db.Exec(t.Context(), "UPDATE users SET active = false WHERE id = $1", id)
			require.NoError(t, err)
		},
		"deleted": func(id string) {
			_, err := s.db.Exec(t.Context(), "UPDATE users SET deleted_at = now() WHERE id = $1", id)
			require.NoError(t, err)
		},
	} {
		t.Run(how, func(t *testing.T) {
			sub := strings.ReplaceAll(how, " ", "-")
			b := s.as(map[string]any{"sub": sub, "groups": []string{signintest.AdminGroup}})
			id := *s.session(b).Caller.Subject.ID
			token := bearer(s.main.AccessToken(map[string]any{"sub": sub, "iat": time.Now().Unix()}))
			rec := slowly(s, http.MethodPut, "/api/v2/policies/late", `{"priority": 7}`, token, func() { end(id) })
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body)
			assert.Equal(t, auth.CodeIDPTokenInvalid, codeOf(rec))
			assert.Equal(t, http.StatusNotFound, admin.Send(http.MethodGet, "/api/v2/policies/late", "").Code)
		})
	}

	b := s.as(map[string]any{"sub": "bob", "groups": []string{signintest.AdminGroup}})
	token := bearer(s.main.AccessToken(map[string]any{"sub": "bob", "iat": time.Now().Unix() + 1}))
	path := "/api/v2/users/" + *s.session(b).Caller.Subject.ID + "/sessions"
	assert.Equal(t, http.StatusNoContent, do(s, http.MethodDelete, path, token, "").Code, "one's own")
}
