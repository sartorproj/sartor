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

package pki

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAuthority(t *testing.T) (*Authority, string) {
	t.Helper()
	dir := t.TempDir()
	a, err := CreateAuthority(dir)
	require.NoError(t, err)
	return a, dir
}

func newAgent(t *testing.T, a *Authority) tls.Certificate {
	t.Helper()
	key, err := NewKey()
	require.NoError(t, err)
	request, err := NewRequest(key)
	require.NoError(t, err)
	c, err := a.SignAgent(request, "shop")
	require.NoError(t, err)
	assert.Equal(t, "shop", c.Subject.CommonName)
	return tls.Certificate{Certificate: [][]byte{c.Raw}, PrivateKey: key, Leaf: c}
}

// handshake returns the errors of both sides.
func handshake(t *testing.T, server, client *tls.Config) (serverErr, clientErr error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	done := make(chan error, 1)
	go func() {
		conn, err := l.Accept()
		if err == nil {
			err = tls.Server(conn, server).Handshake()
			_ = conn.Close()
		}
		done <- err
	}()
	conn, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	clientErr = tls.Client(conn, client).Handshake()
	if clientErr != nil {
		_ = conn.Close()
	}
	return <-done, clientErr
}

func trusted(t *testing.T, a *Authority) []*x509.Certificate {
	t.Helper()
	list, err := ParseCertificates(a.Trusted())
	require.NoError(t, err)
	return list
}

func TestAuthority_CreateNeverReplaces(t *testing.T) {
	a, dir := newAuthority(t)
	_, err := CreateAuthority(dir)
	require.ErrorIs(t, err, os.ErrExist)
	loaded, err := LoadAuthority(dir)
	require.NoError(t, err)
	assert.Equal(t, a.Pin(), loaded.Pin())
	info, err := os.Stat(filepath.Join(dir, KeyFile))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	pin, err := ParsePin(" " + a.Pin() + "\n")
	require.NoError(t, err)
	assert.Equal(t, a.Pin(), pin)
	for _, bad := range []string{"", "sha256:", "sha256:00", a.Pin()[7:], a.Pin() + "00"} {
		_, err := ParsePin(bad)
		assert.Error(t, err, bad)
	}
}

func TestAuthority_LoadRefuses(t *testing.T) {
	_, good := newAuthority(t)
	read := func(dir, name string) []byte {
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		return data
	}
	_, other := newAuthority(t)

	leafDir := t.TempDir()
	a, err := LoadAuthority(good)
	require.NoError(t, err)
	leaf := newAgent(t, a)
	leafKey, err := EncodeKey(leaf.PrivateKey.(*ecdsa.PrivateKey))
	require.NoError(t, err)

	expiredKey, err := NewKey()
	require.NoError(t, err)
	template := &x509.Certificate{NotAfter: time.Now().Add(-time.Hour), IsCA: true, BasicConstraintsValid: true, Subject: pkix.Name{CommonName: "old"}}
	expired, err := x509.CreateCertificate(rand.Reader, template, template, expiredKey.Public(), expiredKey)
	require.NoError(t, err)
	expiredPEM, err := EncodeKey(expiredKey)
	require.NoError(t, err)

	for name, c := range map[string]struct {
		cert, key, trusted []byte
		want               string
	}{
		"no certificate":           {key: read(good, KeyFile), want: "no such file"},
		"no key":                   {cert: read(good, CertificateFile), want: "no such file"},
		"key of another authority": {cert: read(good, CertificateFile), key: read(other, KeyFile), want: "private key does not match"},
		"not an authority":         {cert: EncodeCertificates(leaf.Certificate[0]), key: leafKey, want: "not one of a certificate authority"},
		"expired":                  {cert: EncodeCertificates(expired), key: expiredPEM, want: "expired on"},
		"empty list of others":     {cert: read(good, CertificateFile), key: read(good, KeyFile), trusted: []byte("nothing"), want: "ca.crt: there is no certificate"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(leafDir, name)
			require.NoError(t, os.Mkdir(dir, 0o700))
			for file, data := range map[string][]byte{CertificateFile: c.cert, KeyFile: c.key, TrustedFile: c.trusted} {
				if data != nil {
					require.NoError(t, os.WriteFile(filepath.Join(dir, file), data, 0o600))
				}
			}
			_, err := LoadAuthority(dir)
			require.ErrorContains(t, err, c.want)
			assert.NotContains(t, err.Error(), "PRIVATE")
		})
	}
}

func TestTLS_BothSidesCheckEachOther(t *testing.T) {
	a, _ := newAuthority(t)
	other, _ := newAuthority(t)
	agent := newAgent(t, a)

	for name, c := range map[string]struct {
		client              *tls.Config
		serverErr, agentErr string
	}{
		"registered":                        {client: AgentConfig(agent, trusted(t, a))},
		"first contact with the hash":       {client: PinnedConfig(a.Pin())},
		"hash of another authority":         {client: PinnedConfig(other.Pin()), serverErr: "bad certificate", agentErr: "not the one with the expected hash"},
		"server of another authority":       {client: AgentConfig(agent, trusted(t, other)), serverErr: "bad certificate", agentErr: "unknown authority"},
		"certificate of another authority":  {client: AgentConfig(newAgent(t, other), trusted(t, a)), serverErr: "unknown authority"},
		"certificate of a server, reversed": {client: AgentConfig(*mustServer(t, a), trusted(t, a)), serverErr: "incompatible key usage"},
	} {
		t.Run(name, func(t *testing.T) {
			serverErr, agentErr := handshake(t, a.ServerConfig(), c.client)
			check := func(err error, want string) {
				if want == "" {
					assert.NoError(t, err)
				} else {
					assert.ErrorContains(t, err, want)
				}
			}
			check(serverErr, c.serverErr)
			if c.agentErr != "" || c.serverErr == "" {
				check(agentErr, c.agentErr)
			}
		})
	}
}

func mustServer(t *testing.T, a *Authority) *tls.Certificate {
	t.Helper()
	c, err := a.serverCertificate()
	require.NoError(t, err)
	return c
}

// An agent that was given the certificate of the authority's server could
// otherwise be fooled by the certificate of another agent.
func TestTLS_AnAgentIsNoServer(t *testing.T) {
	a, _ := newAuthority(t)
	agent := newAgent(t, a)
	agent.Certificate = append(agent.Certificate, a.certificate.Raw)
	server := &tls.Config{Certificates: []tls.Certificate{agent}, MinVersion: tls.VersionTLS13}
	_, err := handshake(t, server, PinnedConfig(a.Pin()))
	require.Error(t, err)
	_, err = handshake(t, server, AgentConfig(agent, trusted(t, a)))
	require.Error(t, err)
}

func TestTLS_ExpiredCertificate(t *testing.T) {
	a, _ := newAuthority(t)
	config := a.ServerConfig()
	config.Time = func() time.Time { return time.Now().Add(AgentLifetime + time.Hour) }
	serverErr, _ := handshake(t, config, AgentConfig(newAgent(t, a), trusted(t, a)))
	require.ErrorContains(t, serverErr, "expired")
}

// A new authority is trusted first, and signs later.
func TestAuthority_Rotation(t *testing.T) {
	oldOne, oldDir := newAuthority(t)
	_, newDir := newAuthority(t)
	newCert, err := os.ReadFile(filepath.Join(newDir, CertificateFile))
	require.NoError(t, err)
	oldCert, err := os.ReadFile(filepath.Join(oldDir, CertificateFile))
	require.NoError(t, err)
	agent := newAgent(t, oldOne)

	require.NoError(t, os.WriteFile(filepath.Join(oldDir, TrustedFile), append(oldCert, newCert...), 0o600))
	before, err := LoadAuthority(oldDir)
	require.NoError(t, err)
	assert.Len(t, before.Trusted(), 2, "its own is there only once")
	require.NoError(t, os.WriteFile(filepath.Join(newDir, TrustedFile), oldCert, 0o600))
	after, err := LoadAuthority(newDir)
	require.NoError(t, err)

	serverErr, agentErr := handshake(t, after.ServerConfig(), AgentConfig(agent, trusted(t, before)))
	assert.NoError(t, serverErr)
	assert.NoError(t, agentErr)
	serverErr, agentErr = handshake(t, before.ServerConfig(), AgentConfig(newAgent(t, after), trusted(t, after)))
	assert.NoError(t, serverErr)
	assert.NoError(t, agentErr)
}

func TestAuthority_ServerCertificateIsRenewed(t *testing.T) {
	a, _ := newAuthority(t)
	first := mustServer(t, a)
	assert.Same(t, first, mustServer(t, a))
	first.Leaf.NotAfter = first.Leaf.NotAfter.Add(-2 * serverRenewal)
	assert.NotSame(t, first, mustServer(t, a))
}

func TestSignAgent(t *testing.T) {
	a, _ := newAuthority(t)
	request := func(key any) []byte {
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
			Subject: pkix.Name{CommonName: "somebody else"}, DNSNames: []string{ServerName},
		}, key)
		require.NoError(t, err)
		return der
	}
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	c, err := a.SignAgent(request(ed), "shop")
	require.NoError(t, err)
	assert.Equal(t, "shop", c.Subject.CommonName, "only the key of the request counts")
	assert.Empty(t, c.DNSNames)
	assert.WithinDuration(t, time.Now().Add(AgentLifetime), c.NotAfter, time.Minute)
	assert.False(t, c.IsCA)

	a.certificate.NotAfter = time.Now().Add(time.Hour)
	c, err = a.SignAgent(request(ed), "shop")
	require.NoError(t, err)
	assert.WithinDuration(t, a.NotAfter(), c.NotAfter, time.Second, "not longer than the authority")

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	small, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	require.NoError(t, err)
	broken := request(ed)
	broken[len(broken)-1] ^= 1
	for name, der := range map[string][]byte{"rsa": request(rsaKey), "short": request(small), "signature": broken, "empty": nil} {
		_, err := a.SignAgent(der, "shop")
		assert.Error(t, err, name)
	}
}

func TestKey_RoundTrip(t *testing.T) {
	key, err := NewKey()
	require.NoError(t, err)
	data, err := EncodeKey(key)
	require.NoError(t, err)
	got, err := DecodeKey(data)
	require.NoError(t, err)
	assert.True(t, key.Equal(got))
	for _, bad := range []string{"", "x", "-----BEGIN PRIVATE KEY-----\nc2VjcmV0\n-----END PRIVATE KEY-----\n"} {
		_, err := DecodeKey([]byte(bad))
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
	}
}

// None of these can come from this package, but somebody can put them there.
func TestDecode_Refuses(t *testing.T) {
	_, dir := newAuthority(t)
	certificate, err := os.ReadFile(filepath.Join(dir, CertificateFile))
	require.NoError(t, err)
	broken := EncodeCertificates([]byte("x"))
	exchange, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(exchange)
	require.NoError(t, err)
	_, err = DecodeKey(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	require.EqualError(t, err, "the key can't sign")

	_, err = DecodeCertificates(append(certificate, broken...))
	require.ErrorContains(t, err, "malformed")
	list, err := DecodeCertificates(append([]byte("-----BEGIN OTHER-----\n-----END OTHER-----\n"), certificate...))
	require.NoError(t, err)
	assert.Len(t, list, 1)
	_, err = ParseCertificates(nil)
	require.EqualError(t, err, "there is no certificate")
	_, err = ParseCertificates([][]byte{list[0].Raw, []byte("x")})
	require.Error(t, err)

	other := t.TempDir()
	_, err = LoadPin(other)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(filepath.Join(other, CertificateFile), broken, 0o600))
	_, err = LoadPin(other)
	require.ErrorContains(t, err, filepath.Join(other, CertificateFile))
	require.NoError(t, os.Mkdir(filepath.Join(dir, TrustedFile), 0o700))
	_, err = LoadAuthority(dir)
	require.ErrorContains(t, err, TrustedFile)
}

func TestAuthority_MustSignCertificates(t *testing.T) {
	key, err := NewKey()
	require.NoError(t, err)
	template := &x509.Certificate{
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	require.NoError(t, err)
	data, err := EncodeKey(key)
	require.NoError(t, err)
	_, err = ParseAuthority(EncodeCertificates(der), data, nil)
	require.ErrorContains(t, err, "must not sign others")
}
