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
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/beevik/etree"
	"github.com/crewjam/saml"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

// samlCheck runs server sign-in check on s and returns what it said.
func samlCheck(t *testing.T, s *samlServer) (int, string) {
	t.Helper()
	var said bytes.Buffer
	code := runSignIn(t.Context(), []string{"check", "--sign-in-config", s.settings.File,
		"--sign-in-secrets", s.settings.Dir}, &said)
	return code, said.String()
}

// certWith builds a certificate for key that is valid until until.
func certWith(t *testing.T, s *samlServer, until time.Time) *x509.Certificate {
	t.Helper()
	template := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "old"},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: until,
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &s.f.key.PublicKey, s.f.key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

// TestSAML_AddressNotCompared has answers whose address is another one than the connection, as
// behind a proxy: they still sign in.
func TestSAML_AddressNotCompared(t *testing.T) {
	s := newSAMLServer(t)
	for name, change := range map[string]func(a *etree.Element){
		"another address": func(a *etree.Element) {
			d := findTag(a, "SubjectConfirmationData")
			d.RemoveAttr("Address")
			d.CreateAttr("Address", "203.0.113.7")
		},
		"no address": func(a *etree.Element) { findTag(a, "SubjectConfirmationData").RemoveAttr("Address") },
	} {
		client, resp := s.answered(t, change)
		samlSignedIn(t, resp)
		role, _ := s.callerOf2(t, client)
		assert.Equal(t, "admin", role, name)
	}
	// Behind a proxy: the browser is at one address, the connection comes from the proxy.
	f := s.sender(t)
	text := resign(t, f.xml, s.f.key, s.f.cert, func(a *etree.Element) {
		d := findTag(a, "SubjectConfirmationData")
		d.RemoveAttr("Address")
		d.CreateAttr("Address", "203.0.113.7")
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v2/saml/main/acs", strings.NewReader(f.body(text)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", f.cookie)
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	req.RemoteAddr = "10.0.0.5:1234"
	rec := httptest.NewRecorder()
	s.g.ServeHTTP(rec, req)
	assert.Equal(t, signintest.PublicURL+"/workloads", rec.Header().Get("Location"))
}

// TestSAML_OurMetadata has the metadata that an admin registers at the provider. It doesn't expire.
func TestSAML_OurMetadata(t *testing.T) {
	s := newSAMLServer(t)
	rec := do(s.g, http.MethodGet, "/api/v2/saml/main/metadata", nil, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "validUntil")
	assert.Contains(t, rec.Body.String(), `cacheDuration="PT24H"`)
}

// TestSAML_CertificateDates has a certificate that has expired, expires soon, or lasts a while: sign-in
// works with all of them, and the first two are warned about.
func TestSAML_CertificateDates(t *testing.T) {
	for name, tt := range map[string]struct {
		until   time.Time
		problem string
		says    string
	}{
		"expired":       {time.Now().Add(-time.Hour), "certificate_expired", "the certificate of the identity provider \"main\" in main-saml-metadata.xml expired at"},
		"expires soon":  {time.Now().Add(10 * 24 * time.Hour), "certificate_expiring", "the certificate of the identity provider \"main\" in main-saml-metadata.xml expires at"},
		"lasts a while": {time.Now().Add(90 * 24 * time.Hour), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSAMLServer(t)
			s.f.cert = certWith(t, s, tt.until)
			s.f.idp.Certificate = s.f.cert
			s.settings.Write(t, "main-saml-metadata.xml", s.f.metadataXML(t))
			code, said := samlCheck(t, s)
			assert.Equal(t, 0, code, said)
			if tt.says == "" {
				assert.NotContains(t, said, "certificate of the identity provider")
			} else {
				assert.Contains(t, said, "Warning: "+tt.says)
			}
			next := s.restarted(t)
			s.f.spBase = next.srv.URL
			assert.Equal(t, tt.problem, next.problem(t, "main"))
			_, resp := next.answered(t, func(*etree.Element) {})
			samlSignedIn(t, resp)
		})
	}
	// The log of a running server says it too.
	s := newSAMLServer(t)
	s.f.cert = certWith(t, s, time.Now().Add(-time.Hour))
	s.f.idp.Certificate = s.f.cert
	s.settings.Write(t, "main-saml-metadata.xml", s.f.metadataXML(t))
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
		return strings.Contains(said.String(), "the certificate of an identity provider has expired")
	}, 10*time.Second, 20*time.Millisecond)
}

// alsoBroken adds a certificate for signing with this content beside the one that works.
func alsoBroken(content string) func(md *saml.EntityDescriptor) {
	return func(md *saml.EntityDescriptor) {
		role := &md.IDPSSODescriptors[0]
		broken := saml.KeyDescriptor{Use: "signing"}
		broken.KeyInfo.X509Data.X509Certificates = []saml.X509Certificate{{Data: content}}
		role.KeyDescriptors = append(role.KeyDescriptors, broken)
	}
}

// TestAttack_SAML_UnusableMetadata has metadata that nobody can sign in with. The check refuses it.
func TestAttack_SAML_UnusableMetadata(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(md *saml.EntityDescriptor)
		says   string
	}{
		"no signing certificate": {func(md *saml.EntityDescriptor) { md.IDPSSODescriptors[0].KeyDescriptors = nil },
			"no certificate for signing"},
		"certificate is garbage": {func(md *saml.EntityDescriptor) {
			for i := range md.IDPSSODescriptors[0].KeyDescriptors {
				md.IDPSSODescriptors[0].KeyDescriptors[i].KeyInfo.X509Data.X509Certificates[0].Data = "QUJD"
			}
		}, "a certificate for signing that Sartor can't read"},
		"one good and one broken certificate":     {alsoBroken("QUJD"), "a certificate for signing that Sartor can't read"},
		"one good and one that isn't even base64": {alsoBroken("?"), "a certificate for signing that Sartor can't read"},
		"no redirect sign-in": {func(md *saml.EntityDescriptor) {
			for i := range md.IDPSSODescriptors[0].SingleSignOnServices {
				md.IDPSSODescriptors[0].SingleSignOnServices[i].Binding = saml.HTTPPostBinding
			}
		}, "no sign-in address with the HTTP-Redirect binding"},
		"no sign-in at all": {func(md *saml.EntityDescriptor) { md.IDPSSODescriptors[0].SingleSignOnServices = nil },
			"no sign-in address with the HTTP-Redirect binding"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSAMLServer(t)
			md := s.f.idp.Metadata()
			tt.change(md)
			writeMetadata(t, s, md)
			code, said := samlCheck(t, s)
			assert.Equal(t, 1, code, said)
			assert.Contains(t, said, tt.says, said)
			assert.NotContains(t, said, "can start")
		})
	}
}

// watched runs the server for two minutes after change, so that it reads its settings again.
func (s *samlServer) watched(t *testing.T, change func()) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		go watchSignIn(ctx, s.g.signIn, s.g.db, func() map[string]any { return withSignIn(map[string]any{}, s.g.signIn) })
		time.Sleep(time.Minute)
		change()
		time.Sleep(time.Minute)
		stop()
	})
}

// TestAttack_SAML_BadMetadataStays changes the metadata of a server that runs to one without a
// certificate, to one with a broken certificate beside the good one, and then to one with another certificate. The server keeps the last one that works, and
// the audit log has the change of the certificate.
func TestAttack_SAML_BadMetadataStays(t *testing.T) {
	s := newSAMLServer(t)
	fingerprint := func() string {
		sum := sha256.Sum256(s.f.cert.Raw)
		return hex.EncodeToString(sum[:])
	}
	changes := func() []audit.Event {
		return s.g.events(audit.Query{Action: string(audit.SettingsUpdate)})
	}
	first := fingerprint()
	require.NoError(t, recordSettings(t.Context(), s.g.db, withSignIn(map[string]any{}, s.g.signIn)))
	known := len(changes())

	for says, change := range map[string]func(md *saml.EntityDescriptor){
		"no certificate for signing":                       func(md *saml.EntityDescriptor) { md.IDPSSODescriptors[0].KeyDescriptors = nil },
		"a certificate for signing that Sartor can't read": alsoBroken("QUJD"),
	} {
		md := s.f.idp.Metadata()
		change(md)
		s.watched(t, func() { writeMetadata(t, s, md) })
		assert.Contains(t, s.g.logs.String(), "can't be used, so the last ones stay")
		assert.Contains(t, s.g.logs.String(), says)
		assert.Len(t, changes(), known)
		assert.Empty(t, s.problem(t, "main"))
		_, resp := s.answered(t, func(*etree.Element) {})
		samlSignedIn(t, resp)
	}

	s.f.cert = certWith(t, s, time.Now().Add(365*24*time.Hour))
	s.f.idp.Certificate = s.f.cert
	next := s.f.metadataXML(t) // Not in watched, which has another time, because it says until when it is valid.
	s.watched(t, func() { s.settings.Write(t, "main-saml-metadata.xml", next) })
	require.NotEqual(t, first, fingerprint())
	events := changes()
	require.Len(t, events, known+1)
	text, err := json.Marshal(events[0])
	require.NoError(t, err)
	assert.Contains(t, string(text), first)
	assert.Contains(t, string(text), fingerprint())
	assert.NotContains(t, string(text), "CERTIFICATE")
	_, resp := s.answered(t, func(*etree.Element) {})
	samlSignedIn(t, resp)
}

// TestSAML_CertificateRenewed has a provider that renews its certificate and keeps the key. Answers that
// include the new one are refused until it is in the metadata, and those without any still count.
func TestSAML_CertificateRenewed(t *testing.T) {
	s := newSAMLServer(t)
	s.f.cert = certWith(t, s, time.Now().Add(365*24*time.Hour))
	s.f.idp.Certificate = s.f.cert
	_, resp := s.answered(t, func(*etree.Element) {})
	assert.Equal(t, refusedWith("failed"), resp.Header.Get("Location"))

	client := samlClient(t)
	form, acs := s.begin(t, client, "main", s.f)
	raw, err := base64.StdEncoding.DecodeString(form.Get("SAMLResponse"))
	require.NoError(t, err)
	// KeyInfo isn't part of what is signed, except for the one of the assertion inside the response.
	doc := etree.NewDocument()
	require.NoError(t, doc.ReadFromBytes(raw))
	doc.Root().RemoveChild(doc.Root().SelectElement("Signature"))
	signature := doc.Root().FindElement("./Assertion/Signature")
	require.NotNil(t, signature)
	signature.RemoveChild(signature.SelectElement("KeyInfo"))
	text, err := doc.WriteToString()
	require.NoError(t, err)
	form.Set("SAMLResponse", base64.StdEncoding.EncodeToString([]byte(text)))
	samlSignedIn(t, s.post(t, client, acs, form))

	s.settings.Write(t, "main-saml-metadata.xml", s.f.metadataXML(t))
	next := s.restarted(t)
	s.f.spBase = next.srv.URL
	_, resp = next.answered(t, func(*etree.Element) {})
	samlSignedIn(t, resp)
}

// TestSAML_OldSessionEnds has somebody who signs in again with SAML while they have a session: it ends,
// also when the browser leaves the session cookie out of the answer.
func TestSAML_OldSessionEnds(t *testing.T) {
	s := newSAMLServer(t)
	client := samlClient(t)
	form, acs := s.begin(t, client, "main", s.f)
	samlSignedIn(t, s.post(t, client, acs, form))
	count := func() (n int) {
		require.NoError(t, s.g.db.Query(t.Context(), scanInto(&n), "SELECT count(*) FROM sessions"))
		return
	}
	require.Equal(t, 1, count())
	here, err := client.Get(s.srv.URL + "/api/v2/auth/session")
	_ = here.Body.Close()
	require.NoError(t, err)

	form, _ = s.begin(t, client, "main", s.f)
	target := s.srv.URL + strings.TrimPrefix(acs, signintest.PublicURL)
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// A browser leaves SameSite=Lax cookies out of a POST from another site: only the sign-in cookie goes.
	for _, c := range client.Jar.Cookies(mustURL(t, s.srv.URL)) {
		if strings.Contains(c.Name, "login") {
			req.AddCookie(c)
		}
	}
	resp, err := (&http.Client{Transport: client.Transport, CheckRedirect: client.CheckRedirect}).Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, signintest.PublicURL+"/workloads", resp.Header.Get("Location"))
	assert.Equal(t, 1, count(), "the old session ended")
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	out, err := url.Parse(raw)
	require.NoError(t, err)
	return out
}

// TestAttack_SAML_FriendlyName has attributes whose friendly name is what Sartor needs for rights and
// for who somebody is. Only their name counts for those.
func TestAttack_SAML_FriendlyName(t *testing.T) {
	s := newSAMLServer(t)
	client, resp := s.answered(t, func(a *etree.Element) {
		samlAttribute(a, "groups", "users")
		samlAttribute(a, "urn:example:self-service:nickname", signintest.AdminGroup)
		for _, at := range findTag(a, "AttributeStatement").ChildElements() {
			if strings.HasPrefix(at.SelectAttrValue("Name", ""), "urn:example:self") {
				at.CreateAttr("FriendlyName", "groups")
			}
		}
	})
	samlSignedIn(t, resp)
	role, _ := s.callerOf2(t, client)
	assert.Equal(t, "none", role, "a friendly name gives no rights")

	s = s.changed(t, "metadataFile: main-saml-metadata.xml", "metadataFile: main-saml-metadata.xml, subjectAttribute: employee")
	s.f.spBase = s.srv.URL
	_, resp = s.answered(t, func(a *etree.Element) {
		samlAttribute(a, "urn:example:employee-number", "e-1")
		for _, at := range findTag(a, "AttributeStatement").ChildElements() {
			if strings.HasPrefix(at.SelectAttrValue("Name", ""), "urn:example:employee") {
				at.CreateAttr("FriendlyName", "employee")
			}
		}
	})
	assert.Equal(t, refusedWith("failed"), resp.Header.Get("Location"))
	_ = resp.Body.Close()
	assert.Zero(t, s.usersWith(t, "e-1"), "a friendly name identifies nobody")
}

// TestSAML_SessionNotOnOrAfter has a provider that allows the session for five minutes only.
func TestSAML_SessionNotOnOrAfter(t *testing.T) {
	s := newSAMLServer(t)
	_, resp := s.answered(t, func(a *etree.Element) {
		st := findTag(a, "AuthnStatement")
		st.RemoveAttr("SessionNotOnOrAfter")
		st.CreateAttr("SessionNotOnOrAfter", time.Now().Add(5*time.Minute).UTC().Format(time.RFC3339))
	})
	samlSignedIn(t, resp)
	var within bool
	require.NoError(t, s.g.db.Query(t.Context(), scanInto(&within),
		"SELECT expires_at > now() + interval '1 minute' AND expires_at < now() + interval '10 minutes' FROM sessions"))
	assert.True(t, within, "the session ends when the provider says")

	// Just over, but within what clocks can differ. The page for signing in says that it failed.
	_, resp = s.answered(t, func(a *etree.Element) {
		st := findTag(a, "AuthnStatement")
		st.RemoveAttr("SessionNotOnOrAfter")
		st.CreateAttr("SessionNotOnOrAfter", time.Now().Add(-30*time.Second).UTC().Format(time.RFC3339))
	})
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, refusedWith("failed"), resp.Header.Get("Location"))
	assert.Contains(t, s.g.logs.String(), "allows for the session is over")
	var sessions int
	require.NoError(t, s.g.db.Query(t.Context(), scanInto(&sessions), "SELECT count(*) FROM sessions"))
	assert.Equal(t, 1, sessions)
}

// TestSAML_MetadataParsedOnce has metadata of a federation, about 1 MiB. It is parsed once, not for
// every sign-in or metadata request.
func TestSAML_MetadataParsedOnce(t *testing.T) {
	s := newSAMLServer(t)
	one, err := xml.Marshal(s.f.idp.Metadata())
	require.NoError(t, err)
	var b strings.Builder
	b.WriteString(`<md:EntitiesDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata">`)
	b.Write(one)
	for i := 0; b.Len() < 1<<20; i++ {
		b.WriteString(strings.Replace(string(one), `entityID="`, fmt.Sprintf(`entityID="x%d`, i), 1))
	}
	b.WriteString(`</md:EntitiesDescriptor>`)
	s.settings.Write(t, "main-saml-metadata.xml", b.String())
	next := s.restarted(t)
	// The first sign-in builds the configuration from the metadata.
	_, resp := next.answered(t, func(*etree.Element) {})
	samlSignedIn(t, resp)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 10 {
		rec := do(next.g, http.MethodGet, "/api/v2/auth/login/main?return=/workloads", nil, "")
		require.NotContains(t, rec.Header().Get("Location"), "error=")
		rec = do(next.g, http.MethodGet, "/api/v2/saml/main/metadata", nil, "")
		require.Equal(t, http.StatusOK, rec.Code)
	}
	runtime.ReadMemStats(&after)
	assert.Less(t, (after.TotalAlloc-before.TotalAlloc)>>20, uint64(30), "MiB for 20 requests")
}

// TestSAML_SettingsShowCertificates has what the audit log compares when the settings change. It has
// the fingerprints of the certificates and nothing from them.
func TestSAML_SettingsShowCertificates(t *testing.T) {
	s := newSAMLServer(t)
	fingerprint := func(server *samlServer) string {
		value, ok := server.g.signIn.Settings()["signIn.providers.main.samlCertificates"].(string)
		require.True(t, ok, "%v", server.g.signIn.Settings())
		return value
	}
	first := fingerprint(s)
	sum := sha256.Sum256(s.f.cert.Raw)
	assert.Equal(t, hex.EncodeToString(sum[:]), first)
	assert.NotContains(t, first, "PRIVATE")

	s.f.cert = certWith(t, s, time.Now().Add(365*24*time.Hour))
	s.f.idp.Certificate = s.f.cert
	s.settings.Write(t, "main-saml-metadata.xml", s.f.metadataXML(t))
	next := s.restarted(t)
	assert.NotEqual(t, first, fingerprint(next), "a changed certificate changes the settings")
	sum = sha256.Sum256(s.f.cert.Raw)
	assert.Equal(t, hex.EncodeToString(sum[:]), fingerprint(next))
}
