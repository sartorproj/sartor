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

// Package signintest has an identity provider for tests, which can also misbehave.
package signintest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/require"
)

const (
	// PublicURL is the address in the settings.
	PublicURL = "https://sartor.example.com"
	// ClientID and clientSecret are those of Sartor at each provider.
	ClientID     = "sartor"
	clientSecret = "client-secret-for-tests"
	// AdminGroup is the one in the settings, at the first provider.
	AdminGroup = "platform-admins"
	// CookieKey is the key for the cookies.
	CookieKey = "a-cookie-key-with-more-than-32-characters"
)

// RandomKey returns what looks like a random key, and is always the same for the same name.
func RandomKey(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

// Provider is an identity provider.
type Provider struct {
	ID, URL string

	mu sync.Mutex
	// All below are changed with Set.
	Key *rsa.PrivateKey
	Kid string
	// Down lets every request fail.
	Down bool
	// Discovery changes what the provider says about itself.
	Discovery func(map[string]any)
	// Sign makes the ID token, instead of a valid one.
	Sign func(claims map[string]any) string
	// Token answers instead of the token endpoint, if it isn't nil.
	Token http.HandlerFunc
	// NoIssuer leaves the parameter iss out of the answers.
	NoIssuer bool

	codes    map[string]grant
	issued   string
	requests map[string]int
}

type grant struct {
	challenge, redirect string
	claims              map[string]any
}

// NewKey returns a key to sign with.
func NewKey(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return key
}

// NewProvider starts an identity provider.
func NewProvider(t testing.TB, id string) *Provider {
	t.Helper()
	p := &Provider{ID: id, Key: NewKey(t), Kid: "first", codes: map[string]grant{}, requests: map[string]int{}}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	p.URL = srv.URL
	return p
}

// Set changes the provider.
func (p *Provider) Set(change func(*Provider)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(p)
}

// Requests returns how often a path was asked for.
func (p *Provider) Requests(path string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests[path]
}

// Issued returns the last ID token.
func (p *Provider) Issued() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.issued
}

func (p *Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests[r.URL.Path]++
	if p.Down {
		http.Error(w, "down for maintenance", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var answer any
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		about := map[string]any{
			"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token", "jwks_uri": p.URL + "/keys",
			"end_session_endpoint": p.URL + "/logout", "authorization_response_iss_parameter_supported": !p.NoIssuer,
			"id_token_signing_alg_values_supported": []string{"RS256", "HS256", "none"},
		}
		if p.Discovery != nil {
			p.Discovery(about)
		}
		answer = about
	case "/keys":
		answer = jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &p.Key.PublicKey, KeyID: p.Kid, Algorithm: "RS256", Use: "sig"}}}
	case "/token":
		if p.Token != nil {
			p.Token(w, r)
			return
		}
		answer = p.token(w, r)
	default:
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(answer)
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) any {
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	code := r.PostFormValue("code")
	g, ok := p.codes[code]
	delete(p.codes, code)
	verifier := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if !ok || id != ClientID || secret != clientSecret || g.redirect != r.PostFormValue("redirect_uri") ||
		g.challenge != base64.RawURLEncoding.EncodeToString(verifier[:]) {
		w.WriteHeader(http.StatusBadRequest)
		return map[string]string{"error": "invalid_grant", "error_description": "<script>alert(1)</script>\nsartor_" + strings.Repeat("a", 12) + "_secret"}
	}
	sign := p.Sign
	if sign == nil {
		sign = func(claims map[string]any) string { return SignWith(p.Key, p.Kid, claims) }
	}
	p.issued = sign(g.claims)
	return map[string]any{"access_token": "idp-access-token", "refresh_token": "idp-refresh-token", "token_type": "Bearer", "id_token": p.issued}
}

// SignAs returns a JWT with this type in its header.
func SignAs(kind string, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	options := (&jose.SignerOptions{}).WithHeader("kid", kid)
	if kind != "" {
		options = options.WithType(jose.ContentType(kind))
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, options)
	if err != nil {
		panic(err)
	}
	return signed(signer, claims)
}

// SignWith returns a JWT.
func SignWith(key *rsa.PrivateKey, kid string, claims map[string]any) string {
	return SignAs("JWT", key, kid, claims)
}

// SignWithOwnKey returns a JWT that has the key to check it in its header.
func SignWithOwnKey(key *rsa.PrivateKey, claims map[string]any) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, &jose.SignerOptions{EmbedJWK: true})
	if err != nil {
		panic(err)
	}
	return signed(signer, claims)
}

// SignHMAC returns a JWT whose key is a text that everybody knows.
func SignHMAC(key []byte, kid string, claims map[string]any) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.HS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", kid))
	if err != nil {
		panic(err)
	}
	return signed(signer, claims)
}

func signed(signer jose.Signer, claims map[string]any) string {
	text, err := json.Marshal(claims)
	if err != nil {
		panic(err)
	}
	object, err := signer.Sign(text)
	if err != nil {
		panic(err)
	}
	token, err := object.CompactSerialize()
	if err != nil {
		panic(err)
	}
	return token
}

// SignIn is the visit of a person at the provider. location is where Sartor sent the browser,
// and claims are about the person. It returns where the browser goes back to.
func (p *Provider) SignIn(t testing.TB, location string, claims map[string]any) string {
	t.Helper()
	u, err := url.Parse(location)
	require.NoError(t, err)
	require.Equal(t, p.URL+"/authorize", u.Scheme+"://"+u.Host+u.Path)
	q := u.Query()
	require.Equal(t, "S256", q.Get("code_challenge_method"))
	require.Equal(t, ClientID, q.Get("client_id"))
	require.Equal(t, "code", q.Get("response_type"))
	require.Contains(t, strings.Fields(q.Get("scope")), "openid")
	now := time.Now().Unix()
	all := map[string]any{"iss": p.URL, "aud": ClientID, "sub": "someone", "nonce": q.Get("nonce"), "iat": now, "exp": now + 300}
	maps.Copy(all, claims)
	code := rand.Text()
	p.mu.Lock()
	p.codes[code] = grant{challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), claims: all}
	noIssuer := p.NoIssuer
	p.mu.Unlock()
	answer := url.Values{"code": {code}, "state": {q.Get("state")}, "session_state": {"of the provider"}}
	if !noIssuer {
		answer.Set("iss", p.URL)
	}
	return q.Get("redirect_uri") + "?" + answer.Encode()
}

// Settings are the files of a server.
type Settings struct{ File, Dir string }

// NewSettings writes settings with these providers. The first one has the group of the admins.
func NewSettings(t testing.TB, providers ...*Provider) Settings {
	t.Helper()
	dir := t.TempDir()
	s := Settings{File: filepath.Join(dir, "sign-in.yaml"), Dir: filepath.Join(dir, "secrets")}
	require.NoError(t, os.Mkdir(s.Dir, 0o700))
	s.Write(t, "cookie-key", CookieKey+"\n")
	s.Write(t, "main-client-secret", clientSecret+"\n")
	s.WriteFile(t, Config(providers...))
	return s
}

const (
	// Scope is the one that tokens for MCP need.
	Scope = "sartor"
	// Resource is the address of the MCP server, for which the tokens are.
	Resource = PublicURL + "/mcp"
)

// SCIMToken is the token of the provider with this id.
func SCIMToken(id string) string { return "scim-token-of-the-provider-called-" + id }

// UseSCIM lets these providers, which must be all, send people and groups, and clients of MCP use
// access tokens of the first one.
func (s Settings) UseSCIM(t testing.TB, providers ...*Provider) {
	t.Helper()
	text := Config(providers...)
	for _, p := range providers {
		s.Write(t, p.ID+"-scim-token", SCIMToken(p.ID)+"\n")
		text = strings.Replace(text, "{id: "+p.ID+",", "{scim: {enabled: true, tokenFiles: ["+p.ID+"-scim-token]}, id: "+p.ID+",", 1)
	}
	s.WriteFile(t, text+MCPConfig(providers[0]))
}

// MCPConfig returns the part of the settings for access tokens of p.
func MCPConfig(p *Provider) string {
	return fmt.Sprintf("mcp: {provider: %s, scope: %s}\n", p.ID, Scope)
}

// AccessToken returns one that a client of MCP got from the provider. claims are added, and those that
// are nil are removed.
func (p *Provider) AccessToken(claims map[string]any) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now().Unix()
	all := map[string]any{"iss": p.URL, "aud": Resource, "sub": "someone", "iat": now, "exp": now + 300, "azp": "some-client", "scope": "openid " + Scope}
	maps.Copy(all, claims)
	maps.DeleteFunc(all, func(_ string, v any) bool { return v == nil })
	return SignWith(p.Key, p.Kid, all)
}

// Config returns the text of the settings.
func Config(providers ...*Provider) string {
	var text strings.Builder
	_, _ = fmt.Fprintf(&text, "publicURL: %s\nadminGroup: {provider: %s, id: %s}\nproviders:\n", PublicURL, providers[0].ID, AdminGroup)
	for _, p := range providers {
		_, _ = fmt.Fprintf(&text, "  - {id: %s, name: %q, type: oidc, issuer: %q, clientID: %s, clientSecretFile: main-client-secret}\n",
			p.ID, "Login with "+p.ID, p.URL, ClientID)
	}
	return text.String()
}

// Write writes a file with a secret.
func (s Settings) Write(t testing.TB, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(s.Dir, name), []byte(content), 0o600))
}

// WriteFile writes the settings.
func (s Settings) WriteFile(t testing.TB, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(s.File, []byte(content), 0o600))
}

// Remove removes a file with a secret.
func (s Settings) Remove(t testing.TB, name string) {
	t.Helper()
	require.NoError(t, os.Remove(filepath.Join(s.Dir, name)))
}

// Browser keeps cookies and follows none of the redirects. A page of Sartor sends its requests.
type Browser struct {
	http.Handler
	Cookies map[string]*http.Cookie
}

// NewBrowser returns one that uses h, which is behind PublicURL.
func NewBrowser(h http.Handler) *Browser {
	return &Browser{Handler: h, Cookies: map[string]*http.Cookie{}}
}

// Send sends a request. headers are names and values.
func (b *Browser) Send(method, target, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	for i := 0; i < len(headers); i += 2 {
		if headers[i+1] == "" {
			r.Header.Del(headers[i])
		} else {
			r.Header.Set(headers[i], headers[i+1])
		}
	}
	for _, c := range b.Cookies {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	rec := httptest.NewRecorder()
	b.ServeHTTP(rec, r)
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(b.Cookies, c.Name)
		} else {
			b.Cookies[c.Name] = c
		}
	}
	return rec
}

// SignIn signs somebody in at p and returns where the browser goes then.
func (b *Browser) SignIn(t testing.TB, p *Provider, claims map[string]any) string {
	t.Helper()
	return b.Finish(t, p.SignIn(t, b.Start(t, p, "/"), claims))
}

// Start begins a sign-in and returns where the provider is.
func (b *Browser) Start(t testing.TB, p *Provider, back string) string {
	t.Helper()
	rec := b.Send(http.MethodGet, "/api/v2/auth/login/"+p.ID+"?return="+url.QueryEscape(back), "", "Sec-Fetch-Site", "same-origin")
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	return rec.Header().Get("Location")
}

// Finish follows the way back from the provider.
func (b *Browser) Finish(t testing.TB, callback string) string {
	t.Helper()
	u, err := url.Parse(callback)
	require.NoError(t, err)
	rec := b.Send(http.MethodGet, u.RequestURI(), "", "Sec-Fetch-Site", "cross-site")
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	return rec.Header().Get("Location")
}
