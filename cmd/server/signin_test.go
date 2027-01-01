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
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/sartorproj/sartor/api/openapi"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

const (
	sessionCookie = "__Host-sartor-session"
	loginCookies  = "__Host-sartor-login-"
	loggedIn      = signintest.PublicURL + "/"
)

var admins = map[string]any{"sub": "alice", "name": "Alice", "email": "alice@example.com",
	"groups": []string{signintest.AdminGroup}}

// signedIn is a server with two identity providers.
type signedIn struct {
	*guarded
	main, other *signintest.Provider
	settings    signintest.Settings
}

func newSignedIn(t *testing.T) *signedIn {
	s := &signedIn{main: signintest.NewProvider(t, "main"), other: signintest.NewProvider(t, "other")}
	s.settings = signintest.NewSettings(t, s.main, s.other)
	s.guarded = newGuardedWith(t, &s.settings)
	return s
}

// as returns the browser of somebody who has signed in at the first provider.
func (s *signedIn) as(claims map[string]any) *signintest.Browser {
	s.Helper()
	b := signintest.NewBrowser(s)
	require.Equal(s, loggedIn, b.SignIn(s.T, s.main, claims))
	return b
}

// session is what GET /auth/session says.
func (s *signedIn) session(b *signintest.Browser) apiv2.Session {
	s.Helper()
	rec := b.Send(http.MethodGet, "/api/v2/auth/session", "")
	require.Equal(s, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(s, "no-store", rec.Header().Get("Cache-Control"))
	var out apiv2.Session
	require.NoError(s, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

// rule gives somebody a role.
func (s *signedIn) rule(admin *signintest.Browser, name, body string) {
	s.Helper()
	rec := admin.Send(http.MethodPut, "/api/v2/access-rules/"+name, body)
	require.Less(s, rec.Code, 300, rec.Body.String())
}

// token creates a personal token.
func (s *signedIn) token(b *signintest.Browser, allowed string) apiv2.NewPersonalToken {
	s.Helper()
	rec := b.Send(http.MethodPost, "/api/v2/auth/tokens", fmt.Sprintf(`{"name": "test", "access": %q}`, allowed))
	require.Equal(s, http.StatusCreated, rec.Code, rec.Body.String())
	var out apiv2.NewPersonalToken
	require.NoError(s, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func scanInto(out any) func(pgx.Rows) error {
	return func(rows pgx.Rows) error { return rows.Scan(out) }
}

// begun returns the cookies of the sign-ins that a browser hasn't finished.
func begun(b *signintest.Browser) (list []*http.Cookie) {
	for name, c := range b.Cookies {
		if strings.HasPrefix(name, loginCookies) {
			list = append(list, c)
		}
	}
	return list
}

func now() int64 { return time.Now().Unix() }

func encodePart(t *testing.T, v any) string {
	t.Helper()
	text, err := json.Marshal(v)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(text)
}

func publicPEM(t *testing.T, p *signintest.Provider) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(&p.Key.PublicKey)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func codeOf(rec *httptest.ResponseRecorder) string {
	var p auth.Problem
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	return p.Code
}

func refusedWith(code string) string {
	return signintest.PublicURL + "/sign-in?error=" + code + "&provider=main"
}

func TestSignIn(t *testing.T) {
	s := newSignedIn(t)
	nobody := signintest.NewBrowser(s)
	before := s.session(nobody)
	assert.Nil(t, before.Caller)
	assert.Equal(t, apiv2.SignIn{Enabled: true, Providers: []apiv2.IdentityProvider{
		{ID: "main", Name: "Login with main", Type: "oidc"}, {ID: "other", Name: "Login with other", Type: "oidc"}}}, before.SignIn)

	alice := signintest.NewBrowser(s)
	location := alice.Start(t, s.main, "/workloads?cluster=a%20b&x=1")
	callback := s.main.SignIn(t, location, admins)
	assert.Equal(t, signintest.PublicURL+"/workloads?cluster=a%20b&x=1", alice.Finish(t, callback))
	issued := s.main.Issued()
	require.Len(t, alice.Cookies, 1, "the one of the sign-in is gone")
	c := alice.Cookies[sessionCookie]
	assert.True(t, c.Secure && c.HttpOnly && c.Path == "/" && c.Domain == "")
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
	assert.Equal(t, 8*3600, c.MaxAge)

	caller := s.session(alice).Caller
	require.NotNil(t, caller)
	assert.Equal(t, "admin", caller.Role)
	assert.Equal(t, "session", *caller.Credential)
	assert.Equal(t, "person", caller.Subject.Type)
	assert.Equal(t, "Alice", caller.Subject.Name)
	assert.Equal(t, "alice@example.com", *caller.Subject.Email)
	assert.Equal(t, "main", *caller.Subject.Provider)
	assert.Equal(t, []string{signintest.AdminGroup}, *caller.Groups)

	bob := s.as(map[string]any{"sub": "bob", "groups": []string{"shop"}})
	nothing := s.session(bob).Caller
	assert.Equal(t, "none", nothing.Role)
	assert.Equal(t, "no_matching_rule", nothing.NoAccess.Code)
	assert.Equal(t, http.StatusForbidden, bob.Send(http.MethodGet, "/api/v2/workloads", "").Code)
	assert.Equal(t, http.StatusOK, bob.Send(http.MethodGet, "/api/v2/server-info", "").Code)
	s.rule(alice, "shop",
		`{"role": "viewer", "namespaces": ["shop"], "subject": {"type": "group", "provider": "main", "id": "shop"}}`)
	assert.Equal(t, "viewer", s.session(bob).Caller.Role, "it counts at once")
	s.rule(alice, "bob", fmt.Sprintf(`{"role": "approver", "subject": {"type": "person", "id": %q}}`, *nothing.Subject.ID))
	assert.Len(t, s.session(bob).Caller.Grants, 2)
	assert.Equal(t, http.StatusOK, bob.Send(http.MethodGet, "/api/v2/clusters", "").Code)

	assert.Equal(t, http.StatusForbidden, bob.Send(http.MethodDelete, "/api/v2/users/"+*caller.Subject.ID+"/sessions",
		"").Code)
	assert.Equal(t, http.StatusForbidden, bob.Send(http.MethodGet, "/api/v2/users", "").Code)

	rec := alice.Send(http.MethodPost, "/api/v2/auth/logout", "")
	require.Equal(t, http.StatusOK, rec.Code)
	var out apiv2.LogoutResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	back := url.QueryEscape(signintest.PublicURL + "/sign-in")
	assert.Equal(t, s.main.URL+"/logout?client_id=sartor&id_token_hint="+issued+"&post_logout_redirect_uri="+back,
		*out.RedirectTo)
	assert.Empty(t, alice.Cookies)

	created := s.events(audit.Query{Action: string(audit.SessionCreate)})
	require.Len(t, created, 2)
	assert.Equal(t, "Alice", created[1].Actor.Name)
	assert.Equal(t, actor.Person, created[1].Actor.Kind)
	assert.Equal(t, actor.OriginUI, created[1].Actor.Origin)
	assert.Equal(t, caller.Subject.ID, &created[1].Actor.ID)
	assert.Len(t, s.events(audit.Query{Action: string(audit.SessionEnd)}), 1)
	assert.Equal(t, *caller.Subject.ID, s.events(audit.Query{Action: string(audit.AccessRuleCreate)})[0].Actor.ID)
}

func TestSignIn_Public(t *testing.T) {
	s := newSignedIn(t)
	for path, operation := range publicOperations {
		assert.Equal(t, access.SignIn, access.V2[operation].Action, path)
	}
	b := signintest.NewBrowser(s)
	b.Cookies[sessionCookie] = &http.Cookie{Name: sessionCookie, Value: "sartor_session_ended"}
	assert.Nil(t, s.session(b).Caller, "an ended session is like none")
	assert.Equal(t, http.StatusOK, b.Send(http.MethodPost, "/api/v2/auth/logout", "").Code)
	assert.Empty(t, b.Cookies)
	for _, path := range []string{"/api/v2/auth/login/none", "/api/v2/auth/callback/none"} {
		assert.Equal(t, http.StatusNotFound, b.Send(http.MethodGet, path, "").Code, path)
	}
	rec := b.Send(http.MethodGet, "/api/v2/workloads", "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Equal(t, auth.CodeSignInRequired, codeOf(rec))
}

// TestAttack_SeveralCredentials sends each pair of credentials, valid or not.
func TestAttack_SeveralCredentials(t *testing.T) {
	s := newSignedIn(t)
	alice := s.as(admins)
	key, pat := s.key(apikey.Key{Role: access.Admin}), s.token(alice, "write").Token
	session := sessionCookie + "=" + alice.Cookies[sessionCookie].Value
	credentials := map[string]map[string]string{
		"key": {"X-API-Key": key}, "secret": {"X-API-Key": testAPIKey}, "wrong key": {"X-API-Key": "wrong"},
		"empty key": {"X-API-Key": ""},
		"bearer":    {"Authorization": "Bearer " + key}, "token": {"Authorization": "Bearer " + pat},
		"wrong token": {"Authorization": "Bearer sartor_pat_x"},
		"basic":       {"Authorization": "Basic eDp5"}, "session": {"Cookie": session},
		"wrong session": {"Cookie": sessionCookie + "=x"},
		"two sessions":  {"Cookie": session + "; " + sessionCookie + "=x"},
	}
	valid := []string{"key", "secret", "bearer", "token", "session"}
	for name, one := range credentials {
		rec := do(s, http.MethodGet, "/api/v2/clusters", one, "")
		switch {
		case slices.Contains(valid, name):
			assert.Equal(t, http.StatusOK, rec.Code, name)
		case name == "two sessions":
			assert.Equal(t, http.StatusBadRequest, rec.Code, name)
		default:
			assert.Equal(t, http.StatusUnauthorized, rec.Code, name)
		}
		for second, two := range credentials {
			both := maps.Clone(one)
			maps.Copy(both, two)
			if len(both) != len(one)+len(two) {
				continue // Both are in the same header.
			}
			rec := do(s, http.MethodGet, "/api/v2/clusters", both, "")
			assert.Equal(t, http.StatusBadRequest, rec.Code, "%s and %s", name, second)
			assert.Equal(t, auth.CodeSeveralCredentials, codeOf(rec))
		}
		for _, parameter := range []string{key, pat, testAPIKey, "x"} {
			rec := do(s, http.MethodGet, "/api/v2/clusters?api_key="+parameter, one, "")
			assert.Equal(t, http.StatusBadRequest, rec.Code, "%s and one in the URL", name)
		}
	}
}

// TestAttack_KeyNextToSession looks for a request in which a key and a session add up, or one of
// them gives way to the other.
func TestAttack_KeyNextToSession(t *testing.T) {
	s := newSignedIn(t)
	admin := s.as(admins)
	s.rule(admin, "shop", `{"role": "viewer", "subject": {"type": "group", "provider": "main", "id": "shop"}}`)
	viewer := s.as(map[string]any{"sub": "bob", "groups": []string{"shop"}})
	nobody := s.as(map[string]any{"sub": "carol"})
	ended := s.as(map[string]any{"sub": "dave"})
	value := *ended.Cookies[sessionCookie]
	ended.Send(http.MethodPost, "/api/v2/auth/logout", "")
	ended.Cookies[sessionCookie] = &value
	keys := []string{testAPIKey, s.key(apikey.Key{Role: access.Admin}), s.key(apikey.Key{Role: access.Viewer}), "wrong"}
	const rule = `{"role": "viewer", "subject": {"type": "group", "provider": "main", "id": "x"}}`
	before := len(s.events(audit.Query{}))
	for name, b := range map[string]*signintest.Browser{"admin": admin, "viewer": viewer, "nobody": nobody,
		"ended": ended} {
		for _, key := range keys {
			for _, header := range [][]string{{"X-API-Key", key}, {"Authorization", "Bearer " + key}} {
				for _, site := range []string{"same-origin", ""} {
					headers := append(slices.Clone(header), "Sec-Fetch-Site", site, "Origin", signintest.PublicURL,
						"X-Sartor-Max-Role", "admin")
					for _, r := range []route{{http.MethodGet, "/api/v2/clusters"}, {http.MethodGet, "/api/v2/server-info"},
						{http.MethodGet, "/api/v2/auth/session"}, {http.MethodPut, "/api/v2/access-rules/x"},
						{http.MethodGet, "/api/v1/strategies"}, {http.MethodPost, mcpPath}} {
						rec := b.Send(r.method, r.path, rule, headers...)
						assert.Equal(t, http.StatusBadRequest, rec.Code, "%s with a key: %s %s", name, r.method, r.path)
						if strings.HasPrefix(r.path, "/api/v2") {
							assert.Equal(t, auth.CodeSeveralCredentials, codeOf(rec))
						}
					}
				}
			}
		}
	}
	assert.Len(t, s.events(audit.Query{}), before, "nothing was changed")
}

// TestAttack_MaxRole_SignIn sends the limit of a proxy without the key of a proxy.
func TestAttack_MaxRole_SignIn(t *testing.T) {
	s := newSignedIn(t)
	admin := s.as(admins)
	s.rule(admin, "shop", `{"role": "viewer", "subject": {"type": "group", "provider": "main", "id": "shop"}}`)
	viewer := s.as(map[string]any{"sub": "bob", "groups": []string{"shop"}})
	nobody := s.as(map[string]any{"sub": "carol"})
	role := func(b *signintest.Browser, limit string) string {
		t.Helper()
		var info apiv2.ServerInfo
		rec := b.Send(http.MethodGet, "/api/v2/server-info", "", "X-Sartor-Max-Role", limit)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &info))
		return info.Caller.Role
	}
	for _, limit := range []string{"viewer", "operator", "admin"} {
		assert.Equal(t, limit, role(admin, limit))
		assert.Equal(t, "viewer", role(viewer, limit))
		assert.Equal(t, "none", role(nobody, limit))
		rec := signintest.NewBrowser(s).Send(http.MethodGet, "/api/v2/server-info", "", "X-Sartor-Max-Role", limit)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	}
	assert.Equal(t, "admin", role(admin, "admin"), "a lower limit was only for its request")
}

// TestAttack_ProxyWithKey is a proxy in front of the UI that still adds a key to each request.
func TestAttack_ProxyWithKey(t *testing.T) {
	s := newSignedIn(t)
	for _, key := range []string{testAPIKey, s.key(apikey.Key{Role: access.Admin})} {
		for _, headers := range []map[string]string{{"X-API-Key": key}, {"Authorization": "Bearer " + key}} {
			headers["Sec-Fetch-Site"] = "same-origin"
			for _, path := range []string{"/api/v2/clusters", "/api/v1/strategies", mcpPath} {
				assert.Equal(t, http.StatusForbidden, do(s, http.MethodGet, path, headers, "").Code, path)
			}
		}
	}
	// Together with the session of a person it is one credential too many.
	alice := s.as(admins)
	assert.Equal(t, http.StatusBadRequest, alice.Send(http.MethodGet, "/api/v2/clusters", "", "X-API-Key",
		testAPIKey).Code)
}

// TestAttack_KeyOfUI is the same with the key that "server keys setup" makes for the UI, until it is
// revoked. That ends no session.
func TestAttack_KeyOfUI(t *testing.T) {
	f := newUIKeyFixture(t, interceptor.Funcs{})
	f.setup("Wrote the new key")
	s := &signedIn{main: signintest.NewProvider(t, "main"), other: signintest.NewProvider(t, "other")}
	s.settings = signintest.NewSettings(t, s.main, s.other)
	s.guarded = newGuardedOn(t, f.db, &s.settings, nil)
	alice := s.as(admins)
	key := f.value()
	const path = "/api/v2/clusters"

	rec := alice.Send(http.MethodGet, path, "", "X-API-Key", key)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, auth.CodeSeveralCredentials, codeOf(rec))
	browser := map[string]string{"X-API-Key": key, "Sec-Fetch-Site": "same-origin"}
	assert.Equal(t, http.StatusForbidden, do(s, http.MethodGet, path, browser, "").Code)
	assert.Equal(t, http.StatusOK, do(s, http.MethodGet, path, bearer(key), "").Code, "a script can use it")

	f.setup("is valid until")
	var said bytes.Buffer
	require.Zero(t, runKeys(t.Context(), []string{"setup", "--revoke"}, f.url, kubeOf(f.c), io.Discard, &said),
		said.String())
	assert.Equal(t, http.StatusUnauthorized, do(s, http.MethodGet, path, bearer(key), "").Code)
	assert.Equal(t, http.StatusOK, alice.Send(http.MethodGet, path, "").Code)
}

// TestAttack_WrongPlace uses credentials where they aren't for.
func TestAttack_WrongPlace(t *testing.T) {
	s := newSignedIn(t)
	alice := s.as(admins)
	pat := s.token(alice, "write").Token
	session := alice.Cookies[sessionCookie].Value
	idToken := signintest.SignWith(s.main.Key, "first", map[string]any{"iss": s.main.URL, "aud": "sartor", "sub": "alice"})

	for _, path := range []string{mcpPath, "/api/v1/strategies"} {
		rec := alice.Send(http.MethodPost, path, initializeBody, "Content-Type", "application/json")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "the cookie on %s", path)
		rec = alice.Send(http.MethodGet, path, "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "the cookie on %s", path)
	}
	for _, secret := range []string{pat, session, idToken, testAPIKey} {
		for _, path := range []string{"/api/v2/clusters", "/api/v2/server-info", mcpPath, "/api/v1/strategies"} {
			for _, name := range []string{"api_key", "access_token", "token"} {
				code := do(s, http.MethodGet, path+"?"+name+"="+url.QueryEscape(secret), nil, "").Code
				want := http.StatusUnauthorized
				if secret != pat && name == "api_key" && !strings.HasPrefix(path, "/api/v2") {
					want = http.StatusForbidden // An unknown key, which the API v1 has always answered like this.
				}
				if secret == testAPIKey && name == "api_key" && !strings.HasPrefix(path, "/api/v2") {
					continue // These keys have always worked like this there.
				}
				assert.Equal(t, want, code, "%s in the URL of %s", name, path)
			}
		}
	}
	for name, headers := range map[string]map[string]string{
		"a session as a token": {"Authorization": "Bearer " + session}, "a session as a key": {"X-API-Key": session},
		"a token as a key": {"X-API-Key": pat}, "a token as a session": {"Cookie": sessionCookie + "=" + pat},
		"an ID token":                 {"Authorization": "Bearer " + idToken},
		"a cookie without its prefix": {"Cookie": "sartor-session=" + session},
	} {
		assert.Equal(t, http.StatusUnauthorized, do(s, http.MethodGet, "/api/v2/clusters", headers, "").Code, name)
	}
	assert.Equal(t, http.StatusForbidden, do(s, http.MethodGet, "/api/v1/strategies", bearer(pat), "").Code,
		"v1 knows only keys")
}

// TestAttack_PersonalTokens tries to get more from a token than it is for.
func TestAttack_PersonalTokens(t *testing.T) {
	s := newSignedIn(t)
	srv := httptest.NewServer(s)
	defer srv.Close()
	alice := s.as(admins)
	read, write := s.token(alice, "read"), s.token(alice, "write")
	const rule = `{"role": "viewer", "subject": {"type": "group", "provider": "main", "id": "x"}}`

	assert.Equal(t, http.StatusForbidden, do(s, http.MethodPut, "/api/v2/access-rules/a", bearer(read.Token), rule).Code)
	assert.EqualValues(t, "viewer", s.caller(bearer(read.Token)).Role)
	assert.Equal(t, http.StatusCreated, do(s, http.MethodPut, "/api/v2/access-rules/a", bearer(write.Token), rule).Code)
	assert.Equal(t, "personalToken", *s.caller(bearer(write.Token)).Credential)
	for _, r := range allRoutes(t) {
		if strings.HasPrefix(r.path, "/api/v2/auth/tokens") {
			rec := do(s, r.method, r.path, bearer(write.Token), `{"name": "another", "access": "write"}`)
			assert.Equal(t, http.StatusForbidden, rec.Code, r.path)
			assert.Equal(t, auth.CodeSessionRequired, codeOf(rec))
		}
	}
	for token, writes := range map[string]bool{read.Token: false, write.Token: true} {
		session, err := connect(t, srv.URL+mcpPath, bearer(token))
		require.NoError(t, err)
		assert.Equal(t, writes, slices.Contains(listToolNames(t, session), applyTool))
	}

	// Signing in again without the group takes the role from the tokens too.
	s.as(map[string]any{"sub": "alice", "groups": []string{"others"}})
	assert.EqualValues(t, "none", s.caller(bearer(write.Token)).Role)
	assert.Equal(t, http.StatusForbidden, do(s, http.MethodGet, "/api/v2/clusters", bearer(write.Token), "").Code)
	assert.Equal(t, http.StatusForbidden, do(s, http.MethodPost, mcpPath, bearer(write.Token), initializeBody).Code)
	assert.Equal(t, http.StatusForbidden, alice.Send(http.MethodGet, "/api/v2/clusters", "").Code,
		"and from the older session")
	alice = s.as(admins)

	// Only their owner has them.
	bob := s.as(map[string]any{"sub": "bob", "groups": []string{signintest.AdminGroup}})
	assert.Equal(t, http.StatusNotFound, bob.Send(http.MethodDelete, "/api/v2/auth/tokens/"+write.PersonalToken.ID,
		"").Code)
	assert.JSONEq(t, `{"items": []}`, bob.Send(http.MethodGet, "/api/v2/auth/tokens", "").Body.String())
	assert.Equal(t, http.StatusNoContent, alice.Send(http.MethodDelete, "/api/v2/auth/tokens/"+write.PersonalToken.ID,
		"").Code)
	assert.Equal(t, http.StatusUnauthorized, do(s, http.MethodGet, "/api/v2/clusters", bearer(write.Token), "").Code)

	exec := func(sql string) {
		t.Helper()
		_, err := s.db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	works := func() int { return do(s, http.MethodGet, "/api/v2/clusters", bearer(read.Token), "").Code }
	exec("UPDATE users SET last_sign_in_at = now() - interval '8 days'")
	assert.Equal(t, http.StatusUnauthorized, works(), "its owner was away for too long")
	s.as(admins)
	assert.Equal(t, http.StatusOK, works())
	exec("UPDATE personal_tokens SET expires_at = now()")
	assert.Equal(t, http.StatusUnauthorized, works())

	for range 20 {
		s.token(alice, "read")
	}
	rec := alice.Send(http.MethodPost, "/api/v2/auth/tokens", `{"name": "one more"}`)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, auth.CodeTooManyTokens, codeOf(rec))
	for _, body := range []string{`{"name": ""}`, `{"name": "x", "access": "admin"}`, `{"name": "x", "expiresInDays": 91}`,
		`{"name": "x", "expiresInDays": 0}`, `{"name": "a\u0000b"}`} {
		assert.Equal(t, http.StatusBadRequest, bob.Send(http.MethodPost, "/api/v2/auth/tokens", body).Code, body)
	}
}

// TestAttack_CrossSite sends every request that isn't only read as a page of somebody else would.
func TestAttack_CrossSite(t *testing.T) {
	s := newSignedIn(t)
	s.settings.Write(t, "recovery-key", signintest.RandomKey("recovery"))
	alice := s.as(admins)
	foreign := [][]string{
		{"Sec-Fetch-Site", ""},
		{"Sec-Fetch-Site", "cross-site"},
		{"Sec-Fetch-Site", "same-site"},
		{"Sec-Fetch-Site", "none"},
		{"Sec-Fetch-Site", "cross-site", "Origin", signintest.PublicURL},
		{"Sec-Fetch-Site", "", "Origin", "https://evil.example.com"},
		{"Sec-Fetch-Site", "", "Origin", "null"},
		{"Sec-Fetch-Site", "", "Origin", "http://sartor.example.com"},
		{"Sec-Fetch-Site", "", "Origin", signintest.PublicURL + ".evil.example.com"},
		{"Sec-Fetch-Site", "", "Origin", signintest.PublicURL + ":8443"},
		{"Sec-Fetch-Site", "", "Referer", signintest.PublicURL + "/"},
	}
	before := len(s.events(audit.Query{}))
	tried := 0
	for _, r := range allRoutes(t) {
		if !strings.HasPrefix(r.path, "/api/v2") || r.method == http.MethodGet {
			continue
		}
		if r.path == "/api/v2/saml/provider/acs" {
			continue // the identity provider posts its answer from another site, on purpose; TestAttack_SAML covers it
		}
		if strings.HasPrefix(r.path, auth.PathReceivers) {
			continue // A session doesn't count there, see below.
		}
		tried++
		for _, headers := range foreign {
			for _, kind := range []string{"application/json", "text/plain", "application/x-www-form-urlencoded"} {
				rec := alice.Send(r.method, r.path, `{"key": "`+signintest.RandomKey("recovery")+`"}`,
					append(slices.Clone(headers), "Content-Type", kind)...)
				assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s %v", r.method, r.path, headers)
				assert.Equal(t, auth.CodeCrossOrigin, codeOf(rec))
			}
		}
	}
	assert.Greater(t, tried, 15)
	for _, headers := range append(foreign, []string{"Sec-Fetch-Site", "same-origin"}) {
		for _, kind := range []string{"application/json", "text/plain", "application/x-www-form-urlencoded"} {
			attackReceivers(t, s.guarded, func(path, body string) *httptest.ResponseRecorder {
				return alice.Send(http.MethodPost, path, body, append(slices.Clone(headers), "Content-Type", kind)...)
			})
		}
	}
	assert.Len(t, s.events(audit.Query{}), before)
	assert.NotNil(t, s.session(alice).Caller, "nobody was signed out")
	rec := alice.Send(http.MethodPost, "/api/v2/auth/logout", "", "Sec-Fetch-Site", "", "Origin", signintest.PublicURL)
	assert.Equal(t, http.StatusOK, rec.Code, "an older browser")
	assert.Nil(t, s.session(alice).Caller)
}

// TestAttack_AlertsWithoutRights reads and changes alerts, incidents, integrations, messages and
// promotions as somebody who signed in and has no rights, and as admins.
func TestAttack_AlertsWithoutRights(t *testing.T) {
	s := newSignedIn(t)
	s.settings.Write(t, "recovery-key", signintest.RandomKey("recovery"))
	carol, admin, recovered := s.as(map[string]any{"sub": "carol"}), s.as(admins), signintest.NewBrowser(s)
	rec := recovered.Send(http.MethodPost, "/api/v2/auth/recovery", `{"key": "`+signintest.RandomKey("recovery")+`"}`)
	require.Equal(t, http.StatusNoContent, rec.Code)
	carolToken, adminToken := bearer(s.token(carol, "write").Token), bearer(s.token(admin, "write").Token)
	before := len(s.events(audit.Query{}))

	var routes []route
	for _, r := range allRoutes(t) {
		first, _, _ := strings.Cut(strings.TrimPrefix(r.path, "/api/v2/"), "/")
		switch first {
		case "alerts", "alert-routes", "incidents", "integrations", "messages", "cluster-changes", "promotions", "promotion-stages":
			routes = append(routes, r)
		}
	}
	require.GreaterOrEqual(t, len(routes), 19)
	for _, r := range routes {
		assert.Equal(t, http.StatusForbidden, carol.Send(r.method, r.path, "{}").Code, "session: %s %s", r.method, r.path)
		assert.Equal(t, http.StatusForbidden, do(s, r.method, r.path, carolToken, "{}").Code, "token: %s %s", r.method, r.path)
	}
	events := s.events(audit.Query{})
	for _, e := range events[:len(events)-before] {
		assert.Equal(t, audit.AccessRefused, e.Action, "%+v", e)
	}
	for _, r := range routes {
		for name, rec := range map[string]*httptest.ResponseRecorder{
			"session": admin.Send(r.method, r.path, "{}"), "token": do(s, r.method, r.path, adminToken, "{}"),
			"recovery": recovered.Send(r.method, r.path, "{}"),
		} {
			assert.NotContains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, rec.Code, "%s: %s %s", name, r.method, r.path)
		}
	}
}

// TestAttack_OldCookies has a cookie from before a sign-in, and one from after its end.
func TestAttack_OldCookies(t *testing.T) {
	s := newSignedIn(t)
	works := func(value string) bool {
		t.Helper()
		return do(s, http.MethodGet, "/api/v2/server-info", map[string]string{"Cookie": sessionCookie + "=" + value},
			"").Code == http.StatusOK
	}
	attacker := s.as(map[string]any{"sub": "mallory"}).Cookies[sessionCookie]
	victim := signintest.NewBrowser(s)
	victim.Cookies[sessionCookie] = attacker
	require.Equal(t, loggedIn, victim.SignIn(t, s.main, admins))
	first := victim.Cookies[sessionCookie].Value
	assert.NotEqual(t, attacker.Value, first)
	assert.False(t, works(attacker.Value), "the new session has replaced it")

	require.Equal(t, loggedIn, victim.SignIn(t, s.main, admins))
	second := victim.Cookies[sessionCookie].Value
	assert.False(t, works(first))
	assert.True(t, works(second))
	victim.Send(http.MethodPost, "/api/v2/auth/logout", "")
	assert.False(t, works(second))

	bob := s.as(map[string]any{"sub": "bob"})
	id := *s.session(bob).Caller.Subject.ID
	pat := s.token(bob, "read").Token
	alice := s.as(admins)
	require.Equal(t, http.StatusNoContent, alice.Send(http.MethodDelete, "/api/v2/users/"+id+"/sessions", "").Code)
	assert.False(t, works(bob.Cookies[sessionCookie].Value))
	assert.Equal(t, http.StatusUnauthorized, do(s, http.MethodGet, "/api/v2/server-info", bearer(pat), "").Code)
	again := s.as(map[string]any{"sub": "bob"})
	assert.Equal(t, id, *s.session(again).Caller.Subject.ID)
	assert.False(t, works(bob.Cookies[sessionCookie].Value), "a new session doesn't bring back the old one")

	_, err := s.db.Exec(t.Context(), "UPDATE sessions SET expires_at = now()")
	require.NoError(t, err)
	assert.False(t, works(again.Cookies[sessionCookie].Value))
	value := alice.Cookies[sessionCookie].Value
	for _, changed := range []string{value + "a", value[:len(value)-1], strings.ToUpper(value), "",
		value[:len(value)-1] + "2"} {
		assert.False(t, works(changed) && changed != value)
	}
}

// TestAttack_Return looks for a way to another address after signing in.
func TestAttack_Return(t *testing.T) {
	s := newSignedIn(t)
	b := signintest.NewBrowser(s)
	for _, back := range []string{
		"", "//evil.example.com", "/\\evil.example.com", "\\\\evil.example.com", "https://evil.example.com",
		"evil.example.com", "javascript:alert(1)",
		"/\t/evil.example.com", "/\n/evil.example.com", "\t//evil.example.com", " //evil.example.com", "/%09/evil",
		".evil.example.com", "@evil.example.com",
		":80@evil.example.com", "/\r\nSet-Cookie: a=b", "/\x00", "/a\\b", "/" + strings.Repeat("a", 2001), "/\u2028/evil",
		"/\xff",
	} {
		rec := b.Send(http.MethodGet, "/api/v2/auth/login/main?return="+url.QueryEscape(back), "")
		if back == "/%09/evil" {
			// Browsers decode nothing in a path, so this stays here.
			assert.Equal(t, http.StatusFound, rec.Code)
			assert.Equal(t, signintest.PublicURL+back, b.Finish(t, s.main.SignIn(t, rec.Header().Get("Location"), admins)))
			continue
		}
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%q", back)
		assert.Empty(t, rec.Header().Get("Location"))
	}
	for _, headers := range [][]string{{"Host", "evil.example.com"}, {"X-Forwarded-Host", "evil.example.com"}} {
		rec := b.Send(http.MethodGet, "http://evil.example.com/api/v2/auth/login/main", "", headers...)
		u, err := url.Parse(rec.Header().Get("Location"))
		require.NoError(t, err)
		assert.Equal(t, signintest.PublicURL+"/api/v2/auth/callback/main", u.Query().Get("redirect_uri"))
	}
}

// TestAttack_Callback changes the answer of the provider, or brings it to somebody else.
func TestAttack_Callback(t *testing.T) {
	s := newSignedIn(t)
	change := func(callback string, fn func(url.Values)) string {
		u, err := url.Parse(callback)
		require.NoError(t, err)
		q := u.Query()
		fn(q)
		u.RawQuery = q.Encode()
		return u.String()
	}
	for name, fn := range map[string]func(url.Values){
		"no state":      func(q url.Values) { q.Del("state") },
		"empty state":   func(q url.Values) { q.Set("state", "") },
		"another state": func(q url.Values) { q.Set("state", "x") },
		"two states":    func(q url.Values) { q.Add("state", "x") },
	} {
		b := signintest.NewBrowser(s)
		assert.Equal(t, refusedWith("expired"), b.Finish(t, change(s.main.SignIn(t, b.Start(t, s.main, "/"), admins), fn)),
			name)
		assert.Len(t, begun(b), 1, "%s ends nothing", name)
	}
	for name, fn := range map[string]func(url.Values){
		"no code":        func(q url.Values) { q.Del("code") },
		"two codes":      func(q url.Values) { q.Add("code", "x") },
		"another code":   func(q url.Values) { q.Set("code", "x") },
		"no issuer":      func(q url.Values) { q.Del("iss") },
		"another issuer": func(q url.Values) { q.Set("iss", s.other.URL) },
		"two issuers":    func(q url.Values) { q.Add("iss", s.other.URL) },
	} {
		b := signintest.NewBrowser(s)
		assert.Equal(t, refusedWith("failed"), b.Finish(t, change(s.main.SignIn(t, b.Start(t, s.main, "/"), admins), fn)),
			name)
		assert.Empty(t, b.Cookies, name)
	}

	// The attacker lets the victim finish the sign-in of the attacker, with and without one of their own.
	attacker, victim := signintest.NewBrowser(s), signintest.NewBrowser(s)
	callback := s.main.SignIn(t, attacker.Start(t, s.main, "/"), admins)
	assert.Equal(t, refusedWith("expired"), victim.Finish(t, callback))
	victim.Start(t, s.main, "/")
	assert.Equal(t, refusedWith("expired"), victim.Finish(t, callback))
	assert.Len(t, victim.Cookies, 1, "only what the victim has begun")
	// Nor with the attacker's cookie for another sign-in, or with its value under the right name.
	own := begun(victim)[0]
	name := begun(attacker)[0].Name
	victim.Cookies[name] = &http.Cookie{Name: name, Value: own.Value}
	assert.Equal(t, refusedWith("expired"), victim.Finish(t, callback))
	assert.NotContains(t, victim.Cookies, sessionCookie)

	// A code works once, also with the cookie that began it.
	pending := begun(attacker)[0]
	require.Equal(t, loggedIn, attacker.Finish(t, callback))
	copied := signintest.NewBrowser(s)
	copied.Cookies[pending.Name] = pending
	assert.Equal(t, refusedWith("failed"), copied.Finish(t, callback))

	// The answer of one provider at the callback of another.
	b := signintest.NewBrowser(s)
	mixed := strings.Replace(s.main.SignIn(t, b.Start(t, s.main, "/"), admins), "/callback/main", "/callback/other", 1)
	assert.Equal(t, strings.Replace(refusedWith("expired"), "main", "other", 1), b.Finish(t, mixed))
	assert.NotContains(t, b.Cookies, sessionCookie)
	assert.Zero(t, s.other.Requests("/token"), "it never learns the code")

	// Cookies that aren't from here.
	for _, value := range []string{"", "x", "e30", pending.Value[:20], pending.Value + "A"} {
		b := signintest.NewBrowser(s)
		b.Cookies[pending.Name] = &http.Cookie{Name: pending.Name, Value: value}
		assert.Equal(t, refusedWith("expired"), b.Finish(t, callback))
	}
	assert.NotContains(t, pending.Value, "/")
}

// TestSignIn_Tabs signs in from several tabs of a browser at once.
func TestSignIn_Tabs(t *testing.T) {
	s := newSignedIn(t)
	b := signintest.NewBrowser(s)
	first := s.main.SignIn(t, b.Start(t, s.main, "/first"), admins)
	second := s.other.SignIn(t, b.Start(t, s.other, "/second"), admins)
	third := s.main.SignIn(t, b.Start(t, s.main, "/third"), admins)
	require.Len(t, begun(b), 3)
	stranger := s.main.SignIn(t, signintest.NewBrowser(s).Start(t, s.main, "/"), admins)
	assert.Equal(t, refusedWith("expired"), b.Finish(t, stranger))
	s.main.Set(func(p *signintest.Provider) { p.Down = true })
	assert.Equal(t, refusedWith("failed"), b.Finish(t, third))
	s.main.Set(func(p *signintest.Provider) { p.Down = false })
	require.Len(t, begun(b), 2, "one that fails doesn't end the others")
	assert.Equal(t, signintest.PublicURL+"/second", b.Finish(t, second))
	assert.Equal(t, signintest.PublicURL+"/first", b.Finish(t, first))
	assert.Len(t, b.Cookies, 1)
	assert.Equal(t, "admin", s.session(b).Caller.Role)

	// There is a limit for their number and their size, and the newest stay.
	size := func() (n int) {
		for _, c := range b.Cookies {
			n += len(c.Name) + len(c.Value)
		}
		return n
	}
	junk := loginCookies + "junk"
	b.Cookies[junk] = &http.Cookie{Name: junk, Value: "x"}
	locations := make([]string, 0, 17)
	for range 12 {
		locations = append(locations, b.Start(t, s.main, "/"))
		assert.LessOrEqual(t, len(begun(b)), 5)
	}
	assert.NotContains(t, b.Cookies, junk)
	assert.Len(t, begun(b), 5)
	assert.Equal(t, refusedWith("expired"), b.Finish(t, s.main.SignIn(t, locations[6], admins)))
	assert.Equal(t, loggedIn, b.Finish(t, s.main.SignIn(t, locations[7], admins)))
	assert.Equal(t, loggedIn, b.Finish(t, s.main.SignIn(t, locations[11], admins)))
	long := "/?" + strings.Repeat("&", 1998)
	for range 5 {
		location := b.Start(t, s.main, long)
		assert.Less(t, size(), 6000, "proxies take these cookies")
		for _, c := range begun(b) {
			assert.Less(t, len(c.Name)+len(c.Value), 4000, "browsers take this cookie")
		}
		locations = append(locations, location)
	}
	assert.Equal(t, signintest.PublicURL+long, b.Finish(t, s.main.SignIn(t, locations[len(locations)-1], admins)))
}

// TestSignIn_Logout signs out when the identity provider can't be told who it is.
func TestSignIn_Logout(t *testing.T) {
	s := newSignedIn(t)
	logout := func(server http.Handler, b *signintest.Browser) string {
		t.Helper()
		value := b.Cookies[sessionCookie].Value
		b.Handler = server
		rec := b.Send(http.MethodPost, "/api/v2/auth/logout", "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Empty(t, b.Cookies)
		cookie := map[string]string{"Cookie": sessionCookie + "=" + value}
		assert.Equal(t, http.StatusUnauthorized, do(s, http.MethodGet, "/api/v2/server-info", cookie, "").Code)
		var out apiv2.LogoutResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		if out.RedirectTo == nil {
			return ""
		}
		u, err := url.Parse(*out.RedirectTo)
		require.NoError(t, err)
		assert.Equal(t, signintest.PublicURL+"/sign-in", u.Query().Get("post_logout_redirect_uri"))
		assert.LessOrEqual(t, len(*out.RedirectTo), 4000)
		if hint := u.Query().Get("id_token_hint"); hint != "" {
			return hint
		}
		return "no hint"
	}
	alice := s.as(admins)
	token := s.main.Issued()
	bob := s.as(map[string]any{"sub": "bob"})
	assert.Equal(t, token, logout(s, alice), "each session has its own")
	bobs := s.main.Issued()

	// A server that has just started has asked no identity provider yet.
	restarted := newGuardedOn(t, s.db, &s.settings, nil)
	assert.Equal(t, bobs, logout(restarted, bob))

	short := s.as(map[string]any{"sub": "bob", "exp": now() - 30})
	assert.Equal(t, s.main.Issued(), logout(s, short), "one that has expired still says who it is")
	for _, length := range []int{2000, 3000, 20000} {
		long := s.as(map[string]any{"sub": "bob", "picture": strings.Repeat("p", length)})
		want := "no hint"
		if length == 2000 {
			want = s.main.Issued()
		}
		assert.Equal(t, want, logout(s, long), length)
	}

	missing, other := s.as(admins), s.as(map[string]any{"sub": "bob"})
	_, err := s.db.Exec(t.Context(), "UPDATE sessions SET id_token = NULL WHERE user_id = $1",
		*s.session(missing).Caller.Subject.ID)
	require.NoError(t, err)
	assert.Equal(t, "no hint", logout(s, missing))
	_, err = s.db.Exec(t.Context(), "UPDATE sessions SET id_token = (SELECT id_token FROM sessions WHERE user_id = $1)",
		*s.session(other).Caller.Subject.ID)
	require.NoError(t, err)

	mallory := s.as(map[string]any{"sub": "mallory"})
	_, err = s.db.Exec(t.Context(),
		"UPDATE sessions SET id_token = (SELECT id_token FROM sessions WHERE user_id = $1) WHERE user_id = $2",
		*s.session(other).Caller.Subject.ID, *s.session(mallory).Caller.Subject.ID)
	require.NoError(t, err)
	assert.Equal(t, "no hint", logout(s, mallory), "the token of another session can't be read")

	s.settings.Write(t, "cookie-key", strings.Repeat("n", 32))
	assert.Equal(t, "no hint", logout(newGuardedOn(t, s.db, &s.settings, nil), other), "the key has changed")

	last := s.as(admins)
	s.main.Set(func(p *signintest.Provider) { p.Down = true })
	assert.Empty(t, logout(newGuardedOn(t, s.db, &s.settings, nil), last), "nobody knows where to go")
	var left int
	require.NoError(t, s.db.Query(t.Context(), scanInto(&left), "SELECT count(*) FROM sessions"))
	assert.Zero(t, left, "the tokens have gone with their sessions")
}

// TestAttack_IDToken has a provider, or somebody between it and Sartor, that sends another token.
func TestAttack_IDToken(t *testing.T) {
	s := newSignedIn(t)
	stranger := signintest.NewKey(t)
	public := publicPEM(t, s.main)
	changed := func(name string, value any) func(map[string]any) string {
		return func(claims map[string]any) string {
			claims = maps.Clone(claims)
			if claims[name] = value; value == nil {
				delete(claims, name)
			}
			return signintest.SignWith(s.main.Key, "first", claims)
		}
	}
	part := func(v any) string { return encodePart(t, v) }
	unsigned := func(algorithm string) func(map[string]any) string {
		return func(c map[string]any) string { return part(map[string]any{"alg": algorithm}) + "." + part(c) + "." }
	}
	for name, sign := range map[string]func(map[string]any) string{
		"no signature":      unsigned("none"),
		"none in capitals":  unsigned("NONE"),
		"HMAC":              func(c map[string]any) string { return signintest.SignHMAC(public, "first", c) },
		"another key":       func(c map[string]any) string { return signintest.SignWith(stranger, "first", c) },
		"unknown kid":       func(c map[string]any) string { return signintest.SignWith(stranger, "unknown", c) },
		"key in the header": func(c map[string]any) string { return signintest.SignWithOwnKey(stranger, c) },
		"changed after signing": func(c map[string]any) string {
			parts := strings.Split(signintest.SignWith(s.main.Key, "first", c), ".")
			c = maps.Clone(c)
			c["sub"] = "root"
			return parts[0] + "." + part(c) + "." + parts[2]
		},
		"not a token":            func(map[string]any) string { return "x" },
		"another issuer":         changed("iss", s.other.URL),
		"no issuer":              changed("iss", nil),
		"issuer with a slash":    changed("iss", s.main.URL+"/"),
		"another audience":       changed("aud", "other-app"),
		"no audience":            changed("aud", nil),
		"several audiences":      changed("aud", []string{"sartor", "other-app"}),
		"another party":          changed("azp", "other-app"),
		"another nonce":          changed("nonce", "x"),
		"no nonce":               changed("nonce", nil),
		"expired":                changed("exp", now()-90),
		"no expiry":              changed("exp", nil),
		"issued in the future":   changed("iat", now()+90),
		"valid in the future":    changed("nbf", now()+90),
		"no subject":             changed("sub", nil),
		"empty subject":          changed("sub", ""),
		"subject isn't a text":   changed("sub", 7),
		"very long subject":      changed("sub", strings.Repeat("a", 256)),
		"subject with a newline": changed("sub", "a\nb"),
	} {
		s.main.Set(func(p *signintest.Provider) { p.Sign = sign })
		b := signintest.NewBrowser(s)
		assert.Equal(t, refusedWith("failed"), b.SignIn(t, s.main, admins), name)
		assert.Empty(t, b.Cookies, name)
	}
	for name, sign := range map[string]func(map[string]any) string{
		"expired within the tolerance":  changed("exp", now()-45),
		"the clock is a bit ahead":      changed("iat", now()+45),
		"valid soon":                    changed("nbf", now()+45),
		"party is Sartor":               changed("azp", "sartor"),
		"a list with only one audience": changed("aud", []string{"sartor"}),
	} {
		s.main.Set(func(p *signintest.Provider) { p.Sign = sign })
		assert.Equal(t, loggedIn, signintest.NewBrowser(s).SignIn(t, s.main, admins), name)
	}
	var users int
	require.NoError(t, s.db.Query(t.Context(), scanInto(&users), "SELECT count(*) FROM users"))
	assert.Equal(t, 1, users)
}

// TestAttack_UnknownKeys sends thousands of tokens, each with a key that nobody knows.
func TestAttack_UnknownKeys(t *testing.T) {
	s := newSignedIn(t)
	stranger := signintest.NewKey(t)
	one := signintest.SignWith(stranger, "KID", map[string]any{"iss": s.main.URL, "aud": "sartor", "sub": "alice"})
	for i := range 3000 {
		header := encodePart(t, map[string]any{"alg": "RS256", "kid": fmt.Sprint(i)})
		token := header + one[strings.Index(one, "."):]
		require.Equal(t, http.StatusUnauthorized, do(s, http.MethodGet, "/api/v2/clusters", bearer(token), "").Code)
	}
	for _, path := range []string{"/keys", "/.well-known/openid-configuration", "/token"} {
		assert.Zero(t, s.main.Requests(path), path)
	}
	b := signintest.NewBrowser(s)
	for range 100 {
		b.Send(http.MethodGet, "/api/v2/auth/callback/main?code=x&state=y&iss="+url.QueryEscape(s.main.URL), "")
	}
	assert.Zero(t, s.main.Requests("/token"))
	assert.Zero(t, s.main.Requests("/.well-known/openid-configuration"))
}

// TestAttack_SamePerson has somebody with the name and email, or a group with the name, of another one.
func TestAttack_SamePerson(t *testing.T) {
	s := newSignedIn(t)
	alice := s.as(admins)
	id := *s.session(alice).Caller.Subject.ID
	s.rule(alice, "shop", `{"role": "operator", "subject": {"type": "group", "provider": "main", "id": "shop"}}`)
	s.rule(alice, "alice", fmt.Sprintf(`{"role": "operator", "subject": {"type": "person", "id": %q}}`, id))

	twin := signintest.NewBrowser(s)
	claims := maps.Clone(admins)
	claims["groups"] = []string{signintest.AdminGroup, "shop"}
	require.Equal(t, loggedIn, twin.SignIn(t, s.other, claims))
	caller := s.session(twin).Caller
	assert.NotEqual(t, id, *caller.Subject.ID, "the same subject at another provider is somebody else")
	assert.Equal(t, "none", caller.Role)

	next := maps.Clone(admins)
	next["sub"], next["groups"] = "alice-2", []string{"others"}
	assert.Equal(t, "none", s.session(s.as(next)).Caller.Role, "somebody new with the old name and email")

	for _, body := range []string{
		`{"role": "viewer", "subject": {"type": "group", "id": "shop"}}`,
		`{"role": "viewer", "subject": {"type": "group", "provider": "none", "id": "shop"}}`,
		`{"role": "viewer", "subject": {"type": "group", "provider": "main", "id": ""}}`,
		`{"role": "viewer", "subject": {"type": "person", "id": "alice@example.com"}}`,
		fmt.Sprintf(`{"role": "viewer", "subject": {"type": "person", "provider": "other", "id": %q}}`, id),
		`{"role": "viewer", "subject": {"type": "everybody", "id": "x"}}`,
	} {
		assert.Equal(t, http.StatusBadRequest, alice.Send(http.MethodPut, "/api/v2/access-rules/x", body).Code, body)
	}
	assert.Equal(t, http.StatusOK, alice.Send(http.MethodGet, "/api/v2/access-rules/alice", "").Code)
}

// TestAttack_Scripts puts HTML and line breaks wherever a provider can.
func TestAttack_Scripts(t *testing.T) {
	s := newSignedIn(t)
	const script = "<script>alert(1)</script>"
	alice := s.as(map[string]any{"sub": script, "name": script + "\r\nSet-Cookie: a=b\u202e", "email": script,
		"preferred_username": script, "groups": []string{signintest.AdminGroup, script, "a\nb", ""}})
	caller := s.session(alice).Caller
	assert.Equal(t, script+"Set-Cookie: a=b", caller.Subject.Name)
	assert.Equal(t, []string{script, signintest.AdminGroup}, *caller.Groups)
	for _, path := range []string{"/api/v2/auth/session", "/api/v2/users", "/api/v2/audit-events"} {
		rec := alice.Send(http.MethodGet, path, "")
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"), path)
		assert.NotContains(t, rec.Body.String(), "<script>", "%s: JSON has it escaped", path)
	}

	b := signintest.NewBrowser(s)
	u, err := url.Parse(b.Start(t, s.main, "/"))
	require.NoError(t, err)
	answer := url.Values{"state": {u.Query().Get("state")}, "iss": {s.main.URL}, "error": {script},
		"error_description": {script + "\n"}}
	assert.Equal(t, refusedWith("failed"), b.Finish(t, "/api/v2/auth/callback/main?"+answer.Encode()))
	u, err = url.Parse(b.Start(t, s.main, "/"))
	require.NoError(t, err)
	answer.Set("state", u.Query().Get("state"))
	answer.Set("error", "access_denied")
	assert.Equal(t, refusedWith("denied"), b.Finish(t, "/api/v2/auth/callback/main?"+answer.Encode()))
}

// TestAttack_RecoveryKey guesses the key, and uses it after it was removed.
func TestAttack_RecoveryKey(t *testing.T) {
	s := newSignedIn(t)
	right := signintest.RandomKey("recovery")
	b := signintest.NewBrowser(s)
	try := func(key string) *httptest.ResponseRecorder {
		return b.Send(http.MethodPost, "/api/v2/auth/recovery", fmt.Sprintf(`{"key": %q}`, key))
	}
	assert.Equal(t, http.StatusNotFound, try(right).Code)
	assert.False(t, s.session(b).SignIn.Recovery)
	s.settings.Write(t, "recovery-key", right+"\n")
	assert.True(t, s.session(b).SignIn.Recovery)

	require.Equal(t, http.StatusNoContent, try(right).Code)
	caller := s.session(b).Caller
	assert.Equal(t, "admin", caller.Role)
	assert.Equal(t, "recovery", *caller.Credential)
	assert.Nil(t, caller.Subject.ID)
	assert.Equal(t, http.StatusOK, b.Send(http.MethodGet, "/api/v2/users", "").Code)
	rec := b.Send(http.MethodPost, "/api/v2/auth/tokens", `{"name": "x"}`)
	assert.Equal(t, auth.CodeSessionRequired, codeOf(rec))

	wrong := right[:39] + "x"
	for range 5 {
		assert.Equal(t, auth.CodeRecoveryKeyInvalid, codeOf(try(wrong)))
	}
	b2 := signintest.NewBrowser(newGuardedOn(t, s.db, &s.settings, testKeys))
	rec = b2.Send(http.MethodPost, "/api/v2/auth/recovery", fmt.Sprintf(`{"key": %q}`, wrong))
	assert.Equal(t, http.StatusTooManyRequests, rec.Code, "also at another server")
	assert.Equal(t, http.StatusTooManyRequests, try(right+"x").Code)
	assert.NotNil(t, s.session(b).Caller)
	attempts := func() (n int) {
		require.NoError(t, s.db.Query(t.Context(), scanInto(&n), "SELECT count(*) FROM recovery_attempts"))
		return n
	}
	for range 7 {
		require.Equal(t, http.StatusNoContent, try(right).Code, "the right key always works")
	}
	assert.Equal(t, 5, attempts(), "only wrong keys count, up to the limit")
	for _, at := range []string{"now() - interval '61 seconds'", "now() + interval '1 hour'"} {
		_, err := s.db.Exec(t.Context(), "DELETE FROM recovery_attempts WHERE at > now()")
		require.NoError(t, err)
		_, err = s.db.Exec(t.Context(), "UPDATE recovery_attempts SET at = "+at)
		require.NoError(t, err)
		assert.Equal(t, auth.CodeRecoveryKeyInvalid, codeOf(try(wrong)), at)
		assert.Equal(t, http.StatusNoContent, try(right).Code, at)
	}

	s.settings.Write(t, "recovery-key", signintest.RandomKey("another"))
	assert.Nil(t, s.session(b).Caller, "the session ends with a new key")
	require.Equal(t, http.StatusNoContent, try(signintest.RandomKey("another")).Code)
	s.settings.Remove(t, "recovery-key")
	assert.Nil(t, s.session(b).Caller, "and without one")
	assert.Equal(t, http.StatusNotFound, try(right).Code)
	for _, weak := range []string{"short", strings.Repeat("k", 40), strings.Repeat("a1", 20), "change-me-before-you-use-this-key-please"} {
		s.settings.Write(t, "recovery-key", weak)
		rec := try(weak)
		assert.Equal(t, http.StatusNotFound, rec.Code, weak)
		assert.NotContains(t, rec.Body.String(), s.settings.Dir)
		assert.False(t, s.session(b).SignIn.Recovery)
	}

	recovered := s.events(audit.Query{Action: string(audit.SessionRecover)})
	require.Len(t, recovered, 11)
	assert.Equal(t, actor.Recovery, recovered[0].Actor.Kind)
}

// TestAttack_FillTheLog fails to sign in again and again, from many addresses.
func TestAttack_FillTheLog(t *testing.T) {
	s := newSignedIn(t)
	for i := range 2000 {
		address := fmt.Sprintf("192.0.2.%d", i%200)
		if i%2 == 0 {
			address = fmt.Sprintf("2001:db8::%x", i) // One network, so one person.
		}
		do(s, http.MethodGet, "/api/v2/auth/callback/main?state=x", map[string]string{"X-Forwarded-For": address}, "")
	}
	refused := s.events(audit.Query{Action: string(audit.SessionRefused)})
	assert.NotEmpty(t, refused)
	assert.LessOrEqual(t, len(refused), 101)
	var tables int
	require.NoError(t, s.db.Query(t.Context(), scanInto(&tables),
		"SELECT (SELECT count(*) FROM users) + (SELECT count(*) FROM sessions) + (SELECT count(*) FROM recovery_attempts)"))
	assert.Zero(t, tables)
}

// TestSignIn_NoSecrets looks for secrets in the database, the answers and the audit log.
func TestSignIn_NoSecrets(t *testing.T) {
	s := newSignedIn(t)
	alice := s.as(admins)
	pat := s.token(alice, "read").Token
	do(s, http.MethodGet, "/api/v2/server-info", bearer(pat), "")
	signintest.NewBrowser(s).Finish(t, "/api/v2/auth/callback/main?code=the-code&state=x")
	issued := s.main.Issued()
	foreign := signintest.SignWith(signintest.NewKey(t), "first",
		map[string]any{"iss": s.main.URL, "aud": "sartor", "sub": "x"})
	for _, token := range []string{"x", foreign, issued} {
		s.main.Set(func(p *signintest.Provider) { p.Sign = func(map[string]any) string { return token } })
		assert.Equal(t, refusedWith("failed"), signintest.NewBrowser(s).SignIn(t, s.main, admins))
	}
	s.main.Set(func(p *signintest.Provider) { p.Sign = nil })
	s.as(map[string]any{"sub": "bob"}).Send(http.MethodPost, "/api/v2/auth/logout", "")
	texts := alice.Send(http.MethodGet, "/api/v2/audit-events", "").Body.String() + alice.Send(http.MethodGet,
		"/api/v2/users", "").Body.String() +
		alice.Send(http.MethodGet, "/api/v2/auth/tokens", "").Body.String()
	for _, table := range []string{"users", "sessions", "personal_tokens", "audit_events", "server_settings"} {
		require.NoError(t, s.db.Query(t.Context(), func(rows pgx.Rows) error {
			var row string
			err := rows.Scan(&row)
			texts += row
			return err
		}, "SELECT r::text FROM "+table+" r"))
	}
	for name, secret := range map[string]string{
		"token": pat, "session": alice.Cookies[sessionCookie].Value, "access token": "idp-access-token",
		"refresh token": "idp-refresh-token",
		"ID token":      issued, "ID token as bytes": hex.EncodeToString([]byte(issued)),
		"another ID token": s.main.Issued(), "foreign ID token": foreign,
		"client secret": "client-secret-for-tests", "cookie key": signintest.CookieKey, "code": "the-code",
	} {
		assert.NotContains(t, texts, secret[len(secret)/3:], name)
	}
}

// TestAttack_SignIn_NoEvent has a database that can't store events, so nothing about sessions and
// tokens can change either.
func TestAttack_SignIn_NoEvent(t *testing.T) {
	s := newSignedIn(t)
	s.settings.Write(t, "recovery-key", signintest.RandomKey("recovery"))
	alice, bob := s.as(admins), s.as(map[string]any{"sub": "bob"})
	id := *s.session(bob).Caller.Subject.ID
	token := s.token(alice, "read").PersonalToken.ID
	contents := func() string {
		var all string
		for _, table := range []string{"users", "sessions", "personal_tokens", "audit_events"} {
			var text string
			require.NoError(t, s.db.Query(t.Context(), scanInto(&text),
				"SELECT coalesce(string_agg((to_jsonb(r) - 'last_used_at')::text, ' ' ORDER BY r::text), '') FROM "+table+" r"))
			all += table + text
		}
		return all
	}
	tried := map[string]bool{}
	for _, step := range []struct{ operation, method, path, body string }{
		{"createPersonalToken", http.MethodPost, "/auth/tokens", `{"name": "new"}`},
		{"revokePersonalToken", http.MethodDelete, "/auth/tokens/" + token, ""},
		{"endUserSessions", http.MethodDelete, "/users/" + id + "/sessions", ""},
		{"recover", http.MethodPost, "/auth/recovery", `{"key": "` + signintest.RandomKey("recovery") + `"}`},
		{"logout", http.MethodPost, "/auth/logout", ""},
	} {
		tried[step.operation] = true
		_, err := s.db.Exec(t.Context(), `CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql
				AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
			CREATE TRIGGER refuse BEFORE INSERT ON audit_events FOR EACH STATEMENT EXECUTE FUNCTION refuse()`)
		require.NoError(t, err)
		before := contents()
		rec := alice.Send(step.method, "/api/v2"+step.path, step.body)
		assert.Equal(t, http.StatusInternalServerError, rec.Code, "%s: %s", step.operation, rec.Body)
		assert.Empty(t, rec.Result().Cookies(), step.operation)
		if step.operation == "createPersonalToken" {
			callback := s.main.SignIn(t, bob.Start(t, s.main, "/"), map[string]any{"sub": "bob"})
			assert.Equal(t, http.StatusInternalServerError, bob.Send(http.MethodGet,
				strings.TrimPrefix(callback, signintest.PublicURL), "").Code)
		}
		assert.Equal(t, before, contents(), step.operation)
		_, err = s.db.Exec(t.Context(), "DROP TRIGGER refuse ON audit_events")
		require.NoError(t, err)
		rec = alice.Send(step.method, "/api/v2"+step.path, step.body)
		assert.Less(t, rec.Code, 300, "%s: %s", step.operation, rec.Body)
		assert.NotEqual(t, before, contents(), step.operation)
	}
	spec, err := openapi3.NewLoader().LoadFromData(openapi.V2)
	require.NoError(t, err)
	for _, item := range spec.Paths.Map() {
		for method, op := range item.Operations() {
			// finishSAMLLogin changes the same tables and is tested by TestAttack_SAML_NoEvent.
			if method != http.MethodGet && (op.Tags[0] == "sign-in" || op.OperationID == "endUserSessions") &&
				op.OperationID != "finishSAMLLogin" {
				assert.True(t, tried[op.OperationID], "%s isn't tested", op.OperationID)
			}
		}
	}
}

// TestSignIn_CreatedBy looks at who is kept as the one who did something. Approvals compare these ids.
func TestSignIn_CreatedBy(t *testing.T) {
	s := newSignedIn(t)
	alice := s.as(admins)
	id := *s.session(alice).Caller.Subject.ID
	token := s.token(alice, "write").Token
	require.Equal(t, http.StatusCreated, alice.Send(http.MethodPut, "/api/v2/policies/session", `{"priority": 77}`).Code)
	require.Equal(t, http.StatusCreated, do(s, http.MethodPut, "/api/v2/policies/token", bearer(token),
		`{"priority": 78}`).Code)
	for _, name := range []string{"session", "token"} {
		var p apiv2.Policy
		require.NoError(t, json.Unmarshal(alice.Send(http.MethodGet, "/api/v2/policies/"+name, "").Body.Bytes(), &p))
		assert.Equal(t, actor.Person, p.CreatedBy.Kind, name)
		assert.Equal(t, id, p.CreatedBy.ID, name)
	}
	var owner string
	require.NoError(t, s.db.Query(t.Context(), scanInto(&owner), "SELECT user_id FROM personal_tokens"))
	assert.Equal(t, id, owner)
}

// TestAttack_Cookies_Secure looks at every cookie that the server sets or removes. Only a server that people
// open on their own computer sends one without HTTPS, and no other address can be set without it.
func TestAttack_Cookies_Secure(t *testing.T) {
	const local = "http://localhost:8080"
	for address, secure := range map[string]bool{signintest.PublicURL: true, local: false} {
		t.Run(address, func(t *testing.T) {
			main := signintest.NewProvider(t, "main")
			settings := signintest.NewSettings(t, main)
			settings.WriteFile(t, strings.Replace(signintest.Config(main), signintest.PublicURL, address, 1))
			key := signintest.RandomKey("recovery")
			settings.Write(t, "recovery-key", key)
			b := signintest.NewBrowser(newGuardedWith(t, &settings))
			check := func(step string, rec *httptest.ResponseRecorder) {
				t.Helper()
				require.Less(t, rec.Code, 400, "%s: %s", step, rec.Body)
				require.NotEmpty(t, rec.Result().Cookies(), step)
				for _, c := range rec.Result().Cookies() {
					assert.Equal(t, secure, c.Secure, "%s: %s", step, c.Name)
					assert.Equal(t, secure, strings.HasPrefix(c.Name, "__Host-"), "%s: %s", step, c.Name)
					assert.True(t, c.HttpOnly && c.SameSite == http.SameSiteLaxMode && c.Domain == "", "%s: %s", step, c.Name)
				}
			}
			start := func() string {
				rec := b.Send(http.MethodGet, "/api/v2/auth/login/main", "")
				check("start", rec)
				return strings.TrimPrefix(main.SignIn(t, rec.Header().Get("Location"), admins), address)
			}
			check("finish", b.Send(http.MethodGet, start(), "", "Sec-Fetch-Site", "cross-site"))
			check("refused", b.Send(http.MethodGet, start()+"&error=access_denied", "", "Sec-Fetch-Site", "cross-site"))
			check("log out", b.Send(http.MethodPost, "/api/v2/auth/logout", ""))
			check("recover", b.Send(http.MethodPost, "/api/v2/auth/recovery", `{"key": "`+key+`"}`))
		})
	}
	settings := signintest.NewSettings(t, signintest.NewProvider(t, "main"))
	content := signintest.Config(signintest.NewProvider(t, "main"))
	for _, address := range []string{"http://sartor.example.com", "http://localhost.example.com", "http://127.0.0.1.example.com", "http://192.0.2.1", "//localhost"} {
		settings.WriteFile(t, strings.Replace(content, signintest.PublicURL, address, 1))
		_, err := (&signInFlags{config: settings.File, secrets: settings.Dir}).start(databasetest.New(t), nil, logr.Discard())
		assert.ErrorContains(t, err, "publicURL", address)
	}
}
