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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/jackc/pgx/v5"
)

const (
	// PathResource is where clients of MCP read where to sign in, also with the path of the resource behind it.
	PathResource = "/.well-known/oauth-protected-resource"

	maxIDPToken = 16 << 10
	// keysAgain is how long the server waits at least before it asks an identity provider for its keys
	// again, and keysEvery how long it uses them before it asks on its own.
	keysAgain = time.Minute
	keysEvery = time.Hour
)

// IDPTokenError is why a token of an identity provider can't be used. It has nothing of the token in it.
type IDPTokenError struct{ reason string }

func (e *IDPTokenError) Error() string {
	return "this token of the identity provider can't be used: " + e.reason
}

func unusable(reason string) error { return &IDPTokenError{reason} }

// ErrIDPAway means that the keys to check a token with aren't known at the moment.
var ErrIDPAway = errors.New("the identity provider doesn't answer, so its tokens can't be checked at the moment")

// TakesIDPToken tells whether text looks like a token of an identity provider and those can be used here.
func (s *Service) TakesIDPToken(text string) bool {
	return s.current.Load().MCP != nil && strings.HasPrefix(text, "eyJ") && strings.Count(text, ".") == 2
}

// Challenge returns what tells a client of MCP where to sign in, for the header WWW-Authenticate. It
// is empty when tokens of the identity provider can't be used.
func (s *Service) Challenge() string {
	c := s.current.Load()
	if c.MCP == nil {
		return ""
	}
	return fmt.Sprintf(`resource_metadata="%s%s%s", scope="%s"`, c.PublicURL, PathResource, resourcePath(c.MCP), c.MCP.Scope)
}

func resourcePath(m *MCPConfig) string {
	u, err := url.Parse(m.Resource)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(u.EscapedPath(), "/")
}

// Resource answers requests for PathResource, and returns false for all others. It has nothing secret.
func (s *Service) Resource(w http.ResponseWriter, r *http.Request) bool {
	m := s.current.Load().MCP
	if m == nil || r.URL.Path != PathResource && r.URL.EscapedPath() != PathResource+resourcePath(m) {
		return false
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
	case http.MethodOptions:
		w.Header().Set("Access-Control-Allow-Methods", "GET")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		w.WriteHeader(http.StatusNoContent)
		return true
	default:
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"resource": m.Resource, "resource_name": "Sartor", "authorization_servers": []string{m.AuthorizationServer},
		"scopes_supported": []string{m.Scope}, "bearer_methods_supported": []string{"header"},
	})
	return true
}

// IDPToken returns who has this access token, which a client got from the identity provider for this
// server. It returns an *IDPTokenError when it can't be used, or ErrIDPAway. Nothing asks the database
// before the signature is right.
func (s *Service) IDPToken(ctx context.Context, raw string) (*Identity, error) {
	current := s.current.Load()
	m := current.MCP
	if m == nil {
		return nil, unusable("this server doesn't take any")
	}
	if len(raw) > maxIDPToken {
		return nil, unusable("it is too long")
	}
	p := current.providers[m.Provider]
	keys := &tokenKeys{p: p}
	token, err := oidc.NewVerifier(p.Issuer, keys, &oidc.Config{ClientID: m.Audience, SupportedSigningAlgs: algorithms, SkipExpiryCheck: true}).Verify(ctx, raw)
	switch {
	case keys.away:
		return nil, ErrIDPAway
	case err != nil:
		s.log.V(1).Info("A token of an identity provider can't be used", "provider", p.ID, "error", plain(err.Error(), 500))
		return nil, unusable("the signature, the issuer or the audience is wrong, or it isn't an access token")
	}
	var claims map[string]any
	if err := token.Claims(&claims); err != nil {
		return nil, unusable("it can't be read")
	}
	if err := p.checkAccess(token, claims, m.Scope); err != nil {
		return nil, err
	}
	return s.bearer(ctx, current, p, claims[p.SubjectClaim].(string), token)
}

// checkAccess checks everything in an access token but the signature, the issuer and the audience.
func (p *provider) checkAccess(token *oidc.IDToken, claims map[string]any, scope string) error {
	now := p.now()
	subject, _ := claims[p.SubjectClaim].(string)
	kind, typed := claims["typ"].(string)
	_, nonce := claims["nonce"]
	_, hash := claims["at_hash"]
	switch {
	case nonce, hash, typed && !strings.EqualFold(kind, "Bearer"):
		return unusable("it isn't an access token")
	case !slices.Contains(scopesOf(claims), scope):
		return unusable("it doesn't have the scope that is in the settings")
	case token.Expiry.Before(now.Add(-skew)):
		return unusable("it has expired")
	case token.IssuedAt.IsZero() || token.IssuedAt.Unix() <= 0:
		return unusable("it doesn't say when it was issued")
	case token.IssuedAt.After(now.Add(skew)), notBefore(claims).After(now.Add(skew)):
		return unusable("it is from the future. Compare the clocks of the server and the identity provider")
	case subject == "" || len(subject) > maxSubject || plain(subject, maxSubject) != subject:
		return unusable("it doesn't say who it is for")
	}
	return nil
}

// scopesOf returns the scopes of a token. Microsoft Entra ID and Okta call them scp.
func scopesOf(claims map[string]any) (list []string) {
	for _, name := range []string{"scope", "scp"} {
		switch v := claims[name].(type) {
		case string:
			list = append(list, strings.Fields(v)...)
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					list = append(list, s)
				}
			}
		}
	}
	return list
}

// bearer finds the person of a valid token. It must have been issued after everything of that person
// was ended last. Its time only has seconds, so one from the same second doesn't count.
func (s *Service) bearer(ctx context.Context, current *state, p *provider, subject string, token *oidc.IDToken) (*Identity, error) {
	var (
		who           person
		absent, ended bool
	)
	err := s.db.Query(ctx, func(rows pgx.Rows) error {
		return rows.Scan(append(who.fields(), &absent, &ended)...)
	}, "SELECT "+personColumns+`, coalesce(u.last_sign_in_at < now() - $4::interval, true),
			`+endedSince("$5")+`
		FROM users u WHERE u.provider = $1 AND u.issuer = $2 AND u.subject = $3 AND u.deleted_at IS NULL`,
		p.ID, p.Issuer, subject, time.Duration(current.PersonalTokens.MaxAbsence), token.IssuedAt)
	if err != nil {
		return nil, err
	}
	if who.ID == "" {
		if p.SCIM.Enabled {
			return nil, unusable("the identity provider hasn't sent its owner over SCIM, or has removed them")
		}
		return nil, unusable("its owner has to sign in with a browser first")
	}
	i, ok := current.identity(&who, CredentialIDPToken, "", token.Expiry)
	switch {
	case !ok:
		return nil, unusable("the identity provider hasn't sent its owner over SCIM, or has removed them")
	case !p.SCIM.Enabled && absent:
		return nil, unusable("its owner has to sign in with a browser again")
	case ended:
		return nil, unusable("the sessions of its owner were ended after it was issued. Get a new one")
	}
	i.issued = token.IssuedAt
	return i, nil
}

// endedSince is the condition that a token of the person u from the time issued was ended since.
func endedSince(issued string) string {
	return "(" + issued + "::timestamptz <= coalesce(greatest(u.credentials_not_before, (SELECT ended_at FROM sign_in)), '-infinity'))"
}

// keyCache has the keys of an identity provider. Whoever has a token with a known key never waits.
type keyCache struct {
	known atomic.Pointer[[]jose.JSONWebKey]

	mu             sync.Mutex
	tried, fetched time.Time
	failed         error
}

func (c *keyCache) find(kid string) (list []jose.JSONWebKey) {
	known := c.known.Load()
	if known == nil {
		return nil
	}
	for _, k := range *known {
		if kid == "" || k.KeyID == kid {
			list = append(list, k)
		}
	}
	return list
}

// fetchKeys asks for the keys, but not more often than keysAgain. The old ones stay when that fails.
func (p *provider) fetchKeys(ctx context.Context) error {
	c := &p.keys
	c.mu.Lock()
	defer c.mu.Unlock()
	if now := p.now(); !c.tried.IsZero() && now.Sub(c.tried) < keysAgain {
		return c.failed
	}
	c.tried = p.now()
	// The request can end before the answer, which is for all others as well.
	keys, err := p.askKeys(context.WithoutCancel(ctx))
	if c.failed = err; err != nil {
		return err
	}
	c.fetched = c.tried
	c.known.Store(&keys)
	return nil
}

func (p *provider) askKeys(ctx context.Context) ([]jose.JSONWebKey, error) {
	found, err := p.discover(ctx)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, found.keys, nil)
	if err != nil {
		return nil, err
	}
	answer, err := p.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = answer.Body.Close() }()
	if answer.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the identity provider answered with %d to the request for its keys", answer.StatusCode)
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.NewDecoder(answer.Body).Decode(&set); err != nil {
		return nil, err
	}
	var keys []jose.JSONWebKey
	for _, text := range set.Keys {
		var k jose.JSONWebKey
		// Some are of a type that isn't known here.
		if err := json.Unmarshal(text, &k); err == nil && k.IsPublic() && k.Valid() && (k.Use == "" || k.Use == "sig") {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("the identity provider has no keys for signatures")
	}
	return keys, nil
}

// renewKeys asks for the keys again when they are old, so that those that were withdrawn don't stay.
func (s *Service) renewKeys(ctx context.Context) {
	for _, p := range s.current.Load().providers {
		p.keys.mu.Lock()
		old := !p.keys.fetched.IsZero() && p.now().Sub(p.keys.fetched) >= keysEvery
		p.keys.mu.Unlock()
		if !old {
			continue
		}
		if err := p.fetchKeys(ctx); err != nil {
			s.log.V(1).Info("Could not renew the keys of an identity provider, so the last ones stay", "provider", p.ID, "error", plain(err.Error(), 500))
		}
	}
}

// tokenKeys checks the signature of one token. away tells that the keys for it can't be read.
type tokenKeys struct {
	p    *provider
	away bool
}

func (t *tokenKeys) VerifySignature(ctx context.Context, raw string) ([]byte, error) {
	allowed := make([]jose.SignatureAlgorithm, 0, len(algorithms))
	for _, a := range algorithms {
		allowed = append(allowed, jose.SignatureAlgorithm(a))
	}
	object, err := jose.ParseSignedCompact(raw, allowed)
	if err != nil {
		return nil, err
	}
	if len(object.Signatures) != 1 {
		return nil, errors.New("the token must have one signature")
	}
	header := object.Signatures[0].Header
	if kind, ok := header.ExtraHeaders[jose.HeaderType].(string); ok {
		// Others, such as those for signing out, are signed with the same keys.
		if kind = strings.TrimPrefix(strings.ToLower(kind), "application/"); kind != "jwt" && kind != "at+jwt" {
			return nil, errors.New("the token has another type")
		}
	}
	keys := t.p.keys.find(header.KeyID)
	if len(keys) == 0 {
		err := t.p.fetchKeys(ctx)
		if keys = t.p.keys.find(header.KeyID); len(keys) == 0 && err != nil {
			t.away = true
			return nil, err
		}
	}
	for i := range keys {
		if payload, err := object.Verify(&keys[i]); err == nil {
			return payload, nil
		}
	}
	return nil, errors.New("no key of the identity provider fits the signature")
}
