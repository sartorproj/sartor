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
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/signin/signintest"
)

// TestSignIn_Check also looks for secrets in what the command prints.
func TestSignIn_Check(t *testing.T) {
	const secret = "hunter2-that-nobody-may-see-anywhere"
	p := signintest.NewProvider(t, "main")
	valid := signintest.Config(p)
	replace := func(old, with string) func(signintest.Settings) {
		return func(s signintest.Settings) { s.WriteFile(t, strings.Replace(valid, old, with, 1)) }
	}
	for name, tt := range map[string]struct {
		change func(signintest.Settings)
		code   int
		says   string
	}{
		"valid": {func(signintest.Settings) {}, 0, "The server can start with these settings"},
		"provider is away": {func(signintest.Settings) { p.Set(func(p *signintest.Provider) { p.Down = true }) }, 0,
			`Warning: the identity provider "main" can't be used at the moment`},
		"provider has moved": {replace(p.URL, "http://localhost:1"), 0, `Warning: the identity provider "main"`},
		"another issuer":     {replace(p.URL, p.URL+"/"), 1, "but the provider calls itself"},
		"no HTTPS": {replace(signintest.PublicURL, "http://sartor.example.com"), 1,
			"publicURL: it must begin with https://"},
		"unknown field":    {replace("clientID:", "clientSecret: "+secret+", clientID:"), 1, `unknown field`},
		"secret as a time": {replace("adminGroup:", "session: {maxAge: "+secret+"}\nadminGroup:"), 1, ""},
		"secret as a list": {replace("adminGroup:", "session: "+secret+"\nadminGroup:"), 1, "session"},
		"not YAML":         {replace("adminGroup:", secret+"\nadminGroup:"), 1, ""},
		"no admin group":   {replace(signintest.AdminGroup, "''"), 1, "adminGroup.id is empty"},
		"no file":          {func(s signintest.Settings) { _ = os.Remove(s.File) }, 1, "no such file"},
		"no client secret": {func(s signintest.Settings) { s.Remove(t, "main-client-secret") }, 1, "main-client-secret"},
		"no cookie key":    {func(s signintest.Settings) { s.Remove(t, "cookie-key") }, 1, "cookie-key"},
		"short cookie key": {func(s signintest.Settings) { s.Write(t, "cookie-key", secret[:20]) }, 1,
			"fewer than 32 characters"},
		"short recovery key": {func(s signintest.Settings) { s.Write(t, "recovery-key", secret[:20]) }, 1,
			"fewer than 32 characters"},
		"SCIM": {func(s signintest.Settings) { s.UseSCIM(t, p) }, 0,
			`Warning: the identity provider "main" has scim`},
		"SCIM is off":          {replace("{id: main,", "{scim: {enabled: false}, id: main,"), 0, "The server can start"},
		"SCIM without a token": {replace("{id: main,", "{scim: {enabled: true}, id: main,"), 1, "tokenFiles is empty"},
		"SCIM with three tokens": {replace("{id: main,", "{scim: {enabled: true, tokenFiles: [a, b, c]}, id: main,"), 1,
			"tokenFiles has more than two"},
		"SCIM token from elsewhere": {replace("{id: main,", "{scim: {enabled: true, tokenFiles: [../a]}, id: main,"), 1,
			"must have names of files"},
		"no SCIM token": {func(s signintest.Settings) { s.UseSCIM(t, p); s.Remove(t, "main-scim-token") }, 1,
			"main-scim-token"},
		"short SCIM token": {func(s signintest.Settings) { s.UseSCIM(t, p); s.Write(t, "main-scim-token", secret[:20]) }, 1,
			"fewer than 32 characters"},
		"SCIM token is the cookie key": {func(s signintest.Settings) {
			s.UseSCIM(t, p)
			s.Write(t, "main-scim-token", signintest.CookieKey)
		}, 1, "has the same content as cookie-key"},
		"MCP":                 {replace("providers:", signintest.MCPConfig(p)+"providers:"), 0, "The server can start"},
		"MCP without a scope": {replace("providers:", "mcp: {provider: main}\nproviders:"), 1, "mcp.scope must be one scope"},
		"MCP with openid":     {replace("providers:", "mcp: {provider: main, scope: openid}\nproviders:"), 1, "mcp.scope"},
		"MCP of nobody": {replace("providers:", "mcp: {provider: other, scope: sartor}\nproviders:"), 1,
			`mcp.provider: there is no provider "other"`},
		"MCP without HTTPS": {replace("providers:",
			"mcp: {provider: main, scope: sartor, resource: 'http://sartor.example.com/mcp'}\nproviders:"), 1, "mcp.resource"},
		"empty client secret": {func(s signintest.Settings) { s.Write(t, "main-client-secret", "\n") }, 1, "is empty"},
		"SAML":                {samlChange(t, ""), 0, "The server can start"},
		"SAML with SCIM": {func(s signintest.Settings) {
			samlChange(t, ", scim: {enabled: true, tokenFiles: [main-scim-token]}")(s)
			s.Write(t, "main-scim-token", signintest.SCIMToken("main"))
		}, 0, `Warning: the identity provider "main" has scim`},
		"SAML with metadata that has expired": {func(s signintest.Settings) {
			samlChange(t, "")(s)
			s.Write(t, "main-saml-metadata.xml", strings.Replace(samlMetadataExample(t, "https://idp.example.com/metadata"),
				" entityID=", ` validUntil="2020-01-02T03:04:05Z" entityID=`, 1))
		}, 0, `Warning: the metadata of the identity provider "main" in main-saml-metadata.xml expired at 2020-01-02T03:04:05Z`},
		"SAML with expired metadata from another issuer": {func(s signintest.Settings) {
			samlChange(t, "")(s)
			s.Write(t, "main-saml-metadata.xml", strings.Replace(samlMetadataExample(t, "https://other.example.com/metadata"),
				" entityID=", ` validUntil="2020-01-02T03:04:05Z" entityID=`, 1))
		}, 1, "invalid identity provider metadata"},
		"SAML from another issuer": {func(s signintest.Settings) {
			s.Write(t, "main-saml-metadata.xml", samlMetadataExample(t, "https://other.example.com/metadata"))
			s.WriteFile(t, "publicURL: "+signintest.PublicURL+"\n"+
				"adminGroup: {provider: main, id: platform-admins}\nproviders:\n"+
				"  - {id: main, name: \"Login with main\", type: saml, issuer: \"https://idp.example.com/metadata\", saml: {metadataFile: main-saml-metadata.xml}}\n")
		}, 1, "invalid identity provider metadata"},
		"SAML without the metadata file": {func(s signintest.Settings) {
			samlChange(t, "")(s)
			s.Remove(t, "main-saml-metadata.xml")
		}, 1, "main-saml-metadata.xml"},
		"SAML with a client ID": {samlChange(t, ", clientID: sartor"), 1,
			"clientID is only for oidc"},
		"SAML without metadataFile": {samlChange(t, "", "{}"), 1,
			"metadataFile must be"},
		"SAML with a client secret": {samlChange(t, ", clientSecretFile: x"), 1, "clientSecretFile is only for oidc"},
		"SAML with scopes":          {samlChange(t, ", scopes: [openid]"), 1, "scopes is only for oidc"},
		"SAML with the cookie key": {samlChange(t, "", "{metadataFile: cookie-key}"), 1,
			"metadataFile can't be cookie-key"},
		"SAML with a wrong attribute": {samlChange(t, "", `{metadataFile: main-saml-metadata.xml, subjectAttribute: "a b"}`), 1,
			"subjectAttribute has characters"},
		"MCP with SAML": {func(s signintest.Settings) {
			samlChange(t, "")(s)
			text, err := os.ReadFile(s.File)
			require.NoError(t, err)
			s.WriteFile(t, string(text)+signintest.MCPConfig(p))
		}, 1, "mcp.provider must speak oidc"},
		"saml of an OIDC provider": {replace("{id: main,", "{saml: {metadataFile: a.xml}, id: main,"), 1,
			"saml is only for a provider with type saml"},
	} {
		t.Run(name, func(t *testing.T) {
			p.Set(func(p *signintest.Provider) { p.Down = false })
			s := signintest.NewSettings(t, p)
			tt.change(s)
			var said bytes.Buffer
			code := runSignIn(t.Context(), []string{"check", "--sign-in-config", s.File, "--sign-in-secrets", s.Dir}, &said)
			assert.Equal(t, tt.code, code, said.String())
			assert.Contains(t, said.String(), tt.says)
			if code != 0 {
				assert.NotContains(t, said.String(), "can start")
			}
			for _, hidden := range []string{secret[:20], signintest.CookieKey, "client-secret-for-tests",
				signintest.SCIMToken("main")} {
				assert.NotContains(t, said.String(), hidden)
			}
		})
	}
	var said bytes.Buffer
	file := filepath.Join(t.TempDir(), "sign-in.yaml")
	assert.Equal(t, 1, runSignIn(t.Context(), []string{"check", "--sign-in-config", file}, &said))
	assert.Contains(t, said.String(), "are needed")
	assert.Equal(t, 2, runSignIn(t.Context(), nil, &said))
	assert.Equal(t, 2, runSignIn(t.Context(), []string{"check", "--other"}, &said))
	assert.Equal(t, 0, runSignIn(t.Context(), []string{"help"}, &said))
}

// samlMetadataExample is metadata of a fake identity provider with this entity ID.
func samlMetadataExample(t *testing.T, entityID string) string {
	t.Helper()
	key := signintest.NewKey(t)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake idp"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	sso := `<md:SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-%s" Location="https://idp.example.com/sso"/>`
	return `<md:EntityDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata" xmlns:ds="http://www.w3.org/2000/09/xmldsig#" entityID="` +
		entityID + `"><md:IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">` +
		`<md:KeyDescriptor use="signing"><ds:KeyInfo><ds:X509Data><ds:X509Certificate>` +
		base64.StdEncoding.EncodeToString(der) + `</ds:X509Certificate></ds:X509Data></ds:KeyInfo></md:KeyDescriptor>` +
		fmt.Sprintf(sso, "Redirect") + fmt.Sprintf(sso, "POST") +
		`</md:IDPSSODescriptor></md:EntityDescriptor>`
}

// samlChange writes settings with one SAML provider, with extra added to its line,
// or a whole other saml setting in place of the usual one.
func samlChange(t *testing.T, extra string, saml ...string) func(signintest.Settings) {
	t.Helper()
	setting := "{metadataFile: main-saml-metadata.xml}"
	if len(saml) > 0 {
		setting = saml[0]
	}
	return func(s signintest.Settings) {
		s.Write(t, "main-saml-metadata.xml", samlMetadataExample(t, "https://idp.example.com/metadata"))
		s.WriteFile(t, "publicURL: "+signintest.PublicURL+"\n"+
			"adminGroup: {provider: main, id: platform-admins}\nproviders:\n"+
			"  - {id: main, name: \"Login with main\", type: saml, issuer: \"https://idp.example.com/metadata\", saml: "+setting+extra+"}\n")
	}
}

func TestSignInFlags_Start(t *testing.T) {
	// Neither flag leaves sign-in off.
	var empty signInFlags
	svc, err := empty.start(nil, nil, logr.Discard())
	require.NoError(t, err)
	assert.Nil(t, svc)

	// One flag without the other stops start with a clear message.
	for name, flags := range map[string]signInFlags{
		"only config":  {config: "/tmp/c.yaml"},
		"only secrets": {secrets: "/tmp/s"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := flags.start(nil, nil, logr.Discard())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "need each other")
		})
	}

	// Both flags without a database stops start.
	both := signInFlags{config: "/tmp/c.yaml", secrets: "/tmp/s"}
	_, err = both.start(nil, nil, logr.Discard())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "needs a database")

	// watchSignIn returns immediately when sign-in is nil.
	watchSignIn(t.Context(), nil, nil, func() map[string]any { return nil })
}

func TestSessions_Command(t *testing.T) {
	var said bytes.Buffer
	assert.Equal(t, 2, runSessions(t.Context(), nil, "", &said))
	assert.Equal(t, 2, runSessions(t.Context(), []string{"end-all", "--unknown"}, "", &said))
	assert.Equal(t, 0, runSessions(t.Context(), []string{"help"}, "", &said))

	said.Reset()
	assert.Equal(t, 1, runSessions(t.Context(), []string{"end-all", "--force"}, "", &said))
	assert.Contains(t, said.String(), "--force needs --restored")

	said.Reset()
	assert.Equal(t, 1, runSessions(t.Context(), []string{"end-all"}, "", &said))
	assert.Contains(t, said.String(), "SARTOR_DATABASE_URL")
}
