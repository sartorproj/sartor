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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

// keycloakURL names the variable with the address of a Keycloak that has imported
// internal/signin/testdata/keycloak-realm.json.
const keycloakURL = "SARTOR_TEST_KEYCLOAK_URL"

var formAction = regexp.MustCompile(`<form[^>]* action="([^"]+)"`)

// keycloakBrowser has the cookies of Keycloak, and follows none of the redirects.
func keycloakBrowser(t *testing.T) *http.Client {
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request,
		[]*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func visit(t *testing.T, client *http.Client, location string) (*http.Response, string) {
	t.Helper()
	get, err := http.NewRequestWithContext(t.Context(), http.MethodGet, location, nil)
	require.NoError(t, err)
	resp, err := client.Do(get)
	require.NoError(t, err)
	page, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp, string(page)
}

// TestIDPToken_Keycloak has a client that gets its tokens from a real identity provider.
func TestIDPToken_Keycloak(t *testing.T) {
	address := os.Getenv(keycloakURL)
	if address == "" {
		t.Skip(keycloakURL + " is not set")
	}
	issuer := strings.TrimSuffix(address, "/") + "/realms/sartor"
	provider := &signintest.Provider{ID: "main"}
	settings := signintest.NewSettings(t, provider)
	settings.Write(t, "main-scim-token", signintest.SCIMToken("main"))
	settings.WriteFile(t, fmt.Sprintf(`publicURL: http://localhost:8080
adminGroup: {provider: main, id: admins}
providers:
  - id: main
    type: oidc
    issuer: %q
    clientID: sartor
    clientSecretFile: main-client-secret
    scim: {enabled: true, tokenFiles: [main-scim-token]}
mcp: {provider: main, scope: sartor}
`, issuer))
	s := &provisioned{&signedIn{guarded: newGuardedWith(t, &settings), settings: settings}}
	token := func(scope string) string {
		form := url.Values{"grant_type": {"password"}, "client_id": {"mcp-client"}, "username": {"alice"},
			"password": {"alice"},
			"scope":    {scope}}
		post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, issuer+"/protocol/openid-connect/token",
			strings.NewReader(form.Encode()))
		require.NoError(t, err)
		post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := http.DefaultClient.Do(post)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out struct {
			AccessToken string `json:"access_token"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		require.NotEmpty(t, out.AccessToken)
		return out.AccessToken
	}
	first := token("openid sartor")
	s.invalid(first, "SCIM hasn't sent her")
	parts := strings.Split(first, ".")
	require.Len(t, parts, 3)
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims struct{ Sub string }
	require.NoError(t, json.Unmarshal(payload, &claims))
	id := s.user(claims.Sub)
	s.group("Admins", "admins", id)

	srv := httptest.NewServer(s)
	defer srv.Close()
	valid := token("openid sartor")
	s.works(valid)
	assert.Equal(t, "admin", s.caller(bearer(valid)).Role)
	session, err := connect(t, srv.URL+mcpPath, bearer(valid))
	require.NoError(t, err)
	assert.Contains(t, listToolNames(t, session), applyTool)
	s.invalid(token("openid"), "without the scope it isn't for Sartor")
	require.Equal(t, http.StatusOK, s.patch("/Users/"+id, `{"op": "replace", "path": "active", "value": false}`).Code)
	s.invalid(valid)
	s.invalid(token("openid sartor"))
}

// TestSignIn_Keycloak signs in at a real identity provider.
func TestSignIn_Keycloak(t *testing.T) {
	address := os.Getenv(keycloakURL)
	if address == "" {
		t.Skip(keycloakURL + " is not set")
	}
	issuer := strings.TrimSuffix(address, "/") + "/realms/sartor"
	provider := &signintest.Provider{ID: "main"}
	settings := signintest.NewSettings(t, provider)
	settings.WriteFile(t, fmt.Sprintf(`publicURL: http://localhost:8080
adminGroup: {provider: main, id: platform-admins}
providers:
  - {id: main, name: Keycloak, type: oidc, issuer: %q, clientID: sartor, clientSecretFile: main-client-secret}
`, issuer))
	g := newGuardedWith(t, &settings)

	// login types the name and the password, and returns the way back to Sartor.
	login := func(client *http.Client, location, name string) string {
		resp, page := visit(t, client, location)
		require.Equal(t, http.StatusOK, resp.StatusCode, page)
		action := formAction.FindStringSubmatch(page)
		require.NotNil(t, action, page)
		form := url.Values{"username": {name}, "password": {name}}
		post, err := http.NewRequestWithContext(t.Context(), http.MethodPost, html.UnescapeString(action[1]),
			strings.NewReader(form.Encode()))
		require.NoError(t, err)
		post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err = client.Do(post)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusFound, resp.StatusCode)
		return resp.Header.Get("Location")
	}
	ids := map[string]string{}
	for name, want := range map[string]struct {
		role   string
		groups []string
		reason string
	}{
		"alice": {role: "admin", groups: []string{"platform-admins"}},
		"bob":   {role: "none", groups: []string{"shop"}, reason: "no_matching_rule"},
		"carol": {role: "none", reason: "no_groups"},
	} {
		b := signintest.NewBrowser(g)
		client := keycloakBrowser(t)
		callback := login(client, b.Start(t, provider, "/workloads"), name)
		require.Equal(t, "http://localhost:8080/workloads", b.Finish(t, callback), name)
		assert.Equal(t, "http://localhost:8080/sign-in?error=expired&provider=main", b.Finish(t, callback), "it works once")

		var session apiv2.Session
		require.NoError(t, json.Unmarshal(b.Send(http.MethodGet, "/api/v2/auth/session", "").Body.Bytes(), &session))
		require.NotNil(t, session.Caller, name)
		assert.Equal(t, want.role, session.Caller.Role, name)
		assert.Equal(t, name+"@example.com", *session.Caller.Subject.Email)
		if want.groups != nil {
			assert.Equal(t, want.groups, *session.Caller.Groups)
		}
		if want.reason != "" {
			assert.Equal(t, want.reason, session.Caller.NoAccess.Code, name)
		}
		ids[*session.Caller.Subject.ID] = name

		var out apiv2.LogoutResult
		require.NoError(t, json.Unmarshal(b.Send(http.MethodPost, "/api/v2/auth/logout", "").Body.Bytes(), &out))
		resp, page := visit(t, client, b.Start(t, provider, "/"))
		require.Equal(t, http.StatusFound, resp.StatusCode, "%s is still signed in at Keycloak: %s", name, page)
		withoutHint, err := url.Parse(*out.RedirectTo)
		require.NoError(t, err)
		q := withoutHint.Query()
		q.Del("id_token_hint")
		withoutHint.RawQuery = q.Encode()
		resp, _ = visit(t, client, withoutHint.String())
		assert.Equal(t, http.StatusOK, resp.StatusCode, "without the hint Keycloak asks first")
		resp, page = visit(t, client, *out.RedirectTo)
		assert.Equal(t, http.StatusFound, resp.StatusCode, page)
		assert.Equal(t, "http://localhost:8080/sign-in", resp.Header.Get("Location"), "Keycloak asks nothing")
		resp, page = visit(t, client, b.Start(t, provider, "/"))
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Regexp(t, formAction, page, "%s has to sign in again", name)
	}
	assert.Len(t, ids, 3)
}

// TestSAML_Keycloak signs in through a real browser flow against Keycloak as a SAML provider.
func TestSAML_Keycloak(t *testing.T) {
	address := os.Getenv(keycloakURL)
	if address == "" {
		t.Skip(keycloakURL + " is not set")
	}
	issuer := strings.TrimSuffix(address, "/") + "/realms/sartor"
	resp, err := http.Get(issuer + "/protocol/saml/descriptor")
	require.NoError(t, err)
	metadata, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)

	provider := &signintest.Provider{ID: "main"}
	settings := signintest.NewSettings(t, provider)
	settings.Write(t, "main-saml-metadata.xml", string(metadata))
	settings.WriteFile(t, fmt.Sprintf(`publicURL: http://localhost:8080
adminGroup: {provider: main, id: platform-admins}
providers:
  - {id: main, name: "Login with main", type: saml, issuer: %q, saml: {metadataFile: main-saml-metadata.xml}}
`, issuer))
	g := newGuardedWith(t, &settings)
	listener, err := net.Listen("tcp", "127.0.0.1:8080")
	if err != nil {
		t.Skipf("port 8080 is taken: %v", err)
	}
	srv := &http.Server{Handler: g.Handler}
	go func() { _ = srv.Serve(listener) }()
	defer func() { _ = srv.Close() }()

	client := keycloakBrowser(t)
	send := func(method, target string, form url.Values) (*http.Response, string) {
		t.Helper()
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req, err := http.NewRequestWithContext(t.Context(), method, target, body)
		require.NoError(t, err)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		got, err := client.Do(req)
		require.NoError(t, err)
		page, err := io.ReadAll(got.Body)
		require.NoError(t, err)
		require.NoError(t, got.Body.Close())
		return got, string(page)
	}

	resp, _ = send(http.MethodGet, "http://localhost:8080/api/v2/auth/login/main?return=/workloads", nil)
	require.Equal(t, http.StatusFound, resp.StatusCode)
	resp, page := send(http.MethodGet, resp.Header.Get("Location"), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, "Keycloak shows its sign-in page")
	form, _ := samlFields(page)
	action := html.UnescapeString(formAction.FindStringSubmatch(page)[1])
	form.Set("username", "alice")
	form.Set("password", "alice")
	resp, page = send(http.MethodPost, action, form)
	require.Equal(t, http.StatusOK, resp.StatusCode, "Keycloak answers the sign-in")
	fields, acs := samlFields(page)
	require.NotEmpty(t, fields.Get("SAMLResponse"), "Keycloak sends an answer to Sartor: %s", page)
	require.NotEmpty(t, acs)
	resp, _ = send(http.MethodPost, html.UnescapeString(acs), fields)
	require.Equal(t, http.StatusFound, resp.StatusCode)
	require.Equal(t, "http://localhost:8080/workloads", resp.Header.Get("Location"), "the answer counts")

	resp, page = send(http.MethodGet, "http://localhost:8080/api/v2/auth/session", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var session apiv2.Session
	require.NoError(t, json.Unmarshal([]byte(page), &session))
	require.NotNil(t, session.Caller)
	assert.Equal(t, "admin", session.Caller.Role, "Alice is in the admin group at Keycloak")
	assert.Equal(t, "session", *session.Caller.Credential)
}
