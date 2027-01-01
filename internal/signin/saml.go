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
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/x/samlsp"
	"github.com/jackc/pgx/v5"
	"github.com/russellhaering/goxmldsig/etreeutils"

	"github.com/sartorproj/sartor/internal/database"
)

const (
	// MaxSAMLResponse is the largest answer of a SAML identity provider. Only maxLargeSAML of those that
	// are larger than usualSAMLResponse are read at a time, so that slow ones only keep each other waiting.
	MaxSAMLResponse   = 1 << 20
	usualSAMLResponse = 64 << 10
	maxLargeSAML      = 4
	// maxSAMLTags is more than an answer with 1000 elements has, which is the most that the library takes.
	// It finds that out only after all of them are in memory, in many times their size.
	maxSAMLTags = 4000
	// maxSAMLChecks is how many answers are checked at a time.
	maxSAMLChecks = 2
	// maxSAMLWait is how long another one waits. It is less than the server has for an answer.
	maxSAMLWait = 5 * time.Second
	// samlSkew is how much the clocks of the server and an identity provider can differ.
	samlSkew = time.Minute
)

// replayStore records the answers that were used already, in the database, so that
// each counts once on all servers together.
type replayStore struct{ db *database.DB }

// Consume records key until expiresAt, or fails with saml.ErrAssertionReplayed.
func (s replayStore) Consume(ctx context.Context, key []byte, expiresAt time.Time) error {
	var used []byte
	err := s.db.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&used) },
		`INSERT INTO saml_replay (key, expires_at) VALUES ($1, $2)
			ON CONFLICT (key) DO UPDATE SET expires_at = EXCLUDED.expires_at
			WHERE saml_replay.expires_at <= now() RETURNING key`, key, expiresAt)
	if err != nil {
		return fmt.Errorf("%w: %w", errNotStored, err)
	}
	if used == nil {
		return saml.ErrAssertionReplayed // It is recorded already, and hasn't expired.
	}
	return nil
}

// samlConfig is the SAML service provider for p. It is built once for a provider, so that its
// metadata is parsed once and not for every sign-in. It needs the database for the replay record.
func (s *Service) samlConfig(p *provider) (*samlsp.Config, error) {
	p.samlMu.Lock()
	defer p.samlMu.Unlock()
	if p.samlCfg != nil {
		return p.samlCfg, nil
	}
	options := []samlsp.Option{
		samlsp.WithACSURL(p.samlACS),
		samlsp.WithReplayState(replayStore{s.db}),
		samlsp.WithClockSkew(samlSkew),
		samlsp.WithServiceProvider(func(sp *saml.ServiceProvider) {
			// The address of the client in an answer is not compared: behind a proxy it is the
			// address of the proxy, not of the browser, and the browser and the provider may also
			// reach Sartor by different addresses. The cookie of the sign-in and InResponseTo bind
			// an answer to this browser instead.
			sp.ClientAddress = func(*http.Request) string { return "" }
			// The date of the certificate in the metadata doesn't count, so an expired one still
			// works. An answer that includes another one is refused, also with the same key. The
			// log, server sign-in check and the status say when it has expired or expires soon.
			sp.IgnoreCertificateExpiry = true
			// Our own metadata has no validUntil, so that a copy registered at the provider
			// doesn't stop working after a few days.
			sp.MetadataOmitValidUntil = true
		}),
	}
	if p.SAML.SubjectAttribute == "" {
		// Without an attribute that identifies people, only a persistent NameID does.
		options = append(options, samlsp.WithNameIDFormat(saml.PersistentNameIDFormat))
	}
	cfg, err := samlsp.New(p.samlEntityID, samlsp.StaticMetadataBytes(p.metadata,
		samlsp.WithIdentityProviderEntityID(p.Issuer)), options...)
	if err == nil {
		p.samlCfg = cfg
	}
	return cfg, err
}

// startSAML returns the way to the identity provider, with the ID of the request in the cookie.
func (s *Service) startSAML(ctx context.Context, c *state, p *provider, r *http.Request, back string) (Redirect, error) {
	if p.expired(s.now()) {
		return s.refuse(ctx, c, p, "", ProblemMetadataExpired, errors.New(p.expiredText())), nil
	}
	cfg, err := s.samlConfig(p)
	if err != nil {
		return s.refuse(ctx, c, p, "", refusedFailed, err), nil
	}
	begun := newPending(back, s.now())
	begun.Session = s.oldSession(r)
	msg, err := cfg.AuthnRequest(ctx, begun.State, samlsp.WithBinding(saml.HTTPRedirectBinding))
	if err != nil || msg.RedirectURL() == nil {
		if err == nil {
			err = errors.New("the identity provider has no redirect sign-in")
		}
		return s.refuse(ctx, c, p, "", refusedFailed, err), nil
	}
	begun.RequestID = msg.ID
	sealed, err := c.seal(p.ID, begun)
	if err != nil {
		return Redirect{}, err
	}
	name := pendingCookie(begun.State)
	// The answer comes from the address of the identity provider, so the browser
	// only sends this cookie with SameSite=None. The session cookie stays Lax.
	cookie := c.cookie(name, sealed, loginPeriod)
	cookie.SameSite, cookie.Secure = http.SameSiteNoneMode, true
	return Redirect{Location: msg.RedirectURL().String(),
		Cookies: append(c.tooMany(r, len(c.cookieName(name))+len(sealed), s.now()), cookie)}, nil
}

// FinishSAML takes the answer of a SAML identity provider, which a browser brings.
func (s *Service) FinishSAML(r *http.Request, id string) (Redirect, error) {
	ctx, c := r.Context(), s.current.Load()
	p := c.providers[id]
	if p == nil || p.Type != providerSAML {
		return Redirect{}, ErrProvider
	}
	if p.expired(s.now()) {
		return s.refuse(ctx, c, p, "", ProblemMetadataExpired, errors.New(p.expiredText())), nil
	}
	// Nobody has to sign in to send something here. Without a sign-in that this browser has begun, it
	// isn't even read.
	if !c.waits(r, id, s.now()) {
		return s.refuse(ctx, c, p, "", refusedExpired, errNotPending), nil
	}
	done, err := s.readSAML(r)
	defer done()
	if err != nil {
		return s.refuseSAML(ctx, c, p, "", err), nil
	}
	begun, who, err := s.checkSAML(r, c, p)
	ended := ""
	if begun.State != "" {
		ended = pendingCookie(begun.State)
	}
	if err != nil {
		return s.refuseSAML(ctx, c, p, ended, err), nil
	}
	old := begun.Session
	if old == "" {
		old = s.oldSession(r)
	}
	secret, err := s.begin(ctx, c.settings, p, who, old)
	if errors.Is(err, errNotProvisioned) {
		return s.refuse(ctx, c, p, ended, refusedUnknown, err), nil
	}
	if errors.Is(err, errSessionOver) {
		return s.refuse(ctx, c, p, ended, refusedFailed, err), nil
	}
	if err != nil {
		return Redirect{}, err
	}
	return Redirect{Location: c.PublicURL + begun.Return, Cookies: []*http.Cookie{
		c.cookie(sessionCookie, secret, time.Duration(c.Session.MaxAge)), c.cookie(ended, "", 0),
	}}, nil
}

// errBusy is why an answer isn't checked. The sign-in goes on, so the browser can send it again.
var errBusy = errors.New("the server checks too many other answers at the moment")

// room waits for a place in places, which done leaves again.
func room(ctx context.Context, places chan struct{}) (done func(), err error) {
	wait := time.NewTimer(maxSAMLWait)
	defer wait.Stop()
	select {
	case places <- struct{}{}:
		return func() { <-places }, nil
	case <-ctx.Done():
	case <-wait.C:
	}
	return func() {}, errBusy
}

// readSAML reads the body of r into memory. done is for when nothing needs it any more.
func (s *Service) readSAML(r *http.Request) (done func(), err error) {
	done = func() {}
	if r.Body == nil || r.ContentLength > MaxSAMLResponse {
		return done, errTooLong
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, usualSAMLResponse+1))
	if err == nil && len(body) > usualSAMLResponse {
		if done, err = room(r.Context(), s.largeSAML); err != nil {
			return done, err
		}
		var rest []byte
		rest, err = io.ReadAll(io.LimitReader(r.Body, MaxSAMLResponse+1-usualSAMLResponse))
		body = append(body, rest...)
	}
	if err != nil {
		return done, errUnreadable
	}
	if len(body) > MaxSAMLResponse {
		return done, errTooLong
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return done, nil
}

// checkSAML returns who an answer says signed in, once there is room to check it. begun is empty when
// the answer isn't to a sign-in of this browser.
func (s *Service) checkSAML(r *http.Request, c *state, p *provider) (begun pending, who profile, err error) {
	done, err := room(r.Context(), s.samlChecks)
	defer done()
	if err != nil {
		return begun, who, err
	}
	if r.ParseForm() != nil {
		return begun, who, errUnreadable
	}
	state := r.Form.Get("RelayState")
	if state == "" || len(state) > 80 {
		return begun, who, errNotPending
	}
	// Whoever sends a foreign RelayState must not end a sign-in that this browser has begun.
	begun, err = c.find(r, p.ID, state, s.now())
	if err != nil {
		return pending{}, who, errNotPending
	}
	if begun.RequestID == "" {
		return begun, who, errNotPending
	}
	text, err := base64.StdEncoding.DecodeString(r.PostForm.Get("SAMLResponse"))
	if err != nil {
		return begun, who, errUnreadable
	}
	if bytes.Count(text, []byte("<")) > maxSAMLTags {
		return begun, who, errTooManyParts
	}
	cfg, err := s.samlConfig(p)
	if err != nil {
		return begun, who, err
	}
	// Only an answer to the request of this browser, from this provider, counts.
	// The library checks the signature, the times, the audience and the recipient,
	// and records the assertion so that it can't be used twice.
	assertion, err := cfg.ParseResponse(r.Context(), r, samlsp.WithRequestID(begun.RequestID),
		samlsp.WithExpectedIssuer(p.Issuer))
	if err != nil {
		return begun, who, samlReason(err)
	}
	who, err = p.samlProfile(assertion)
	return begun, who, err
}

func (s *Service) refuseSAML(ctx context.Context, c *state, p *provider, done string, err error) Redirect {
	code := refusedFailed
	switch {
	case errors.Is(err, errNotPending):
		code = refusedExpired
	case errors.Is(err, errBusy):
		code = refusedBusy
	}
	return s.refuse(ctx, c, p, done, code, err)
}

var (
	errTooLong      = errors.New("the answer is missing or too long")
	errUnreadable   = errors.New("the answer can't be read")
	errTooManyParts = errors.New("the answer has too many parts, for example too many groups")
	errNotStored    = errors.New("the database can't record that the answer was used")
)

// samlReason says why the library refused an answer. Its own text can have parts of the answer in it,
// which anybody can write, so none of it is in the log.
func samlReason(err error) error {
	var status saml.ErrBadStatus
	if errors.As(err, &status) {
		return errors.New("the identity provider says that the sign-in failed")
	}
	for _, reason := range []struct {
		is   error
		text string
	}{
		{errNotStored, errNotStored.Error()},
		{saml.ErrAssertionReplayed, "the answer was used already"},
		{etreeutils.ErrTraversalLimit, errTooManyParts.Error()},
		{saml.ErrUntrustedCertificate, "the answer is signed with a certificate that isn't in the metadata of the identity provider"},
		{saml.ErrCertificateNotValidNow, "the certificate of the identity provider has expired or isn't valid yet"},
		{saml.ErrInvalidSignature, "the answer has no valid signature"},
		{saml.ErrIssuerMismatch, "the answer is from another identity provider"},
		{saml.ErrDestinationMismatch, "the answer is for another address"},
		{saml.ErrAudienceMismatch, "the answer is for another service"},
		{saml.ErrRequestIDMismatch, "the answer is to another sign-in"},
		{saml.ErrNotYetValid, "the answer isn't valid yet, so the clocks may differ"},
		{saml.ErrExpired, "the answer has expired, or the clocks differ"},
		{saml.ErrDecryptionFailed, "the answer is encrypted, which isn't supported"},
		{saml.ErrUnsupported, "the answer uses something that isn't supported"},
		{saml.ErrMissingElement, "the answer lacks something"},
	} {
		if errors.Is(err, reason.is) {
			return errors.New(reason.text)
		}
	}
	return errUnreadable
}

// SAMLMetadata returns the metadata of this server for the provider with this ID.
func (s *Service) SAMLMetadata(ctx context.Context, id string) ([]byte, error) {
	p := s.current.Load().providers[id]
	if p == nil || p.Type != providerSAML {
		return nil, ErrProvider
	}
	cfg, err := s.samlConfig(p)
	if err != nil {
		return nil, err
	}
	return cfg.MetadataXML(ctx)
}

// samlProfile is who a SAML answer says signed in.
func (p *provider) samlProfile(a *samlsp.Assertion) (profile, error) {
	subject := a.Subject
	if p.SAML.SubjectAttribute != "" {
		values := samlValues(a, p.SAML.SubjectAttribute)
		if len(values) != 1 {
			return profile{}, errors.New("the answer has no usable subject")
		}
		subject = values[0]
	} else if a.NameID.Format != string(saml.PersistentNameIDFormat) {
		// A transient NameID changes with every sign-in, so it can't identify a person.
		return profile{}, errors.New("the answer has no persistent NameID")
	}
	if subject == "" || len(subject) > maxSubject || plain(subject, maxSubject) != subject {
		return profile{}, errors.New("the answer has no usable subject")
	}
	text := func(names ...string) string {
		for _, name := range names {
			if values := samlFriendly(a, name); len(values) > 0 {
				if value := plain(values[0], maxPersonName); value != "" {
					return value
				}
			}
		}
		return ""
	}
	email := text("email", "mail", "urn:oid:0.9.2342.19200300.100.1.3")
	userName := text("preferred_username", "userName", "uid", "urn:oid:0.9.2342.19200300.100.1.1")
	out := profile{subject: subject, userName: userName, email: email,
		name: text("name", "displayName", "cn", "urn:oid:2.5.4.3", "preferred_username", "userName")}
	if out.name == "" {
		out.name = plain(email, maxPersonName)
	}
	if out.name == "" {
		out.name = plain(subject, maxPersonName)
	}
	for _, g := range samlValues(a, p.GroupsClaim) {
		if g != "" && len(g) <= maxGroup && storable(g) {
			out.groups = append(out.groups, g)
		}
	}
	out.sessionUntil = a.SessionNotOnOrAfter
	slices.Sort(out.groups)
	out.groups = slices.Compact(out.groups)
	switch {
	case len(out.groups) > maxGroups:
		out.groups, out.groupsProblem = nil, TooManyGroups
	case len(out.groups) == 0 && !p.SCIM.Enabled:
		out.groupsProblem = NoGroups
	}
	return out, nil
}

// samlValues returns the values of the attributes with this name. Only the name counts: a friendly
// name is for showing, and must not decide who somebody is or what rights they have. It is for the
// subject and the groups.
func samlValues(a *samlsp.Assertion, name string) (values []string) {
	for _, at := range a.Attributes {
		if at.Name == name {
			values = append(values, at.Values...)
		}
	}
	return values
}

// samlFriendly returns the values of the attributes with this name or friendly name. It is only for
// texts that Sartor shows, such as the name and the address of a person.
func samlFriendly(a *samlsp.Assertion, name string) (values []string) {
	for _, at := range a.Attributes {
		if at.Name == name || at.FriendlyName == name {
			values = append(values, at.Values...)
		}
	}
	return values
}
