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

// Package signin lets people sign in with an identity provider. It keeps who they are, their
// sessions and their personal tokens in the database.
package signin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/oauth2"

	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
)

// reloadEvery is how often the settings are read again.
const reloadEvery = 30 * time.Second

// Options are what New needs.
type Options struct {
	// File has the settings, and Dir a file for each secret.
	File, Dir string
	DB        *database.DB
	Audit     *audit.Log
	Log       logr.Logger
}

// Service is the sign-in of a server.
type Service struct {
	db        *database.DB
	audit     *audit.Log
	log       logr.Logger
	file, dir string
	client    *http.Client
	now       func() time.Time
	current   atomic.Pointer[state]
	// largeBody has room for one, see maxSCIMBody.
	largeBody chan struct{}
	// largeSAML and samlChecks have room for some, see maxLargeSAML and maxSAMLChecks.
	largeSAML, samlChecks chan struct{}
}

// state is what changes with the settings.
type state struct {
	*settings
	providers map[string]*provider
}

// New reads the settings. No identity provider has to be there.
func New(o Options) (*Service, error) {
	s := &Service{db: o.DB, audit: o.Audit, log: o.Log.WithName("sign-in"), file: o.File, dir: o.Dir, client: newClient(), now: time.Now,
		largeBody: make(chan struct{}, 1), largeSAML: make(chan struct{}, maxLargeSAML), samlChecks: make(chan struct{}, maxSAMLChecks)}
	loaded, err := load(o.File, o.Dir)
	if err != nil {
		return nil, err
	}
	s.use(loaded)
	if s.HasRecovery() {
		s.log.Info("Warning: there is a recovery key. Whoever has it can do everything. Remove it when somebody can sign in as admin again")
	}
	return s, nil
}

func (s *Service) use(loaded *settings) {
	next := &state{settings: loaded, providers: map[string]*provider{}}
	before := s.current.Load()
	for _, c := range loaded.Providers {
		p := newProvider(c, loaded.PublicURL, s.client, s.now)
		if before != nil {
			if old := before.providers[c.ID]; old != nil && old.same(p) {
				p = old // It knows the addresses and keys already.
			}
		}
		next.providers[c.ID] = p
	}
	s.current.Store(next)
}

// Run reads the settings again and again until ctx ends, and calls changed when they are others.
// Settings that can't be used change nothing.
func (s *Service) Run(ctx context.Context, changed func(context.Context)) {
	problem, warned, expired := "", "", ""
	for {
		expired = s.warnExpired(expired)
		warned = s.warn(ctx, warned)
		s.renewKeys(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(reloadEvery):
		}
		problem = s.reload(ctx, problem, changed)
	}
}

// warnExpired logs which metadata has expired, and which certificate has expired or expires soon,
// when that isn't known already.
func (s *Service) warnExpired(known string) (now string) {
	var old, certs []string
	for _, p := range s.current.Load().Providers {
		if p.expired(s.now()) {
			old = append(old, p.expiredText())
		}
		if text := p.certText(s.now()); text != "" {
			certs = append(certs, text)
		}
	}
	now = strings.Join(append(old, certs...), "\n")
	if now != "" && now != known {
		if len(old) > 0 {
			s.log.Info("Warning: SAML sign-in is off for some identity providers. API keys, sessions and the recovery key still work", "error", strings.Join(old, "\n"))
		}
		if len(certs) > 0 {
			s.log.Info("Warning: the certificate of an identity provider has expired or expires soon. Sign-in still works with it. API keys, sessions and the recovery key still work", "error", strings.Join(certs, "\n"))
		}
	}
	return now
}

// reload returns what is wrong with the settings, which is only logged when it is new.
func (s *Service) reload(ctx context.Context, last string, changed func(context.Context)) string {
	loaded, err := load(s.file, s.dir)
	if err != nil {
		if err.Error() != last {
			s.log.Error(err, "The settings of the sign-in can't be used, so the last ones stay")
		}
		return err.Error()
	}
	if !loaded.equal(s.current.Load().settings) {
		s.use(loaded)
		s.log.Info("The settings of the sign-in have changed")
		changed(ctx)
	}
	return ""
}

// Settings returns the settings without secrets, as audit.Compare takes them.
func (s *Service) Settings() map[string]any {
	fields := map[string]any{}
	for name, value := range audit.Fields(s.current.Load().Config) {
		fields["signIn."+name] = value
	}
	// The certificates of a SAML provider decide whose answers count, but they are in the metadata
	// file, not in the settings. Their fingerprints say when they change, without any secret.
	for _, p := range s.current.Load().Providers {
		if p.Type == providerSAML && p.certificates != "" {
			fields[fmt.Sprintf("signIn.providers.%s.samlCertificates", p.ID)] = p.certificates
		}
	}
	return fields
}

// Provider is an identity provider that people can choose. SCIM means that it sends its people and groups.
type Provider struct {
	ID, Name, Issuer string
	SCIM             bool
	// Type is oidc or saml.
	Type string
	// Problem is why nobody can sign in with it at the moment, or what an admin should look at,
	// such as ProblemMetadataExpired or ProblemCertificateExpiring, or empty.
	Problem string
}

// ProblemMetadataExpired is for a SAML provider whose metadata is too old.
const ProblemMetadataExpired = "metadata_expired"

// ProblemCertificateExpired and ProblemCertificateExpiring are for a SAML provider whose certificate
// for signing has expired or expires within 30 days. Sign-in still works with it.
const (
	ProblemCertificateExpired  = "certificate_expired"
	ProblemCertificateExpiring = "certificate_expiring"
)

// Providers returns the identity providers in the order of the settings.
func (s *Service) Providers() (list []Provider) {
	for _, p := range s.current.Load().Providers {
		found := Provider{ID: p.ID, Name: p.Name, Issuer: p.Issuer, SCIM: p.SCIM.Enabled, Type: p.Type}
		switch {
		case p.expired(s.now()):
			found.Problem = ProblemMetadataExpired
		default:
			found.Problem = p.certProblem(s.now())
		}
		list = append(list, found)
	}
	return list
}

// HasRecovery tells whether there is a recovery key.
func (s *Service) HasRecovery() bool {
	key, err := readRecoveryKey(s.dir)
	return err == nil && key != nil
}

// PublicURL returns the address where people open Sartor, without a slash at the end.
func (s *Service) PublicURL() string { return s.current.Load().PublicURL }

// SessionCookies returns the values of all session cookies of a request.
func (s *Service) SessionCookies(r *http.Request) (values []string) {
	for _, c := range r.CookiesNamed(s.current.Load().cookieName(sessionCookie)) {
		values = append(values, c.Value)
	}
	return values
}

func (s *Service) oldSession(r *http.Request) string {
	if values := s.SessionCookies(r); len(values) > 0 {
		return values[0]
	}
	return ""
}

// Errors of Start.
var (
	ErrProvider = errors.New("there is no such identity provider")
	ErrReturn   = errors.New("return must be a path on this address, such as /workloads")
)

// The errors that the page for signing in explains.
const (
	refusedDenied  = "denied"
	refusedExpired = "expired"
	refusedAway    = "provider_unavailable"
	refusedFailed  = "failed"
	refusedUnknown = "not_provisioned"
	refusedBusy    = "busy"
)

var errNotProvisioned = errors.New("the identity provider hasn't sent this person over SCIM, or has disabled them")

// errSessionOver is about an answer that is still taken, because clocks differ a little.
var errSessionOver = errors.New("the time that the identity provider allows for the session is over")

// Redirect is where a browser goes next, with cookies to set.
type Redirect struct {
	Location string
	Cookies  []*http.Cookie
}

// Start returns the way to the identity provider.
func (s *Service) Start(r *http.Request, id, back string) (Redirect, error) {
	ctx, c := r.Context(), s.current.Load()
	p := c.providers[id]
	switch {
	case p == nil:
		return Redirect{}, ErrProvider
	case !localPath(back):
		return Redirect{}, ErrReturn
	}
	if p.Type == providerSAML {
		return s.startSAML(ctx, c, p, r, back)
	}
	found, err := p.discover(ctx)
	if err != nil {
		return s.refuse(ctx, c, p, "", refusedAway, err), nil
	}
	begun := newPending(back, s.now())
	sealed, err := c.seal(id, begun)
	if err != nil {
		return Redirect{}, err
	}
	name := pendingCookie(begun.State)
	return Redirect{
		Location: found.oauth.AuthCodeURL(begun.State, oauth2.SetAuthURLParam("nonce", begun.Nonce), oauth2.S256ChallengeOption(begun.Verifier)),
		Cookies:  append(c.tooMany(r, len(c.cookieName(name))+len(sealed), s.now()), c.cookie(name, sealed, loginPeriod)),
	}, nil
}

// Finish takes the answer of the identity provider, which a browser brings.
func (s *Service) Finish(r *http.Request, id string) (Redirect, error) {
	ctx, c := r.Context(), s.current.Load()
	p := c.providers[id]
	if p == nil || p.Type != providerOIDC {
		return Redirect{}, ErrProvider
	}
	answer := r.URL.Query()
	if len(answer["state"]) != 1 {
		return s.refuse(ctx, c, p, "", refusedExpired, errNotPending), nil
	}
	begun, err := c.find(r, id, answer.Get("state"), s.now())
	if err != nil {
		// Whoever sends a foreign state must not end a sign-in that this browser has begun.
		return s.refuse(ctx, c, p, "", refusedExpired, errNotPending), nil
	}
	done := pendingCookie(begun.State)
	found, err := p.discover(ctx)
	if err != nil {
		return s.refuse(ctx, c, p, done, refusedAway, err), nil
	}
	if code, err := checkAnswer(answer, p, found); err != nil {
		return s.refuse(ctx, c, p, done, code, err), nil
	}
	who, err := p.exchange(ctx, found, answer.Get("code"), begun.Verifier, begun.Nonce)
	var away *awayError
	switch {
	case errors.As(err, &away):
		return s.refuse(ctx, c, p, done, refusedAway, err), nil
	case err != nil:
		return s.refuse(ctx, c, p, done, refusedFailed, err), nil
	}
	secret, err := s.begin(ctx, c.settings, p, who, s.oldSession(r))
	if errors.Is(err, errNotProvisioned) {
		return s.refuse(ctx, c, p, done, refusedUnknown, fmt.Errorf("%w: %s", err, who.subject)), nil
	}
	if err != nil {
		return Redirect{}, err
	}
	return Redirect{Location: c.PublicURL + begun.Return, Cookies: []*http.Cookie{
		c.cookie(sessionCookie, secret, time.Duration(c.Session.MaxAge)), c.cookie(done, "", 0),
	}}, nil
}

// checkAnswer returns what is wrong with an answer, except for its state.
func checkAnswer(answer url.Values, p *provider, found *discovered) (code string, err error) {
	// The one that answers says who it is, so that one can't pass on the answer of another.
	from := answer["iss"]
	switch {
	case len(from) > 0 && !slices.Equal(from, []string{p.Issuer}), len(from) == 0 && found.namesIssuer:
		return refusedFailed, errors.New("the answer is from another identity provider")
	case answer.Has("error"):
		code := map[string]string{"access_denied": refusedDenied, "temporarily_unavailable": refusedAway}[answer.Get("error")]
		if code == "" {
			code = refusedFailed
		}
		return code, errors.New("the identity provider answered: " + plain(answer.Get("error")+" "+answer.Get("error_description"), maxPersonName))
	case len(answer["code"]) != 1 || answer.Get("code") == "":
		return refusedFailed, errors.New("the answer has no code")
	}
	return "", nil
}

// refuse leads to the page for signing in. The log says why, and nobody else. done is the cookie of
// the sign-in that has ended with it, or empty.
func (s *Service) refuse(ctx context.Context, c *state, p *provider, done, code string, err error) Redirect {
	reason := plain(err.Error(), 500)
	if code == refusedAway {
		s.log.Info("An identity provider can't be used at the moment", "provider", p.ID, "error", reason)
	} else {
		s.log.V(1).Info("Somebody couldn't sign in", "provider", p.ID, "code", code, "error", reason, "requestId", audit.RequestOf(ctx).ID)
		s.audit.SignInRefused(ctx, detailProvider, reason, map[string]any{detailProvider: p.ID, "code": code})
	}
	next := Redirect{Location: c.PublicURL + "/sign-in?" + url.Values{"error": {code}, detailProvider: {p.ID}}.Encode()}
	if done != "" {
		next.Cookies = []*http.Cookie{c.cookie(done, "", 0)}
	}
	return next
}

// Recover begins a session with the recovery key, or returns ErrNoRecovery, ErrRecoveryKey or ErrAttempts.
func (s *Service) Recover(r *http.Request, key string) (*http.Cookie, error) {
	secret, err := s.recover(r.Context(), key, s.oldSession(r))
	if errors.Is(err, ErrRecoveryKey) || errors.Is(err, ErrAttempts) {
		s.audit.SignInRefused(r.Context(), CredentialRecovery, err.Error(), map[string]any{"recovery": true})
	}
	if err != nil {
		return nil, err
	}
	return s.current.Load().cookie(sessionCookie, secret, recoveryPeriod), nil
}

// Leave ends the session of i, which can be nil. It returns where to end the one at the identity
// provider, if that offers it, and a cookie to set.
func (s *Service) Leave(ctx context.Context, i *Identity) (next string, cookie *http.Cookie, err error) {
	c := s.current.Load()
	if i != nil && i.FromBrowser() {
		sealed, err := s.end(ctx, i)
		if err != nil {
			return "", nil, err
		}
		if i.User != nil && c.providers[i.User.Provider] != nil {
			next = c.providers[i.User.Provider].logoutURL(ctx, c.PublicURL, c.openIDToken(i.CredentialID, sealed))
		}
	}
	return next, c.cookie(sessionCookie, "", 0), nil
}
