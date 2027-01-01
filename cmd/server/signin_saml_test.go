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
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/crewjam/saml"
	"github.com/go-logr/logr/funcr"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

// fakeSAML is an identity provider for SAML tests.
type fakeSAML struct {
	idp  *saml.IdentityProvider
	srv  *httptest.Server
	key  *rsa.PrivateKey
	cert *x509.Certificate

	// spBase is where the metadata of Sartor is.
	spBase string
	http   *http.Client

	mu   sync.Mutex
	name string
	sp   map[string]*saml.EntityDescriptor
}

func samlCert(t *testing.T, key *rsa.PrivateKey) *x509.Certificate {
	t.Helper()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake idp"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func mustSAMLURL(t *testing.T, raw string) url.URL {
	t.Helper()
	out, err := url.Parse(raw)
	require.NoError(t, err)
	return *out
}

// newFakeSAML starts an identity provider that signs in one person, Alice.
func newFakeSAML(t *testing.T) *fakeSAML {
	t.Helper()
	transport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // test servers
	f := &fakeSAML{key: signintest.NewKey(t), name: "alice-persistent-id",
		http: &http.Client{Transport: transport}, sp: map[string]*saml.EntityDescriptor{}}
	f.cert = samlCert(t, f.key)
	var idp *saml.IdentityProvider
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idp.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	idp = &saml.IdentityProvider{
		Key: f.key, Certificate: f.cert,
		MetadataURL: mustSAMLURL(t, f.srv.URL+"/metadata"), SSOURL: mustSAMLURL(t, f.srv.URL+"/sso"),
		LogoutURL: mustSAMLURL(t, f.srv.URL+"/slo"), ServiceProviderProvider: f, SessionProvider: f,
		NameIDFormats: []saml.NameIDFormat{saml.PersistentNameIDFormat},
	}
	f.idp = idp
	return f
}

func (f *fakeSAML) setNameID(name, format string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.name, f.idp.NameIDFormats = name, []saml.NameIDFormat{saml.NameIDFormat(format)}
}

// GetServiceProvider is the metadata of Sartor, as served.
func (f *fakeSAML) GetServiceProvider(_ *http.Request, id string) (*saml.EntityDescriptor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if md, ok := f.sp[id]; ok {
		return md, nil
	}
	provider, _, found := strings.Cut(strings.TrimPrefix(id, signintest.PublicURL+"/api/v2/saml/"), "/")
	if !found || provider == "" {
		return nil, errors.New("unknown service provider")
	}
	resp, err := f.http.Get(f.spBase + "/api/v2/saml/" + provider + "/metadata")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	md := &saml.EntityDescriptor{}
	err = xml.Unmarshal(body, md)
	if err == nil {
		f.sp[id] = md
	}
	return md, err
}

// GetSession is Alice, in the groups of the settings of the tests.
func (f *fakeSAML) GetSession(_ http.ResponseWriter, _ *http.Request, _ *saml.IdpAuthnRequest) *saml.Session {
	f.mu.Lock()
	name := f.name
	f.mu.Unlock()
	format := string(saml.PersistentNameIDFormat)
	if name == "alice-transient-id" {
		format = string(saml.TransientNameIDFormat)
	}
	return &saml.Session{
		ID: "session-1", Index: "index-1", CreateTime: time.Now(), ExpireTime: time.Now().Add(time.Hour),
		NameID: name, NameIDFormat: format, UserName: "alice", UserEmail: "alice@example.com",
		UserCommonName: "Alice Example",
		CustomAttributes: []saml.Attribute{{Name: "groups", Values: []saml.AttributeValue{
			{Type: "xs:string", Value: signintest.AdminGroup}, {Type: "xs:string", Value: "users"}}}},
	}
}

// InvalidateSession does nothing.
func (f *fakeSAML) InvalidateSession(http.ResponseWriter, *http.Request, *saml.IdpAuthnRequest) error {
	return nil
}

func (f *fakeSAML) metadataXML(t *testing.T) string {
	t.Helper()
	data, err := xml.Marshal(f.idp.Metadata())
	require.NoError(t, err)
	return string(data)
}

// samlServer is a server where main and other sign in with SAML.
type samlServer struct {
	f, other *fakeSAML
	g        *guarded
	settings signintest.Settings
	srv      *httptest.Server
}

func newSAMLServer(t *testing.T) *samlServer {
	t.Helper()
	s := &samlServer{f: newFakeSAML(t), other: newFakeSAML(t)}
	s.settings = signintest.NewSettings(t, signintest.NewProvider(t, "main"))
	s.settings.Write(t, "main-saml-metadata.xml", s.f.metadataXML(t))
	s.settings.Write(t, "other-saml-metadata.xml", s.other.metadataXML(t))
	s.settings.WriteFile(t, "publicURL: "+signintest.PublicURL+"\n"+
		"adminGroup: {provider: main, id: "+signintest.AdminGroup+"}\nproviders:\n"+
		"  - {id: main, name: \"Login with main\", type: saml, issuer: \""+s.f.idp.Metadata().EntityID+
		"\", saml: {metadataFile: main-saml-metadata.xml}}\n"+
		"  - {id: other, name: \"Other\", type: saml, issuer: \""+s.other.idp.Metadata().EntityID+
		"\", saml: {metadataFile: other-saml-metadata.xml}}\n")
	s.g = newGuardedWith(t, &s.settings)
	s.srv = httptest.NewTLSServer(s.g.Handler)
	t.Cleanup(s.srv.Close)
	s.f.spBase, s.other.spBase = s.srv.URL, s.srv.URL
	return s
}

func samlClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	transport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // test servers
	return &http.Client{Jar: jar, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var (
	samlFormField = regexp.MustCompile(`name="([A-Za-z]+)" value="([^"]*)"`)
	samlFormAct   = regexp.MustCompile(`<form[^>]*action="([^"]*)"`)
)

// samlFields reads the hidden fields and the action of an auto-posted form.
func samlFields(body string) (url.Values, string) {
	fields := url.Values{}
	for _, m := range samlFormField.FindAllStringSubmatch(body, -1) {
		fields.Set(m[1], html.UnescapeString(m[2]))
	}
	action := ""
	if m := samlFormAct.FindStringSubmatch(body); m != nil {
		action = html.UnescapeString(m[1])
	}
	return fields, action
}

// begin starts a sign-in at provider and answers it at the fake identity provider.
func (s *samlServer) begin(t *testing.T, client *http.Client, provider string, idp *fakeSAML) (url.Values, string) {
	t.Helper()
	resp, err := client.Get(s.srv.URL + "/api/v2/auth/login/" + provider + "?return=/workloads")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	request := resp.Header.Get("Location")
	require.NotEmpty(t, request)
	// The request goes to whichever identity provider is asked to answer it.
	target, err := url.Parse(request)
	require.NoError(t, err)
	there, err := url.Parse(idp.srv.URL + "/sso")
	require.NoError(t, err)
	target.Scheme, target.Host = there.Scheme, there.Host
	answer, err := client.Get(target.String())
	require.NoError(t, err)
	defer func() { _ = answer.Body.Close() }()
	require.Equal(t, http.StatusOK, answer.StatusCode, "the identity provider didn't answer the request")
	body, err := io.ReadAll(answer.Body)
	require.NoError(t, err)
	return samlFields(string(body))
}

// post sends an answer to the ACS of this server.
func (s *samlServer) post(t *testing.T, client *http.Client, acs string, form url.Values) *http.Response {
	t.Helper()
	target, err := url.Parse(acs)
	require.NoError(t, err)
	here, err := url.Parse(s.srv.URL)
	require.NoError(t, err)
	target.Scheme, target.Host = here.Scheme, here.Host
	req, err := http.NewRequest(http.MethodPost, target.String(), strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := client.Do(req)
	require.NoError(t, err)
	return resp
}

func samlRefused(t *testing.T, resp *http.Response) {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("Location"), "/sign-in?error=")
}

func samlSignedIn(t *testing.T, resp *http.Response) {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, signintest.PublicURL+"/workloads", resp.Header.Get("Location"))
}

// callerOf2 returns role and name of who the session cookie of client says.
func (s *samlServer) callerOf2(t *testing.T, client *http.Client) (string, string) {
	t.Helper()
	resp, err := client.Get(s.srv.URL + "/api/v2/auth/session")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Caller *struct {
			Role    string `json:"role"`
			Subject *struct {
				Name string `json:"name"`
			} `json:"subject"`
		} `json:"caller"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	if out.Caller == nil || out.Caller.Subject == nil {
		return "", ""
	}
	return out.Caller.Role, out.Caller.Subject.Name
}

// pendingCookie returns the cookie of the begun sign-in in this jar.
func (s *samlServer) pendingCookie(t *testing.T, client *http.Client) *http.Cookie {
	t.Helper()
	here, err := url.Parse(s.srv.URL)
	require.NoError(t, err)
	for _, c := range client.Jar.Cookies(here) {
		if strings.Contains(c.Name, "sartor-login-") && c.Value != "" {
			return c
		}
	}
	t.Fatal("no begun sign-in in the jar")
	return nil
}

func (s *samlServer) usersWith(t *testing.T, subject string) int {
	t.Helper()
	var n int
	require.NoError(t, s.g.db.Query(t.Context(), scanInto(&n), "SELECT count(*) FROM users WHERE subject = $1", subject))
	return n
}

// resign signs the assertion in text with key and cert again, after change changed it.
func resign(t *testing.T, text string, key *rsa.PrivateKey, cert *x509.Certificate,
	change func(assertion *etree.Element)) string {
	t.Helper()
	doc := etree.NewDocument()
	require.NoError(t, doc.ReadFromString(text))
	var assertion, parent *etree.Element
	var walk func(el *etree.Element)
	walk = func(el *etree.Element) {
		for _, child := range el.ChildElements() {
			if child.Tag == "Assertion" {
				assertion, parent = child, el
			}
			walk(child)
		}
	}
	walk(doc.Root())
	require.NotNil(t, assertion)
	for _, child := range assertion.ChildElements() {
		if child.Tag == "Signature" {
			assertion.RemoveChild(child)
		}
	}
	change(assertion)
	ctx, err := dsig.NewSigningContext(key, [][]byte{cert.Raw})
	require.NoError(t, err)
	ctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	require.NoError(t, ctx.SetSignatureMethod(dsig.RSASHA256SignatureMethod))
	signed, err := ctx.SignEnveloped(assertion)
	require.NoError(t, err)
	for i, child := range parent.Child {
		if child == assertion {
			parent.Child[i] = signed
		}
	}
	// The response as a whole is signed too, over the assertion.
	root := doc.Root()
	for _, child := range root.ChildElements() {
		if child.Tag == "Signature" {
			root.RemoveChild(child)
		}
	}
	signedRoot, err := ctx.SignEnveloped(root)
	require.NoError(t, err)
	for i, child := range doc.Child {
		if child == root {
			doc.Child[i] = signedRoot
		}
	}
	out, err := doc.WriteToString()
	require.NoError(t, err)
	return out
}

func findTag(el *etree.Element, tag string) *etree.Element {
	if el.Tag == tag {
		return el
	}
	for _, child := range el.ChildElements() {
		if found := findTag(child, tag); found != nil {
			return found
		}
	}
	return nil
}

var (
	samlAssertionRE = regexp.MustCompile(`(?s)<(?:\w+:)?Assertion[\s>].*?</(?:\w+:)?Assertion>`)
	samlIdentRE     = regexp.MustCompile(`InResponseTo="([^"]+)"`)
	samlSignRE      = regexp.MustCompile(`(?s)<(?:[\w.-]+:)?Signature(?:\s[^>]*)?>.*?</(?:[\w.-]+:)?Signature\s*>`)
)

// evilAssertion is an unsigned assertion for mallory, in the shape the tests expect.
func evilAssertion(issuer, entity, acs, inResponseTo, id string) string {
	format := time.RFC3339
	now := time.Now().UTC()
	return `<saml:Assertion xmlns:saml="urn:oasis:names:tc:SAML:2.0:assertion" ID="` + id +
		`" Version="2.0" IssueInstant="` + now.Format(format) + `"><saml:Issuer>` + issuer +
		`</saml:Issuer><saml:Subject><saml:NameID Format="urn:oasis:names:tc:SAML:2.0:nameid-format:persistent">` +
		`mallory-persistent-id</saml:NameID><saml:SubjectConfirmation Method="urn:oasis:names:tc:SAML:2.0:cm:bearer">` +
		`<saml:SubjectConfirmationData InResponseTo="` + inResponseTo + `" Recipient="` + acs +
		`" NotOnOrAfter="` + now.Add(time.Hour).Format(format) + `"/></saml:SubjectConfirmation></saml:Subject>` +
		`<saml:Conditions NotBefore="` + now.Add(-time.Minute).Format(format) + `" NotOnOrAfter="` +
		now.Add(time.Hour).Format(format) + `"><saml:AudienceRestriction><saml:Audience>` + entity +
		`</saml:Audience></saml:AudienceRestriction></saml:Conditions><saml:AttributeStatement>` +
		`<saml:Attribute Name="groups"><saml:AttributeValue>platform-admins</saml:AttributeValue></saml:Attribute>` +
		`</saml:AttributeStatement></saml:Assertion>`
}

func TestSAML_SignIn(t *testing.T) {
	s := newSAMLServer(t)

	// The metadata of Sartor for the provider.
	resp, err := samlClient(t).Get(s.srv.URL + "/api/v2/saml/main/metadata")
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), signintest.PublicURL+"/api/v2/saml/main/metadata")
	assert.Contains(t, string(body), signintest.PublicURL+"/api/v2/saml/main/acs")
	resp, err = samlClient(t).Get(s.srv.URL + "/api/v2/saml/nope/metadata")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	// A return that isn't a path here is refused before anything else.
	resp, err = samlClient(t).Get(s.srv.URL + "/api/v2/auth/login/main?return=//evil.example")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	client := samlClient(t)
	form, acs := s.begin(t, client, "main", s.f)
	samlSignedIn(t, s.post(t, client, acs, form))
	role, name := s.callerOf2(t, client)
	assert.Equal(t, "admin", role)
	assert.Equal(t, "Alice Example", name)
	require.Equal(t, 1, s.usersWith(t, "alice-persistent-id"))

	// The providers of the session say that this one speaks SAML.
	resp, err = client.Get(s.srv.URL + "/api/v2/auth/session")
	require.NoError(t, err)
	var session struct {
		SignIn struct {
			Providers []struct {
				ID, Type string
			} `json:"providers"`
		} `json:"signIn"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&session))
	_ = resp.Body.Close()
	require.Len(t, session.SignIn.Providers, 2)
	assert.Equal(t, "saml", session.SignIn.Providers[0].Type)

	// Signing out works, and the next answer from the provider is still refused
	// without a begun sign-in.
	req, err := http.NewRequest(http.MethodPost, s.srv.URL+"/api/v2/auth/logout", nil)
	require.NoError(t, err)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err = client.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	role, _ = s.callerOf2(t, client)
	assert.Empty(t, role)
}

// restarted is one more server with the same database and the settings as they are now.
func (s *samlServer) restarted(t *testing.T) *samlServer {
	t.Helper()
	next := *s
	next.g = newGuardedOn(t, s.g.db, &s.settings, testKeys)
	next.srv = httptest.NewTLSServer(next.g.Handler)
	t.Cleanup(next.srv.Close)
	return &next
}

// problem returns what the server says is wrong with a provider, for who hasn't signed in.
func (s *samlServer) problem(t *testing.T, provider string) string {
	t.Helper()
	rec := do(s.g, http.MethodGet, "/api/v2/auth/session", nil, "")
	require.Equal(t, http.StatusOK, rec.Code)
	var session apiv2.Session
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &session))
	for _, p := range session.SignIn.Providers {
		if p.ID == provider {
			return ptr.Deref(p.Problem, "")
		}
	}
	t.Fatalf("there is no provider %s", provider)
	return ""
}

func writeMetadata(t *testing.T, s *samlServer, md *saml.EntityDescriptor) {
	t.Helper()
	data, err := xml.Marshal(md)
	require.NoError(t, err)
	s.settings.Write(t, "main-saml-metadata.xml", string(data))
}

// TestAttack_SAML_OldMetadata has metadata that has expired, before a server starts and while it runs.
func TestAttack_SAML_OldMetadata(t *testing.T) {
	s := newSAMLServer(t)
	s.settings.Write(t, "recovery-key", signintest.RandomKey("recovery"))
	client := samlClient(t)
	form, acs := s.begin(t, client, "main", s.f)
	signedIn := samlClient(t)
	firstForm, _ := s.begin(t, signedIn, "main", s.f)
	samlSignedIn(t, s.post(t, signedIn, acs, firstForm))
	here, err := url.Parse(s.srv.URL)
	require.NoError(t, err)
	cookies := client.Jar.Cookies(here)
	assert.Empty(t, s.problem(t, "main"))

	for name, change := range map[string]func(md *saml.EntityDescriptor){
		"provider": func(md *saml.EntityDescriptor) { md.ValidUntil = time.Now().Add(-time.Hour) },
		"role": func(md *saml.EntityDescriptor) {
			md.IDPSSODescriptors[0].ValidUntil = new(time.Now().Add(-time.Hour))
		},
		"while it runs": func(md *saml.EntityDescriptor) { md.ValidUntil = time.Now().Add(time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			md := s.f.idp.Metadata()
			change(md)
			writeMetadata(t, s, md)
			old := s.restarted(t)
			require.Eventually(t, func() bool { return old.problem(t, "main") == "metadata_expired" }, 10*time.Second, 50*time.Millisecond)
			assert.Empty(t, old.problem(t, "other"))

			refused := func(resp *http.Response) {
				t.Helper()
				defer func() { _ = resp.Body.Close() }()
				assert.Equal(t, http.StatusFound, resp.StatusCode)
				assert.Equal(t, refusedWith("metadata_expired"), resp.Header.Get("Location"))
				for _, c := range resp.Cookies() {
					assert.NotEqual(t, sessionCookie, c.Name)
				}
			}
			resp, err := samlClient(t).Get(old.srv.URL + "/api/v2/auth/login/main")
			require.NoError(t, err)
			refused(resp)
			// This answer is right in everything else.
			browser := samlClient(t)
			there, err := url.Parse(old.srv.URL)
			require.NoError(t, err)
			browser.Jar.SetCookies(there, cookies)
			refused(old.post(t, browser, acs, form))

			resp, err = samlClient(t).Get(old.srv.URL + "/api/v2/saml/main/metadata")
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode, "an admin can need it for the new metadata")

			assert.Equal(t, http.StatusOK, do(old.g, http.MethodGet, "/api/v2/clusters", bearer(testAPIKey), "").Code)
			assert.Equal(t, http.StatusOK, do(old.g, http.MethodGet, "/api/v2/clusters",
				bearer(old.g.key(apikey.Key{Role: access.Viewer})), "").Code)
			recovered := signintest.NewBrowser(old.g)
			require.Equal(t, http.StatusNoContent,
				recovered.Send(http.MethodPost, "/api/v2/auth/recovery", `{"key": "`+signintest.RandomKey("recovery")+`"}`).Code)
			assert.Equal(t, http.StatusOK, recovered.Send(http.MethodGet, "/api/v2/users", "").Code)
			signedIn.Jar.SetCookies(there, signedIn.Jar.Cookies(here))
			role, _ := old.callerOf2(t, signedIn)
			assert.Equal(t, "admin", role, "sessions go on")
			other := samlClient(t)
			otherForm, otherACS := old.begin(t, other, "other", s.other)
			samlSignedIn(t, old.post(t, other, otherACS, otherForm))

			var said strings.Builder
			var mu sync.Mutex
			flags := signInFlags{config: s.settings.File, secrets: s.settings.Dir}
			people, err := flags.start(s.g.db, s.g.log, funcr.New(func(_, args string) {
				mu.Lock()
				defer mu.Unlock()
				said.WriteString(args)
			}, funcr.Options{}))
			require.NoError(t, err)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			go people.Run(ctx, func(context.Context) {})
			assert.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return strings.Contains(said.String(), "SAML sign-in is off") && strings.Contains(said.String(), "main-saml-metadata.xml expired at")
			}, 10*time.Second, 20*time.Millisecond)
		})
	}

	writeMetadata(t, s, s.f.idp.Metadata())
	renewed := s.restarted(t)
	assert.Empty(t, renewed.problem(t, "main"))
	client = samlClient(t)
	form, acs = renewed.begin(t, client, "main", s.f)
	samlSignedIn(t, renewed.post(t, client, acs, form))
}

// TestAttack_SAML_NewCertificate changes the certificate of a provider: first both are in its
// metadata, and then only the new one.
func TestAttack_SAML_NewCertificate(t *testing.T) {
	s := newSAMLServer(t)
	next := newFakeSAML(t)
	*next.idp = *s.f.idp
	next.idp.Key, next.idp.Certificate, next.spBase = next.key, next.cert, s.srv.URL
	try := func(s *samlServer, idp *fakeSAML) *http.Response {
		client := samlClient(t)
		form, acs := s.begin(t, client, "main", idp)
		return s.post(t, client, acs, form)
	}
	samlSignedIn(t, try(s, s.f))
	samlRefused(t, try(s, next))

	both := s.f.idp.Metadata()
	both.IDPSSODescriptors[0].KeyDescriptors = append(both.IDPSSODescriptors[0].KeyDescriptors,
		next.idp.Metadata().IDPSSODescriptors[0].KeyDescriptors...)
	writeMetadata(t, s, both)
	during := s.restarted(t)
	samlSignedIn(t, try(during, s.f))
	samlSignedIn(t, try(during, next))
	assert.Equal(t, 1, s.usersWith(t, "alice-persistent-id"), "it is the same person")

	writeMetadata(t, s, next.idp.Metadata())
	after := s.restarted(t)
	samlRefused(t, try(after, s.f))
	samlSignedIn(t, try(after, next))
}

func TestAttack_SAML(t *testing.T) {
	s := newSAMLServer(t)
	entity := signintest.PublicURL + "/api/v2/saml/main/metadata"
	acsURL := signintest.PublicURL + "/api/v2/saml/main/acs"

	answer := func(t *testing.T, client *http.Client) (url.Values, string, string) {
		t.Helper()
		form, acs := s.begin(t, client, "main", s.f)
		raw, err := base64.StdEncoding.DecodeString(form.Get("SAMLResponse"))
		require.NoError(t, err)
		return form, acs, string(raw)
	}
	withXML := func(form url.Values, text string) url.Values {
		out := url.Values{}
		for k, v := range form {
			out[k] = v
		}
		out.Set("SAMLResponse", base64.StdEncoding.EncodeToString([]byte(text)))
		return out
	}

	t.Run("resigned without change counts", func(t *testing.T) {
		client := samlClient(t)
		form, acs, text := answer(t, client)
		samlSignedIn(t, s.post(t, client, acs, withXML(form, resign(t, text, s.f.key, s.f.cert, func(*etree.Element) {}))))
	})

	t.Run("unsigned", func(t *testing.T) {
		client := samlClient(t)
		form, acs, text := answer(t, client)
		samlRefused(t, s.post(t, client, acs, withXML(form, samlSignRE.ReplaceAllString(text, ""))))
	})

	t.Run("name changed after signing", func(t *testing.T) {
		client := samlClient(t)
		form, acs, text := answer(t, client)
		text = strings.Replace(text, "alice-persistent-id", "mallory-persistent-id", 1)
		samlRefused(t, s.post(t, client, acs, withXML(form, text)))
		assert.Zero(t, s.usersWith(t, "mallory-persistent-id"))
	})

	// A second identity provider with the entity ID of the first, but another key.
	same := newFakeSAML(t)
	*same.idp = *s.f.idp
	same.idp.Key, same.idp.Certificate = same.key, same.cert
	same.spBase = s.srv.URL

	t.Run("signed by another key", func(t *testing.T) {
		client := samlClient(t)
		form, acs := s.begin(t, client, "main", same)
		samlRefused(t, s.post(t, client, acs, form))
	})

	t.Run("signed with SHA-1", func(t *testing.T) {
		sha1 := newFakeSAML(t)
		*sha1.idp = *s.f.idp
		sha1.idp.Key, sha1.idp.Certificate = s.f.key, s.f.cert
		sha1.idp.SignatureMethod = dsig.RSASHA1SignatureMethod
		sha1.spBase = s.srv.URL
		client := samlClient(t)
		form, acs := s.begin(t, client, "main", sha1)
		samlRefused(t, s.post(t, client, acs, form))
	})

	t.Run("from another provider", func(t *testing.T) {
		client := samlClient(t)
		form, acs, _ := answer(t, client)
		otherForm, _ := s.begin(t, samlClient(t), "other", s.other)
		form.Set("RelayState", otherForm.Get("RelayState"))
		samlRefused(t, s.post(t, client, acs, form))
	})

	t.Run("answer of main at the callback of other", func(t *testing.T) {
		client := samlClient(t)
		_, otherACS := s.begin(t, client, "other", s.other)
		form, _, _ := answer(t, client)
		samlRefused(t, s.post(t, client, otherACS, form))
	})

	t.Run("unrequested", func(t *testing.T) {
		form, acs, _ := answer(t, samlClient(t))
		samlRefused(t, s.post(t, samlClient(t), acs, form))
	})

	t.Run("in another browser", func(t *testing.T) {
		form, acs, _ := answer(t, samlClient(t))
		browser := samlClient(t)
		s.begin(t, browser, "main", s.f)
		samlRefused(t, s.post(t, browser, acs, form))
	})

	t.Run("repeated", func(t *testing.T) {
		client := samlClient(t)
		form, acs, _ := answer(t, client)
		pending := s.pendingCookie(t, client)
		samlSignedIn(t, s.post(t, client, acs, form))
		// The same answer, with the cookie of the begun sign-in still in hand.
		again := samlClient(t)
		here, err := url.Parse(s.srv.URL)
		require.NoError(t, err)
		again.Jar.SetCookies(here, []*http.Cookie{pending})
		samlRefused(t, s.post(t, again, acs, form))
	})

	t.Run("repeated on two servers at once", func(t *testing.T) {
		client := samlClient(t)
		form, acs, _ := answer(t, client)
		pending := s.pendingCookie(t, client)
		samlSignedIn(t, s.post(t, client, acs, form))
		second := newGuardedOn(t, s.g.db, &s.settings, testKeys)
		srv2 := httptest.NewTLSServer(second.Handler)
		defer srv2.Close()
		again := samlClient(t)
		here, err := url.Parse(srv2.URL)
		require.NoError(t, err)
		again.Jar.SetCookies(here, []*http.Cookie{pending})
		target, err := url.Parse(acs)
		require.NoError(t, err)
		target.Scheme, target.Host = here.Scheme, here.Host
		req, err := http.NewRequest(http.MethodPost, target.String(), strings.NewReader(form.Encode()))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := again.Do(req)
		require.NoError(t, err)
		samlRefused(t, resp)
	})

	for name, change := range map[string]func(a *etree.Element){
		"wrong audience": func(a *etree.Element) {
			findTag(a, "Audience").SetText("https://elsewhere.example/metadata")
		},
		"wrong recipient": func(a *etree.Element) {
			data := findTag(a, "SubjectConfirmationData")
			for i := range data.Attr {
				if data.Attr[i].Key == "Recipient" {
					data.Attr[i].Value = "https://elsewhere.example/acs"
				}
			}
		},
		"expired": func(a *etree.Element) {
			past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			for i := range a.Attr {
				if a.Attr[i].Key == "NotOnOrAfter" {
					a.Attr[i].Value = past
				}
			}
			data := findTag(a, "SubjectConfirmationData")
			for i := range data.Attr {
				if data.Attr[i].Key == "NotOnOrAfter" {
					data.Attr[i].Value = past
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := samlClient(t)
			form, acs, text := answer(t, client)
			samlRefused(t, s.post(t, client, acs, withXML(form, resign(t, text, s.f.key, s.f.cert, change))))
		})
	}

	for name, late := range map[string]string{"not valid yet": "Conditions", "not confirmed yet": "SubjectConfirmationData"} {
		t.Run(name, func(t *testing.T) {
			client := samlClient(t)
			form, acs, text := answer(t, client)
			change := func(from time.Duration) func(a *etree.Element) {
				return func(a *etree.Element) {
					findTag(a, late).CreateAttr("NotBefore", time.Now().Add(from).UTC().Format(time.RFC3339))
				}
			}
			samlRefused(t, s.post(t, client, acs, withXML(form, resign(t, text, s.f.key, s.f.cert, change(30*time.Minute)))))
			client = samlClient(t)
			form, acs, text = answer(t, client)
			samlSignedIn(t, s.post(t, client, acs, withXML(form, resign(t, text, s.f.key, s.f.cert, change(-time.Minute)))))
		})
	}

	t.Run("transient NameID", func(t *testing.T) {
		s.f.setNameID("alice-transient-id", string(saml.TransientNameIDFormat))
		defer s.f.setNameID("alice-persistent-id", string(saml.PersistentNameIDFormat))
		client := samlClient(t)
		form, acs := s.begin(t, client, "main", s.f)
		samlRefused(t, s.post(t, client, acs, form))
	})

	t.Run("comment in the name", func(t *testing.T) {
		client := samlClient(t)
		form, acs, text := answer(t, client)
		text = strings.Replace(text, ">alice-persistent-id<", ">alice<!--x-->-persistent-id<", 1)
		text = resign(t, text, s.f.key, s.f.cert, func(*etree.Element) {})
		resp := s.post(t, client, acs, withXML(form, text))
		if strings.Contains(resp.Header.Get("Location"), "error=") {
			_ = resp.Body.Close()
		} else {
			samlSignedIn(t, resp)
			// The signed attributes belong to Alice; a name cut at the comment
			// must not have made a person of its own.
			assert.Zero(t, s.usersWith(t, "alice"))
			_, name := s.callerOf2(t, client)
			assert.Equal(t, "Alice Example", name)
		}
	})

	t.Run("entity expansion", func(t *testing.T) {
		client := samlClient(t)
		form, acs, _ := answer(t, client)
		laughs := `<?xml version="1.0"?><!DOCTYPE lolz [<!ENTITY lol "lollollollollollollollollollol">` +
			`<!ENTITY lol2 "&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;">` +
			`<!ENTITY lol3 "&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;">` +
			`<!ENTITY lol4 "&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;">]><lolz>&lol4;</lolz>`
		samlRefused(t, s.post(t, client, acs, withXML(form, laughs)))
	})

	t.Run("deeply nested", func(t *testing.T) {
		client := samlClient(t)
		form, acs, _ := answer(t, client)
		deep := strings.Repeat("<a>", 100000) + strings.Repeat("</a>", 100000)
		samlRefused(t, s.post(t, client, acs, withXML(form, deep)))
	})

	t.Run("very large", func(t *testing.T) {
		client := samlClient(t)
		form, acs, _ := answer(t, client)
		form.Set("SAMLResponse", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 5<<20))))
		samlRefused(t, s.post(t, client, acs, form))
	})

	// The eight published shapes of signature wrapping, in the usual numbering:
	// another assertion before or after the signed one, the signed one inside
	// the other, in its advice or extensions, with a copied ID, or with the
	// signature of the signed one in it.
	wraps := map[string]func(signed, evil, signature string) string{
		"evil before signed": func(signed, evil, _ string) string { return evil + signed },
		"evil after signed":  func(signed, evil, _ string) string { return signed + evil },
		"signed in advice": func(signed, evil, _ string) string {
			return strings.ReplaceAll(evil, "</saml:AttributeStatement>", "<saml:Advice>"+signed+"</saml:Advice></saml:AttributeStatement>")
		},
		"signed inside evil": func(signed, evil, _ string) string {
			return strings.Replace(evil, "</saml:Assertion>", signed+"</saml:Assertion>", 1)
		},
		"evil with the same ID, before": func(signed, evil, _ string) string {
			return strings.Replace(evil, `ID="_evil"`, `ID="`+samlID(signed)+`"`, 1) + signed
		},
		"evil with the same ID, after": func(signed, evil, _ string) string {
			return signed + strings.Replace(evil, `ID="_evil"`, `ID="`+samlID(signed)+`"`, 1)
		},
		"signature copied into evil": func(signed, evil, signature string) string {
			evil = strings.Replace(evil, `</saml:Issuer>`, "</saml:Issuer>"+signature, 1)
			return evil + signed
		},
		"evil in extensions": func(signed, evil, _ string) string {
			return "<samlp:Extensions xmlns:samlp=\"urn:oasis:names:tc:SAML:2.0:protocol\">" + evil + "</samlp:Extensions>" + signed
		},
	}
	for name, wrap := range wraps {
		t.Run("wrapping: "+name, func(t *testing.T) {
			client := samlClient(t)
			form, acs, text := answer(t, client)
			signed := samlAssertionRE.FindString(text)
			require.NotEmpty(t, signed)
			inResponseTo := samlIdentRE.FindStringSubmatch(text)[1]
			evil := evilAssertion(s.f.idp.Metadata().EntityID, entity, acsURL, inResponseTo, "_evil")
			resp := s.post(t, client, acs, withXML(form, strings.Replace(text, signed, wrap(signed, evil, samlSignRE.FindString(signed)), 1)))
			if strings.Contains(resp.Header.Get("Location"), "error=") {
				_ = resp.Body.Close()
				return
			}
			// Accepted only as the person the signature belongs to.
			samlSignedIn(t, resp)
			assert.Zero(t, s.usersWith(t, "mallory-persistent-id"))
			_, who := s.callerOf2(t, client)
			assert.Equal(t, "Alice Example", who)
		})
	}
}

func samlID(assertion string) string {
	m := regexp.MustCompile(`<(?:\w+:)?Assertion[^>]*\bID="([^"]+)"`).FindStringSubmatch(assertion)
	return m[1]
}

// TestAttack_SAML_NoEvent has a database that can't store events, so a sign-in with SAML creates
// no user and no session either.
func TestAttack_SAML_NoEvent(t *testing.T) {
	s := newSAMLServer(t)
	client := samlClient(t)
	_, err := s.g.db.Exec(t.Context(), `CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql
			AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
		CREATE TRIGGER refuse BEFORE INSERT ON audit_events FOR EACH STATEMENT EXECUTE FUNCTION refuse()`)
	require.NoError(t, err)
	form, acs := s.begin(t, client, "main", s.f)
	resp := s.post(t, client, acs, form)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode, "the sign-in can't be stored")
	_ = resp.Body.Close()
	assert.Equal(t, 0, s.usersWith(t, "alice-persistent-id"), "no user was created")
	_, err = s.g.db.Exec(t.Context(), "DROP TRIGGER refuse ON audit_events")
	require.NoError(t, err)
	form, acs = s.begin(t, client, "main", s.f)
	resp = s.post(t, client, acs, form)
	samlSignedIn(t, resp)
	assert.Equal(t, 1, s.usersWith(t, "alice-persistent-id"))
	role, _ := s.callerOf2(t, client)
	assert.Equal(t, "admin", role)
}

// changed replaces one part of the settings and starts a server with them.
func (s *samlServer) changed(t *testing.T, old, with string) *samlServer {
	t.Helper()
	text, err := os.ReadFile(s.settings.File)
	require.NoError(t, err)
	require.Contains(t, string(text), old)
	s.settings.WriteFile(t, strings.Replace(string(text), old, with, 1))
	return s.restarted(t)
}

// answered signs in with an answer in which change has changed the assertion before it was signed.
func (s *samlServer) answered(t *testing.T, change func(assertion *etree.Element)) (*http.Client, *http.Response) {
	t.Helper()
	client := samlClient(t)
	form, acs := s.begin(t, client, "main", s.f)
	raw, err := base64.StdEncoding.DecodeString(form.Get("SAMLResponse"))
	require.NoError(t, err)
	form.Set("SAMLResponse", base64.StdEncoding.EncodeToString([]byte(resign(t, string(raw), s.f.key, s.f.cert, change))))
	return client, s.post(t, client, acs, form)
}

// samlAttribute adds an attribute, or replaces the one with this name.
func samlAttribute(assertion *etree.Element, name string, values ...string) {
	all := findTag(assertion, "AttributeStatement")
	for _, old := range all.ChildElements() {
		if old.SelectAttrValue("Name", "") == name {
			all.RemoveChild(old)
		}
	}
	at := all.CreateElement(all.Space + ":Attribute")
	at.CreateAttr("Name", name)
	for _, v := range values {
		at.CreateElement(all.Space + ":AttributeValue").SetText(v)
	}
}

// TestAttack_SAML_SubjectAttribute has people who are known by an attribute, not by the NameID.
func TestAttack_SAML_SubjectAttribute(t *testing.T) {
	s := newSAMLServer(t)
	s = s.changed(t, "metadataFile: main-saml-metadata.xml", "metadataFile: main-saml-metadata.xml, subjectAttribute: employee")
	with := func(values ...string) func(*etree.Element) {
		return func(a *etree.Element) { samlAttribute(a, "employee", values...) }
	}
	client, resp := s.answered(t, with("e-1"))
	samlSignedIn(t, resp)
	role, _ := s.callerOf2(t, client)
	assert.Equal(t, "admin", role)

	// Another NameID is still the same person, also one that changes each time.
	s.f.setNameID("alice-transient-id", string(saml.TransientNameIDFormat))
	_, resp = s.answered(t, with("e-1"))
	samlSignedIn(t, resp)
	assert.Equal(t, 1, s.usersWith(t, "e-1"))
	assert.Zero(t, s.usersWith(t, "alice-transient-id"))

	for name, change := range map[string]func(*etree.Element){
		"none":         func(*etree.Element) {},
		"two values":   with("e-1", "e-2"),
		"empty":        with(""),
		"no value":     with(),
		"line break":   with("e-1\ne-2"),
		"very long":    with(strings.Repeat("e", 300)),
		"another name": func(a *etree.Element) { samlAttribute(a, "Employee", "e-1") },
		"twice as well": func(a *etree.Element) {
			samlAttribute(a, "employee", "e-1")
			samlAttribute(a, "x", "e-2")
			renameAttribute(a, "x", "employee")
		},
	} {
		client, resp := s.answered(t, change)
		assert.Equal(t, refusedWith("failed"), resp.Header.Get("Location"), name)
		_ = resp.Body.Close()
		role, _ := s.callerOf2(t, client)
		assert.Empty(t, role, name)
	}
	var people int
	require.NoError(t, s.g.db.Query(t.Context(), scanInto(&people), "SELECT count(*) FROM users"))
	assert.Equal(t, 1, people)
}

func renameAttribute(assertion *etree.Element, from, to string) {
	for _, at := range findTag(assertion, "AttributeStatement").ChildElements() {
		if at.SelectAttrValue("Name", "") == from {
			at.CreateAttr("Name", to)
		}
	}
}

// TestSAML_Attributes has answers with other names and groups than usual.
func TestSAML_Attributes(t *testing.T) {
	s := newSAMLServer(t)
	many := make([]string, 1001)
	for i := range many {
		many[i] = fmt.Sprintf("CN=group-%d,OU=Groups,OU=Engineering,DC=corp,DC=example,DC=com", i)
	}
	bare := func(a *etree.Element) {
		all := findTag(a, "AttributeStatement")
		for _, at := range all.ChildElements() {
			all.RemoveChild(at)
		}
	}
	for name, tt := range map[string]struct {
		change           func(*etree.Element)
		role, who, cause string
	}{
		"nothing": {func(a *etree.Element) { bare(a); samlAttribute(a, "other", "x") }, "none", "alice-persistent-id", "no_groups"},
		"only an email": {func(a *etree.Element) { bare(a); samlAttribute(a, "email", "alice@example.com") }, "none",
			"alice@example.com", "no_groups"},
		// Such an answer is longer than any other request may be.
		"hundreds of groups": {func(a *etree.Element) {
			samlAttribute(a, "groups", append(slices.Clone(many[:900]), signintest.AdminGroup)...)
		}, "admin", "Alice Example", ""},
		"groups twice": {func(a *etree.Element) {
			samlAttribute(a, "groups", signintest.AdminGroup, signintest.AdminGroup, "", strings.Repeat("g", 2000))
		}, "admin", "Alice Example", ""},
	} {
		client, resp := s.answered(t, tt.change)
		require.Equal(t, signintest.PublicURL+"/workloads", resp.Header.Get("Location"), name)
		_ = resp.Body.Close()
		resp, err := client.Get(s.srv.URL + "/api/v2/auth/session")
		require.NoError(t, err)
		var session apiv2.Session
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&session))
		_ = resp.Body.Close()
		assert.Equal(t, tt.role, session.Caller.Role, name)
		assert.Equal(t, tt.who, session.Caller.Subject.Name, name)
		assert.Equal(t, tt.cause, ptr.Deref(session.Caller.NoAccess, apiv2.NoAccess{}).Code, name)
	}

	_, resp := s.answered(t, func(a *etree.Element) { samlAttribute(a, "groups", many...) })
	assert.Equal(t, refusedWith("failed"), resp.Header.Get("Location"), "more than the library takes")
	_ = resp.Body.Close()
	var reason string
	require.NoError(t, s.g.db.Query(t.Context(), scanInto(&reason),
		"SELECT reason FROM audit_events WHERE action = 'session.refused'"))
	assert.Equal(t, "the answer has too many parts, for example too many groups", reason)
}

// TestAttack_SAML_SCIM has a provider that also sends people. A right answer isn't enough for anybody else.
func TestAttack_SAML_SCIM(t *testing.T) {
	s := newSAMLServer(t)
	s.settings.Write(t, "main-scim-token", signintest.SCIMToken("main")+"\n")
	s = s.changed(t, "{id: main,", "{scim: {enabled: true, tokenFiles: [main-scim-token]}, id: main,")
	unchanged := func(*etree.Element) {}
	_, resp := s.answered(t, unchanged)
	assert.Equal(t, refusedWith("not_provisioned"), resp.Header.Get("Location"))
	_ = resp.Body.Close()

	send := func(method, path, body string) *httptest.ResponseRecorder {
		return do(s.g, method, "/scim/v2/main"+path, bearer(signintest.SCIMToken("main")), body)
	}
	id := idIn(t, send(http.MethodPost, "/Users", userBody("alice-persistent-id")))
	client, resp := s.answered(t, unchanged)
	samlSignedIn(t, resp)
	role, _ := s.callerOf2(t, client)
	assert.Equal(t, "none", role, "groups in the answer don't count")
	idIn(t, send(http.MethodPost, "/Groups", groupBody("Admins", signintest.AdminGroup, id)))
	role, _ = s.callerOf2(t, client)
	assert.Equal(t, "admin", role)

	require.Equal(t, http.StatusNoContent, send(http.MethodDelete, "/Users/"+id, "").Code)
	role, _ = s.callerOf2(t, client)
	assert.Empty(t, role)
	_, resp = s.answered(t, unchanged)
	assert.Equal(t, refusedWith("not_provisioned"), resp.Header.Get("Location"))
	_ = resp.Body.Close()
}

// TestAttack_SAML_DatabaseRefuses can't save that an answer was used, or the session. Then nobody is signed in.
func TestAttack_SAML_DatabaseRefuses(t *testing.T) {
	s := newSAMLServer(t)
	for table, code := range map[string]int{"saml_replay": http.StatusFound, "sessions": http.StatusServiceUnavailable} {
		client := samlClient(t)
		form, acs := s.begin(t, client, "main", s.f)
		_, err := s.g.db.Exec(t.Context(), "ALTER TABLE "+table+" RENAME TO away")
		require.NoError(t, err)
		resp := s.post(t, client, acs, form)
		_ = resp.Body.Close()
		assert.Equal(t, code, resp.StatusCode, table)
		assert.NotEqual(t, signintest.PublicURL+"/workloads", resp.Header.Get("Location"), table)
		for _, c := range resp.Cookies() {
			assert.NotEqual(t, sessionCookie, c.Name, table)
		}
		_, err = s.g.db.Exec(t.Context(), "ALTER TABLE away RENAME TO "+table)
		require.NoError(t, err)
	}
	assert.Zero(t, s.usersWith(t, "alice-persistent-id"))
}

// TestAttack_SAML_Requests sends what isn't an answer to a sign-in that this browser has begun.
func TestAttack_SAML_Requests(t *testing.T) {
	s := newSAMLServer(t)
	client := samlClient(t)
	form, acs := s.begin(t, client, "main", s.f)
	for name, state := range map[string]string{"no RelayState": "", "long RelayState": strings.Repeat("a", 81)} {
		samlRefused(t, s.post(t, client, acs, url.Values{"SAMLResponse": form["SAMLResponse"], "RelayState": {state}}))
		role, _ := s.callerOf2(t, client)
		assert.Empty(t, role, name)
	}
	resp := s.post(t, client, strings.Replace(acs, "/main/", "/nobody/", 1), form)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	samlSignedIn(t, s.post(t, client, acs, form))
}
