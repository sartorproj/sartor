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

package signin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/crewjam/saml/x/samlsp"
	"golang.org/x/oauth2"
)

const (
	// skew is how much the clocks of the server and an identity provider can differ.
	skew = time.Minute
	// maxAnswer is the largest answer of an identity provider.
	maxAnswer = 1 << 20
	// maxGroups is more than an identity provider sends in a token.
	maxGroups      = 1000
	maxGroup       = 253
	maxSubject     = 255
	maxPersonName  = 200
	providerPeriod = 10 * time.Second
	// discoverAgain is how long the server waits after an identity provider didn't answer, and
	// discoverEvery how long it uses an answer.
	discoverAgain = 5 * time.Second
	discoverEvery = time.Hour
	// logoutPeriod is how long signing out waits for an identity provider.
	logoutPeriod = 3 * time.Second
	// maxLogoutURL is what identity providers take. Some refuse a request whose first line is
	// longer than 4096.
	maxLogoutURL = 4000
)

// Why somebody has no groups.
const (
	NoGroups      = "no_groups"
	TooManyGroups = "too_many_groups"
)

// algorithms are those with a public key. The others would let anybody sign who knows
// that key or none at all.
var algorithms = []string{
	oidc.RS256, oidc.RS384, oidc.RS512, oidc.ES256, oidc.ES384, oidc.ES512, oidc.PS256, oidc.PS384, oidc.PS512, oidc.EdDSA,
}

// provider is an identity provider that is asked for its addresses when somebody
// needs them, so that the server also works while it is away.
type provider struct {
	ProviderConfig
	callback string
	// samlEntityID and samlACS are the addresses of this server for a provider with type saml.
	samlEntityID, samlACS string
	client                *http.Client
	now                   func() time.Time

	// asking has room for the one that uses the fields below.
	asking chan struct{}
	found  *discovered
	failed error
	since  time.Time

	keys keyCache

	// samlCfg is the configuration for SAML, built once from the metadata. samlMu guards it.
	samlMu  sync.Mutex
	samlCfg *samlsp.Config
}

// discovered is what an identity provider says about itself.
type discovered struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	// logout is where to end a session, or empty, and keys where the keys are.
	logout, keys string
	// namesIssuer means that each of its answers says who it is from.
	namesIssuer bool
}

// limited keeps an identity provider from sending more than Sartor can keep.
type limited struct{ http.RoundTripper }

func (l limited) RoundTrip(r *http.Request) (*http.Response, error) {
	answer, err := l.RoundTripper.RoundTrip(r)
	if err == nil {
		answer.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(answer.Body, maxAnswer), answer.Body}
	}
	return answer, err
}

func newClient() *http.Client {
	return &http.Client{
		Timeout: providerPeriod, Transport: limited{http.DefaultTransport.(*http.Transport).Clone()},
		// The client secret and the code are only for the address in the settings.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func newProvider(c ProviderConfig, publicURL string, client *http.Client, now func() time.Time) *provider {
	return &provider{ProviderConfig: c, callback: publicURL + "/api/v2/auth/callback/" + c.ID,
		samlEntityID: publicURL + "/api/v2/saml/" + c.ID + "/metadata",
		samlACS:      publicURL + "/api/v2/saml/" + c.ID + "/acs", client: client, now: now, asking: make(chan struct{}, 1)}
}

// discover returns what the provider says about itself. While it doesn't answer, what it
// said last counts.
func (p *provider) discover(ctx context.Context) (*discovered, error) {
	select {
	case p.asking <- struct{}{}:
		defer func() { <-p.asking }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	age := p.now().Sub(p.since)
	if p.found != nil && age < discoverEvery || p.failed != nil && age < discoverAgain {
		return p.found, p.failed
	}
	found, err := p.ask(ctx)
	if ctx.Err() != nil {
		return nil, ctx.Err() // It says nothing about the provider.
	}
	p.since = p.now()
	if err != nil && p.found != nil {
		return p.found, nil
	}
	p.found, p.failed = found, err
	return found, err
}

func (p *provider) ask(ctx context.Context) (*discovered, error) {
	// The keys are fetched later with the client in this context.
	about, err := oidc.NewProvider(oidc.ClientContext(ctx, p.client), p.Issuer)
	if err != nil {
		return nil, err
	}
	var more struct {
		Logout      string `json:"end_session_endpoint"`
		Keys        string `json:"jwks_uri"`
		NamesIssuer bool   `json:"authorization_response_iss_parameter_supported"`
	}
	if err := about.Claims(&more); err != nil {
		return nil, err
	}
	endpoint := about.Endpoint()
	for name, address := range map[string]string{
		"authorization_endpoint": endpoint.AuthURL, "token_endpoint": endpoint.TokenURL, "jwks_uri": more.Keys,
	} {
		if _, err := secureURL(address); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	if _, err := secureURL(more.Logout); err != nil {
		more.Logout = ""
	}
	return &discovered{
		oauth: oauth2.Config{
			ClientID: p.ClientID, ClientSecret: p.clientSecret, Endpoint: endpoint, RedirectURL: p.callback,
			Scopes: append([]string{oidc.ScopeOpenID}, p.Scopes...),
		},
		// The times are checked below, because the library allows other differences.
		verifier: about.VerifierContext(oidc.ClientContext(context.WithoutCancel(ctx), p.client),
			&oidc.Config{ClientID: p.ClientID, SupportedSigningAlgs: algorithms, SkipExpiryCheck: true}),
		logout: more.Logout, keys: more.Keys, namesIssuer: more.NamesIssuer,
	}, nil
}

// profile is what an identity provider says about a person.
type profile struct {
	subject, name, userName, email string
	groups                         []string
	groupsProblem                  string
	// idToken is only for signing out at the provider.
	idToken string
	// sessionUntil is when the identity provider wants the session to end at the latest, or zero.
	sessionUntil time.Time
}

// exchange gets the ID token for a code, and returns what it says.
func (p *provider) exchange(ctx context.Context, d *discovered, code, verifier, nonce string) (profile, error) {
	ctx = oidc.ClientContext(ctx, p.client)
	tokens, err := d.oauth.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		var refused *oauth2.RetrieveError
		if errors.As(err, &refused) && refused.ErrorCode != "" {
			return profile{}, fmt.Errorf("the identity provider didn't accept the code: %s", plain(refused.ErrorCode+" "+refused.ErrorDescription, maxPersonName))
		}
		if errors.As(err, &refused) && refused.Response != nil {
			// The body can have anything in it.
			return profile{}, fmt.Errorf("the identity provider answered with %s to the code", refused.Response.Status)
		}
		return profile{}, &awayError{err}
	}
	raw, ok := tokens.Extra("id_token").(string)
	if !ok {
		return profile{}, errors.New("the identity provider sent no ID token")
	}
	token, err := d.verifier.Verify(ctx, raw)
	if err != nil {
		return profile{}, err
	}
	var claims map[string]any
	if err := token.Claims(&claims); err != nil {
		return profile{}, err
	}
	if err := p.checkClaims(token, claims, nonce); err != nil {
		return profile{}, err
	}
	who := p.profileOf(claims)
	who.idToken = raw
	return who, nil
}

func (p *provider) checkClaims(token *oidc.IDToken, claims map[string]any, nonce string) error {
	now := p.now()
	text := func(name string) string { s, _ := claims[name].(string); return s }
	party, named := claims["azp"]
	switch {
	case token.Nonce == "" || token.Nonce != nonce:
		return errors.New("the ID token is for another sign-in")
	case named && party != p.ClientID, !named && len(token.Audience) > 1:
		return errors.New("the ID token was issued to another application")
	case token.Expiry.Before(now.Add(-skew)):
		return errors.New("the ID token has expired. Compare the clocks of the server and the identity provider")
	case token.IssuedAt.After(now.Add(skew)), notBefore(claims).After(now.Add(skew)):
		return errors.New("the ID token is from the future. Compare the clocks of the server and the identity provider")
	case text(p.SubjectClaim) == "" || len(text(p.SubjectClaim)) > maxSubject || plain(text(p.SubjectClaim), maxSubject) != text(p.SubjectClaim):
		return fmt.Errorf("the ID token has no usable claim %q", p.SubjectClaim)
	}
	return nil
}

func notBefore(claims map[string]any) time.Time {
	seconds, ok := claims["nbf"].(float64)
	if !ok {
		return time.Time{}
	}
	return time.Unix(int64(seconds), 0)
}

func (p *provider) profileOf(claims map[string]any) profile {
	text := func(name string) string { s, _ := claims[name].(string); return plain(s, maxPersonName) }
	out := profile{subject: claims[p.SubjectClaim].(string), userName: text("preferred_username"), email: text("email")}
	for _, name := range []string{text("name"), out.userName, out.email, plain(out.subject, maxPersonName)} {
		if out.name = name; name != "" {
			break
		}
	}
	switch groups := claims[p.GroupsClaim].(type) {
	case string:
		out.groups = []string{groups}
	case []any:
		for _, g := range groups {
			if s, ok := g.(string); ok {
				out.groups = append(out.groups, s)
			}
		}
	}
	// One that can't be in an access rule can't give a right.
	out.groups = slices.DeleteFunc(out.groups, func(g string) bool { return g == "" || len(g) > maxGroup || !storable(g) })
	slices.Sort(out.groups)
	out.groups = slices.Compact(out.groups)
	switch {
	case len(out.groups) > maxGroups, len(out.groups) == 0 && p.leftOut(claims):
		out.groups, out.groupsProblem = nil, TooManyGroups
	case len(out.groups) == 0:
		out.groupsProblem = NoGroups
	}
	return out
}

// leftOut tells whether the token says that the groups are too many for it.
func (p *provider) leftOut(claims map[string]any) bool {
	if has, _ := claims["hasgroups"].(bool); has {
		return true
	}
	elsewhere, _ := claims["_claim_names"].(map[string]any)
	return elsewhere[p.GroupsClaim] != nil
}

// logoutURL returns where to go to end the session at the provider too, or "". With idToken, which
// can be empty or have expired, the provider doesn't ask the person first.
func (p *provider) logoutURL(ctx context.Context, publicURL, idToken string) string {
	if p.Type != providerOIDC {
		return "" // SAML has no single logout here.
	}
	ctx, cancel := context.WithTimeout(ctx, logoutPeriod)
	defer cancel()
	// A server that has just started doesn't know the address yet.
	found, err := p.discover(ctx)
	if err != nil || found.logout == "" {
		return ""
	}
	u, err := url.Parse(found.logout)
	if err != nil {
		return ""
	}
	q := u.Query()
	q.Set("client_id", p.ClientID)
	q.Set("post_logout_redirect_uri", publicURL+"/sign-in")
	u.RawQuery = q.Encode()
	without := u.String()
	if idToken == "" {
		return without
	}
	q.Set("id_token_hint", idToken)
	u.RawQuery = q.Encode()
	if with := u.String(); len(with) <= maxLogoutURL {
		return with
	}
	return without
}

// awayError means that the identity provider can't be reached.
type awayError struct{ err error }

func (e *awayError) Error() string { return "the identity provider doesn't answer: " + e.err.Error() }
func (e *awayError) Unwrap() error { return e.err }

func storable(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

// plain returns at most n characters of s in one line.
func plain(s string, n int) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, s))
	if runes := []rune(s); len(runes) > n {
		return string(runes[:n])
	}
	return s
}
