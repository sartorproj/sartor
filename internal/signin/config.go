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
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/x/samlsp"
	dsig "github.com/russellhaering/goxmldsig"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
)

const (
	// CookieKeyFile has the key for the cookie of a sign-in that isn't finished.
	CookieKeyFile = "cookie-key"
	// RecoveryKeyFile has the recovery key. It is only there when somebody needs it.
	RecoveryKeyFile = "recovery-key"
	// minKey is how long these two are at least.
	minKey = 32

	defaultSession, maxSession = 8 * time.Hour, 24 * time.Hour
	defaultAbsence, maxAbsence = 7 * day, 90 * day
	day                        = 24 * time.Hour
)

// Config is the settings file of the sign-in.
type Config struct {
	// PublicURL is where people open Sartor. Everything else about the address is made from it.
	PublicURL string `json:"publicURL"`
	Session   struct {
		// MaxAge is how long a session lasts.
		MaxAge duration `json:"maxAge"`
	} `json:"session"`
	PersonalTokens struct {
		// MaxAbsence is how long they work without their owner signing in.
		MaxAbsence duration `json:"maxAbsence"`
	} `json:"personalTokens"`
	// AdminGroup always has the role admin everywhere.
	AdminGroup Group            `json:"adminGroup"`
	Providers  []ProviderConfig `json:"providers"`
	// MCP lets clients use tokens that they got from an identity provider. It can be nil.
	MCP *MCPConfig `json:"mcp,omitempty"`
}

// MCPConfig says which tokens of an identity provider the API v2 and MCP accept.
type MCPConfig struct {
	// Provider is the id of the identity provider that issues them.
	Provider string `json:"provider"`
	// Resource is the address of the MCP server, and Audience what the tokens have as aud.
	Resource string `json:"resource"`
	Audience string `json:"audience"`
	// AuthorizationServer is where clients sign in.
	AuthorizationServer string `json:"authorizationServer"`
	// Scope is one that each token needs.
	Scope string `json:"scope"`
}

// Group is a group of an identity provider.
type Group struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
}

// ProviderConfig is an identity provider.
type ProviderConfig struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
	// Issuer is the address of the identity provider, as it writes it itself.
	Issuer   string `json:"issuer"`
	ClientID string `json:"clientID"`
	// ClientSecretFile is the name of a file in the directory with the secrets.
	ClientSecretFile string `json:"clientSecretFile"`
	// Scopes are asked for besides openid.
	Scopes []string `json:"scopes"`
	// SubjectClaim never changes for a person. With SAML it is not used: the NameID or SubjectAttribute is.
	SubjectClaim string `json:"subjectClaim"`
	GroupsClaim  string `json:"groupsClaim"`
	SCIM         SCIM   `json:"scim"`
	SAML         SAML

	clientSecret string
	scimTokens   []string
	// metadata is the content of SAML.MetadataFile, for a provider with type saml.
	metadata []byte
	// validUntil is when the metadata expires, or zero.
	validUntil time.Time
	// certExpires is when the last certificate for signing in the metadata expires, or zero when
	// there is none. Sign-in works after it too.
	certExpires time.Time
	// certificates are the fingerprints (SHA-256 of the DER, as hex) of the certificates for signing
	// in the metadata, joined with commas. A changed certificate changes the settings in the audit log.
	certificates string
}

// expired tells whether the metadata of a SAML provider is too old. Nobody can sign in with it then,
// but it stops no server: people still need API keys, the recovery key and the other providers.
func (p *ProviderConfig) expired(now time.Time) bool {
	return !p.validUntil.IsZero() && !now.Before(p.validUntil)
}

// certProblem is why the certificate of a SAML provider needs attention soon, or empty. Sign-in
// works with an expired one too.
func (p *ProviderConfig) certProblem(now time.Time) string {
	switch {
	case !p.certExpires.IsZero() && !now.Before(p.certExpires):
		return ProblemCertificateExpired
	case p.certExpiresSoon(now):
		return ProblemCertificateExpiring
	}
	return ""
}

func (p *ProviderConfig) certExpiresSoon(now time.Time) bool {
	return !p.certExpires.IsZero() && p.certExpires.After(now) && p.certExpires.Sub(now) <= 30*day
}

// certText says when the certificate of a SAML provider has expired or expires within 30 days.
func (p *ProviderConfig) certText(now time.Time) string {
	switch p.certProblem(now) {
	case ProblemCertificateExpired:
		return fmt.Sprintf("the certificate of the identity provider %q in %s expired at %s. "+
			"Get new metadata from the provider and replace the file. Sign-in still works with this certificate",
			p.ID, p.SAML.MetadataFile, p.certExpires.UTC().Format(time.RFC3339))
	case ProblemCertificateExpiring:
		return fmt.Sprintf("the certificate of the identity provider %q in %s expires at %s. "+
			"Get new metadata from the provider and replace the file within the next 30 days",
			p.ID, p.SAML.MetadataFile, p.certExpires.UTC().Format(time.RFC3339))
	}
	return ""
}

func (p *ProviderConfig) expiredText() string {
	return fmt.Sprintf("the metadata of the identity provider %q in %s expired at %s, so nobody can sign in with it. "+
		"Get new metadata from the provider and replace the file", p.ID, p.SAML.MetadataFile, p.validUntil.UTC().Format(time.RFC3339))
}

// SAML is how a provider speaks SAML instead of OpenID Connect.
type SAML struct {
	// MetadataFile is the name of a file in the directory with the secrets, with the
	// metadata of the provider as XML. It has the address to sign in and the certificate
	// that signs the answers. Issuer must be its entity ID.
	MetadataFile string `json:"metadataFile,omitempty"`
	// SubjectAttribute is the name of an attribute whose value identifies a person, for
	// every sign-in. Empty means that the persistent NameID does.
	SubjectAttribute string `json:"subjectAttribute,omitempty"`
}

// SCIM lets an identity provider send people and groups. Then nobody else and nothing else from it counts.
type SCIM struct {
	Enabled bool `json:"enabled"`
	// TokenFiles are the names of files in the directory with the secrets. Each has a token that
	// the identity provider can use.
	TokenFiles []string `json:"tokenFiles,omitempty"`
}

// duration is as in the flags of the server: 8h or 7d.
type duration time.Duration

func (d *duration) UnmarshalJSON(data []byte) error {
	// The error doesn't repeat the value, which can be a secret in the wrong place.
	wrong := errors.New("a time must be a text such as 8h or 7d")
	text, err := strconv.Unquote(string(data))
	if err != nil {
		return wrong
	}
	parsed, err := time.ParseDuration(text)
	if days, ok := strings.CutSuffix(text, "d"); ok {
		var n uint64
		n, err = strconv.ParseUint(days, 10, 16)
		parsed = time.Duration(n) * day
	}
	if err != nil {
		return wrong
	}
	*d = duration(parsed)
	return nil
}

func (d duration) MarshalJSON() ([]byte, error) {
	return strconv.AppendQuote(nil, time.Duration(d).String()), nil
}

// settings are a Config with its secrets.
type settings struct {
	Config
	cookieKey []byte
}

func (s *settings) equal(other *settings) bool { return reflect.DeepEqual(s, other) }

// same tells whether what the other one knows about the identity provider is still true.
func (p *provider) same(other *provider) bool {
	return p.callback == other.callback && reflect.DeepEqual(p.ProviderConfig, other.ProviderConfig)
}

var (
	providerRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	fileRE     = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*$`)
)

// load reads the settings file, and the secrets that it needs from dir. Nothing in the
// errors is a secret.
func load(file, dir string) (*settings, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var s settings
	if err := yaml.UnmarshalStrict(data, &s.Config); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if err := s.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if s.cookieKey, err = readKey(dir, CookieKeyFile); err != nil {
		return nil, err
	}
	for i := range s.Providers {
		p := &s.Providers[i]
		if p.Type == providerSAML {
			metadata, err := readSecret(dir, p.SAML.MetadataFile)
			if err != nil {
				return nil, err
			}
			info, err := checkMetadata(metadata, p.Issuer)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", filepath.Join(dir, p.SAML.MetadataFile), err)
			}
			p.validUntil, p.certExpires, p.certificates = info.validUntil, info.certExpires, info.certificates
			p.metadata = metadata
			continue
		}
		secret, err := readSecret(dir, p.ClientSecretFile)
		if err != nil {
			return nil, err
		}
		p.clientSecret = string(secret)
	}
	recovery, err := readRecoveryKey(dir)
	if err != nil {
		return nil, err
	}
	return &s, s.loadTokens(dir, recovery)
}

// metadataInfo is what Sartor needs to know about the metadata of a SAML provider.
type metadataInfo struct {
	validUntil, certExpires time.Time
	certificates            string
}

var errCertificate = errors.New("the metadata has a certificate for signing that Sartor can't read")

// checkMetadata reads the metadata of a SAML provider and returns when it and its certificate for
// signing expire. It refuses metadata that nobody can sign in with: without a certificate for
// signing, with one that can't be read, also beside others that can, or without a sign-in address with
// the redirect binding, every answer would be refused. Whether the metadata has expired is reported, not refused, so that it can be checked
// with a clock of its own.
func checkMetadata(metadata []byte, issuer string) (info metadataInfo, err error) {
	// With this clock nothing has expired, so the rest of an old file is checked too.
	never := samlsp.WithClock(dsig.NewFakeClockAt(time.Unix(0, 0)))
	found, err := samlsp.ParseMetadata(metadata, samlsp.WithIdentityProviderEntityID(issuer), never)
	if err != nil {
		return info, err
	}
	times := []time.Time{found.ValidUntil}
	for _, role := range found.IDPSSODescriptors {
		times = append(times, ptr.Deref(role.ValidUntil, time.Time{}))
	}
	for _, role := range found.AttributeAuthorityDescriptors {
		times = append(times, ptr.Deref(role.ValidUntil, time.Time{}))
	}
	times = slices.DeleteFunc(times, time.Time.IsZero)
	if len(times) > 0 {
		info.validUntil = slices.MinFunc(times, time.Time.Compare)
	}
	var certs []*x509.Certificate
	redirect := false
	for _, role := range found.IDPSSODescriptors {
		for _, service := range role.SingleSignOnServices {
			redirect = redirect || service.Binding == saml.HTTPRedirectBinding
		}
		for _, key := range role.KeyDescriptors {
			if key.Use != "" && key.Use != "signing" {
				continue
			}
			for _, data := range key.KeyInfo.X509Data.X509Certificates {
				der, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(data.Data), ""))
				if err != nil {
					return info, errCertificate
				}
				cert, err := x509.ParseCertificate(der)
				if err != nil {
					return info, errCertificate
				}
				certs = append(certs, cert)
			}
		}
	}
	switch {
	case len(certs) == 0:
		return info, errors.New("the metadata has no certificate for signing")
	case !redirect:
		return info, errors.New("the metadata has no sign-in address with the HTTP-Redirect binding")
	}
	fingerprints := map[string]bool{}
	for _, cert := range certs {
		if cert.NotAfter.After(info.certExpires) {
			info.certExpires = cert.NotAfter
		}
		sum := sha256.Sum256(cert.Raw)
		fingerprints[hex.EncodeToString(sum[:])] = true
	}
	all := make([]string, 0, len(fingerprints))
	for fingerprint := range fingerprints {
		all = append(all, fingerprint)
	}
	slices.Sort(all)
	info.certificates = strings.Join(all, ",")
	return info, nil
}

// loadTokens reads the tokens for SCIM. Each is for one identity provider and nothing else.
func (s *settings) loadTokens(dir string, recovery []byte) error {
	others := map[string]string{string(s.cookieKey): CookieKeyFile, string(recovery): RecoveryKeyFile}
	for _, p := range s.Providers {
		others[p.clientSecret] = p.ClientSecretFile
	}
	for i := range s.Providers {
		p := &s.Providers[i]
		if !p.SCIM.Enabled {
			continue
		}
		for _, name := range p.SCIM.TokenFiles {
			token, err := readKey(dir, name)
			if err != nil {
				return err
			}
			if other, ok := others[string(token)]; ok {
				return fmt.Errorf("%s has the same content as %s", filepath.Join(dir, name), other)
			}
			others[string(token)] = name
			p.scimTokens = append(p.scimTokens, string(token))
		}
	}
	return nil
}

// Check reads the settings like a server that starts, and asks each identity provider what it says
// about itself. warnings are about those that can't be used at the moment, which stops no server.
// Nothing in the warnings or the error is a secret.
func Check(ctx context.Context, file, dir string) (warnings []string, err error) {
	s, err := load(file, dir)
	if err != nil {
		return nil, err
	}
	client := newClient()
	for _, c := range s.Providers {
		if c.SCIM.Enabled {
			warnings = append(warnings, fmt.Sprintf("the identity provider %q has scim: only the people and groups that it sends over SCIM "+
				"count, and access rules for a \"group\" of it have no effect. docs/sign-in.md has the order of the steps", c.ID))
		}
		if c.Type == providerSAML {
			if c.expired(time.Now()) {
				warnings = append(warnings, c.expiredText())
			}
			if text := c.certText(time.Now()); text != "" {
				warnings = append(warnings, text)
			}
			continue // The rest of the metadata was checked while loading, and nothing asks the provider.
		}
		_, err := newProvider(c, s.PublicURL, client, time.Now).ask(ctx)
		var other *oidc.IssuerMismatchError
		switch {
		case errors.As(err, &other):
			return nil, fmt.Errorf("%s: the issuer of the provider %q is %q, but the provider calls itself %q",
				file, c.ID, c.Issuer, plain(other.Discovered, maxPersonName))
		case err != nil:
			warnings = append(warnings, fmt.Sprintf("the identity provider %q can't be used at the moment: %s", c.ID, plain(err.Error(), 500)))
		}
	}
	return warnings, nil
}

func readSecret(dir, name string) ([]byte, error) {
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if data = bytes.TrimSpace(data); len(data) == 0 {
		return nil, fmt.Errorf("%s is empty", path)
	}
	return data, nil
}

func readKey(dir, name string) ([]byte, error) {
	key, err := readSecret(dir, name)
	if err == nil && len(key) < minKey {
		return nil, fmt.Errorf("%s has fewer than %d characters", filepath.Join(dir, name), minKey)
	}
	return key, err
}

// readRecoveryKey returns nil when there is none.
func readRecoveryKey(dir string) ([]byte, error) {
	key, err := readKey(dir, RecoveryKeyFile)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err == nil && !random(string(key)):
		return nil, fmt.Errorf(`%s isn't random. "openssl rand -hex 32" makes a random key`, filepath.Join(dir, RecoveryKeyFile))
	}
	return key, err
}

// chosen are texts that people write, and that practically no random key has.
var chosen = []string{"password", "secret", "recovery", "changeme", "change-me", "sartor", "example", "admin", "qwerty", "123456789", "abcdefgh"}

// chosenOutsideHex are too short for a key of only hex characters: about one of 140000 random ones with
// 64 characters has one of them by chance. Of other random keys, practically none has.
var chosenOutsideHex = []string{"123456", "abcdef"}

// random is false for a key that somebody has obviously made up.
func random(key string) bool {
	different, inOrder := map[byte]bool{}, 0
	for i := range len(key) {
		different[key[i]] = true
		if i > 0 {
			if step := int(key[i]) - int(key[i-1]); -1 <= step && step <= 1 {
				inOrder++
			}
		}
	}
	for n := 1; n <= len(key)/2; n++ {
		if key[n:] == key[:len(key)-n] {
			return false // The first n characters again and again.
		}
	}
	lower, texts := strings.ToLower(key), chosen
	if strings.Trim(lower, "0123456789abcdef") != "" {
		texts = slices.Concat(chosen, chosenOutsideHex)
	}
	return len(different) >= 8 && inOrder*3 < len(key)*2 &&
		!slices.ContainsFunc(texts, func(text string) bool { return strings.Contains(lower, text) })
}

func (c *Config) check() error {
	public, err := secureURL(c.PublicURL)
	switch {
	case err != nil:
		return fmt.Errorf("publicURL: %w", err)
	case strings.Trim(public.Path, "/") != "":
		return errors.New("publicURL can't have a path, because Sartor needs its own host name")
	case len(c.Providers) == 0:
		return errors.New("providers is empty")
	}
	c.PublicURL = public.Scheme + "://" + strings.ToLower(public.Host)
	if err := c.Session.MaxAge.within("session.maxAge", defaultSession, 5*time.Minute, maxSession); err != nil {
		return err
	}
	if err := c.PersonalTokens.MaxAbsence.within("personalTokens.maxAbsence", defaultAbsence, day, maxAbsence); err != nil {
		return err
	}
	ids := map[string]bool{}
	for i := range c.Providers {
		p := &c.Providers[i]
		if err := p.check(); err != nil {
			return fmt.Errorf("providers[%d]: %w", i, err)
		}
		if ids[p.ID] {
			return fmt.Errorf("two providers have the id %q", p.ID)
		}
		ids[p.ID] = true
	}
	switch {
	case strings.TrimSpace(c.AdminGroup.ID) == "":
		return errors.New("adminGroup.id is empty: without this group nobody could give rights to others")
	case !ids[c.AdminGroup.Provider]:
		return fmt.Errorf("adminGroup.provider: there is no provider %q", c.AdminGroup.Provider)
	}
	return c.checkMCP()
}

var scopeRE = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]+$`)

func (c *Config) checkMCP() error {
	m := c.MCP
	if m == nil {
		return nil
	}
	i := slices.IndexFunc(c.Providers, func(p ProviderConfig) bool { return p.ID == m.Provider })
	if i < 0 {
		return fmt.Errorf("mcp.provider: there is no provider %q", m.Provider)
	}
	if c.Providers[i].Type != providerOIDC {
		return errors.New("mcp.provider must speak oidc, because SAML has no tokens for MCP clients")
	}
	m.Resource = cmp.Or(m.Resource, c.PublicURL+"/mcp")
	m.Audience = cmp.Or(m.Audience, m.Resource)
	m.AuthorizationServer = cmp.Or(m.AuthorizationServer, c.Providers[i].Issuer)
	for name, address := range map[string]string{"resource": m.Resource, "authorizationServer": m.AuthorizationServer} {
		if u, err := secureURL(address); err != nil {
			return fmt.Errorf("mcp.%s: %w", name, err)
		} else if u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("mcp.%s can't have a query or a fragment", name)
		}
	}
	// Tokens for every app can have these.
	if !scopeRE.MatchString(m.Scope) || slices.Contains(strings.Fields("openid profile email offline_access"), m.Scope) {
		return errors.New("mcp.scope must be one scope that the identity provider only gives to tokens for Sartor")
	}
	return nil
}

// within sets d to normal if it is missing, and checks the limits.
func (d *duration) within(name string, normal, least, most time.Duration) error {
	switch v := time.Duration(*d); {
	case v == 0:
		*d = duration(normal)
	case v < least || v > most:
		return fmt.Errorf("%s must be from %s to %s", name, least, most)
	}
	return nil
}

// The types a provider can have in the settings.
const (
	providerOIDC = "oidc"
	providerSAML = "saml"
)

func (p *ProviderConfig) check() error {
	switch p.Type {
	case "":
		p.Type = providerOIDC
	case providerOIDC, providerSAML:
	default:
		return errors.New("type must be oidc or saml")
	}
	issuer, err := secureURL(p.Issuer)
	if !providerRE.MatchString(p.ID) {
		return errors.New("id has from 1 to 32 lowercase letters, digits and hyphens, and starts and ends with a letter or digit")
	}
	if p.Type == providerSAML {
		if err := p.checkSAMLProvider(); err != nil {
			return err
		}
	} else if err := p.checkOIDCProvider(issuer, err); err != nil {
		return err
	}
	if slices.ContainsFunc(p.Scopes, func(s string) bool { return s == "" || strings.ContainsAny(s, " \t\r\n") }) {
		return errors.New("scopes has one that is empty or has a space")
	}
	if err := p.SCIM.check(); err != nil {
		return fmt.Errorf("scim: %w", err)
	}
	if p.Type == providerSAML {
		if err := p.SAML.check(); err != nil {
			return fmt.Errorf("saml: %w", err)
		}
	} else if p.SAML.MetadataFile != "" || p.SAML.SubjectAttribute != "" {
		return errors.New("saml is only for a provider with type saml")
	}
	if p.Name == "" {
		p.Name = p.ID
	}
	if p.Type == providerOIDC {
		if p.Scopes == nil {
			p.Scopes = []string{"profile", "email"}
		}
		if p.SubjectClaim == "" {
			p.SubjectClaim = "sub"
		}
	}
	if p.GroupsClaim == "" {
		p.GroupsClaim = "groups"
	}
	return nil
}

// checkOIDCProvider tells whether the settings of an OpenID Connect provider can be used.
func (p *ProviderConfig) checkOIDCProvider(issuer *url.URL, err error) error {
	switch {
	case err != nil:
		return fmt.Errorf("issuer: %w", err)
	case issuer.RawQuery != "" || issuer.Fragment != "":
		return errors.New("issuer can't have a query or a fragment")
	case p.ClientID == "":
		return errors.New("clientID is empty")
	case !fileRE.MatchString(p.ClientSecretFile):
		return errors.New("clientSecretFile must be the name of a file in the directory with the secrets")
	case p.ClientSecretFile == CookieKeyFile || p.ClientSecretFile == RecoveryKeyFile:
		return fmt.Errorf("clientSecretFile can't be %s", p.ClientSecretFile)
	}
	return nil
}

// checkSAMLProvider tells whether the settings of a SAML provider can be used.
func (p *ProviderConfig) checkSAMLProvider() error {
	switch {
	case p.Issuer == "" || len(p.Issuer) > 1024 || plain(p.Issuer, 1024) != p.Issuer:
		return errors.New("issuer is empty, too long, or has characters that are not printable: with SAML it is the entity ID of the provider")
	case p.ClientID != "":
		return errors.New("clientID is only for oidc")
	case p.ClientSecretFile != "":
		return errors.New("clientSecretFile is only for oidc")
	case len(p.Scopes) > 0:
		return errors.New("scopes is only for oidc")
	}
	return nil
}

// check tells whether the SAML settings can be used. The metadata itself is checked while loading.
func (s *SAML) check() error {
	switch {
	case !fileRE.MatchString(s.MetadataFile):
		return errors.New("metadataFile must be the name of a file in the directory with the secrets")
	case s.MetadataFile == CookieKeyFile || s.MetadataFile == RecoveryKeyFile:
		return fmt.Errorf("metadataFile can't be %s", s.MetadataFile)
	case len(s.SubjectAttribute) > 255 || plain(s.SubjectAttribute, 255) != s.SubjectAttribute || strings.ContainsAny(s.SubjectAttribute, " \t\""):
		return errors.New("subjectAttribute has characters that can't be in the name of an attribute")
	}
	return nil
}

func (c *SCIM) check() error {
	switch {
	case c.Enabled && len(c.TokenFiles) == 0:
		return errors.New("tokenFiles is empty")
	case len(c.TokenFiles) > 2:
		return errors.New("tokenFiles has more than two: one, and another one while it is replaced")
	case slices.ContainsFunc(c.TokenFiles, func(f string) bool { return !fileRE.MatchString(f) }):
		return errors.New("tokenFiles must have names of files in the directory with the secrets")
	}
	return nil
}

// secureURL parses an address that needs HTTPS, except on this computer.
func secureURL(text string) (*url.URL, error) {
	u, err := url.Parse(text)
	switch {
	case err != nil:
		return nil, errors.New("it isn't an address")
	case u.Host == "" || u.Opaque != "":
		return nil, errors.New("it must be an address such as https://sartor.example.com")
	case u.User != nil:
		return nil, errors.New("it can't have a user name")
	case u.Scheme != "https" && (u.Scheme != "http" || !isLocal(u)):
		return nil, errors.New("it must begin with https://, except for localhost")
	}
	return u, nil
}

func isLocal(u *url.URL) bool {
	host := u.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
