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

// Package pki has the certificates that the server and its agents show each
// other. A certificate authority signs them, which is used for nothing else.
package pki

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// ServerName is the name in the certificate of every server. Agents check it
	// whatever address they use, because only the authority says who a server is.
	ServerName = "server.sartor.internal"

	// AgentLifetime is how long the certificate of an agent is valid.
	AgentLifetime = 90 * 24 * time.Hour

	authorityLifetime = 10 * 365 * 24 * time.Hour
	serverLifetime    = 7 * 24 * time.Hour
	serverRenewal     = 24 * time.Hour
	// clockSkew is how much earlier certificates are valid, for clocks that are
	// behind.
	clockSkew = time.Hour

	pinPrefix = "sha256:"
)

// The files of an authority, as in a Secret of the type kubernetes.io/tls.
const (
	CertificateFile = "tls.crt"
	KeyFile         = "tls.key"
	// TrustedFile has further authorities, if there is one.
	TrustedFile = "ca.crt"
)

// Authority signs the certificates of the server and of the agents.
type Authority struct {
	certificate *x509.Certificate
	key         crypto.Signer
	// trusted are the authorities whose certificates are accepted. The first is
	// this one.
	trusted []*x509.Certificate

	mu     sync.Mutex
	server *tls.Certificate
}

// NewAuthority returns the certificate and the key of a new authority, as they
// are in the files.
func NewAuthority() (certificate, key []byte, err error) {
	signer, err := NewKey()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		Subject:   pkix.Name{CommonName: "Sartor agents"},
		NotBefore: now.Add(-clockSkew), NotAfter: now.Add(authorityLifetime),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, signer.Public(), signer)
	if err != nil {
		return nil, nil, err
	}
	key, err = EncodeKey(signer)
	return EncodeCertificates(der), key, err
}

// CreateAuthority writes a new authority to an existing directory. It never
// replaces one.
func CreateAuthority(dir string) (*Authority, error) {
	certificate, key, err := NewAuthority()
	if err != nil {
		return nil, err
	}
	// The key first: without it, a certificate would look like a broken authority.
	for _, f := range []struct {
		name string
		data []byte
		mode fs.FileMode
	}{{KeyFile, key, 0o600}, {CertificateFile, certificate, 0o644}} {
		if err := createFile(filepath.Join(dir, f.name), f.data, f.mode); err != nil {
			return nil, err
		}
	}
	return LoadAuthority(dir)
}

func createFile(path string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// LoadAuthority reads the authority in dir. The first certificate in
// CertificateFile belongs to the key and signs. The others there and in
// TrustedFile are accepted too, so that one authority can replace another.
func LoadAuthority(dir string) (*Authority, error) {
	a, err := loadAuthority(dir)
	if err != nil {
		return nil, fmt.Errorf("certificate authority in %s: %w", dir, err)
	}
	return a, nil
}

func loadAuthority(dir string) (*Authority, error) {
	certPEM, err := os.ReadFile(filepath.Join(dir, CertificateFile))
	if err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, KeyFile))
	if err != nil {
		return nil, err
	}
	morePEM, err := os.ReadFile(filepath.Join(dir, TrustedFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return ParseAuthority(certPEM, keyPEM, morePEM)
}

// LoadPin reads the hash of the authority in dir. It doesn't need the key.
func LoadPin(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, CertificateFile))
	if err != nil {
		return "", err
	}
	list, err := DecodeCertificates(data)
	if err != nil {
		return "", fmt.Errorf("%s: %w", filepath.Join(dir, CertificateFile), err)
	}
	return PinOf(list[0]), nil
}

// ParseAuthority reads an authority from the content of the files. morePEM can be
// empty.
func ParseAuthority(certPEM, keyPEM, morePEM []byte) (*Authority, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	key, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, errors.New("its key can't sign")
	}
	trusted, err := DecodeCertificates(certPEM)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", CertificateFile, err)
	}
	if len(morePEM) > 0 {
		more, err := DecodeCertificates(morePEM)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", TrustedFile, err)
		}
		trusted = append(trusted, more...)
	}
	a := &Authority{certificate: trusted[0], key: key}
	for _, c := range trusted {
		switch {
		case !c.IsCA || !c.BasicConstraintsValid:
			return nil, fmt.Errorf("the certificate %q is not one of a certificate authority", c.Subject)
		case c.KeyUsage != 0 && c.KeyUsage&x509.KeyUsageCertSign == 0:
			return nil, fmt.Errorf("the certificate %q must not sign others", c.Subject)
		}
		if !slices.ContainsFunc(a.trusted, c.Equal) {
			a.trusted = append(a.trusted, c)
		}
	}
	if time.Now().After(a.certificate.NotAfter) {
		return nil, fmt.Errorf("the certificate %q expired on %s", a.certificate.Subject, a.certificate.NotAfter.UTC().Format(time.DateOnly))
	}
	return a, nil
}

// NotAfter is when the authority expires.
func (a *Authority) NotAfter() time.Time { return a.certificate.NotAfter }

// Pin identifies the authority. An agent that has no certificate yet uses it to
// tell the server from others.
func (a *Authority) Pin() string { return PinOf(a.certificate) }

// PinOf returns the hash of an authority.
func PinOf(c *x509.Certificate) string {
	sum := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return pinPrefix + hex.EncodeToString(sum[:])
}

// ParsePin checks how a pin is written.
func ParsePin(pin string) (string, error) {
	digits, ok := strings.CutPrefix(strings.TrimSpace(pin), pinPrefix)
	if raw, err := hex.DecodeString(digits); !ok || err != nil || len(raw) != sha256.Size {
		return "", fmt.Errorf("%q is not a hash of a certificate authority: it must be %s and 64 hexadecimal digits", pin, pinPrefix)
	}
	return pinPrefix + strings.ToLower(digits), nil
}

// Trusted returns the authorities that agents have to trust, in DER.
func (a *Authority) Trusted() [][]byte {
	out := make([][]byte, 0, len(a.trusted))
	for _, c := range a.trusted {
		out = append(out, c.Raw)
	}
	return out
}

// SignAgent returns a certificate for the key of a request. Nothing else in the
// request counts.
func (a *Authority) SignAgent(request []byte, cluster string) (*x509.Certificate, error) {
	csr, err := ParseRequest(request)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	notAfter := now.Add(AgentLifetime)
	if notAfter.After(a.certificate.NotAfter) {
		notAfter = a.certificate.NotAfter
	}
	der, err := a.sign(&x509.Certificate{
		Subject:   pkix.Name{CommonName: cluster, Organization: []string{"Sartor agent"}},
		NotBefore: now.Add(-clockSkew), NotAfter: notAfter,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, csr.PublicKey)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

func (a *Authority) sign(template *x509.Certificate, key any) ([]byte, error) {
	template.KeyUsage = x509.KeyUsageDigitalSignature
	template.BasicConstraintsValid = true
	return x509.CreateCertificate(rand.Reader, template, a.certificate, key, a.key)
}

// ParseRequest reads a certificate request in DER and checks that who sent it
// has the key.
func ParseRequest(der []byte) (*x509.CertificateRequest, error) {
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, err
	}
	switch key := csr.PublicKey.(type) {
	case *ecdsa.PublicKey:
		if key.Curve == elliptic.P224() {
			return nil, errors.New("the key is too short")
		}
	case ed25519.PublicKey:
	default:
		return nil, errors.New("the key must be ECDSA or Ed25519")
	}
	return csr, csr.CheckSignature()
}

// ServerConfig is the TLS configuration of the server. It accepts clients without
// a certificate: whether one is needed depends on what they call.
func (a *Authority) ServerConfig() *tls.Config {
	pool := x509.NewCertPool()
	for _, c := range a.trusted {
		pool.AddCert(c)
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: pool,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return a.serverCertificate() },
		// A resumed session would skip the check of the certificate's expiry.
		SessionTicketsDisabled: true,
	}
}

// serverCertificate returns the certificate of this server. It exists only in
// memory.
func (a *Authority) serverCertificate() (*tls.Certificate, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if a.server != nil && now.Before(a.server.Leaf.NotAfter.Add(-serverLifetime+serverRenewal)) {
		return a.server, nil
	}
	key, err := NewKey()
	if err != nil {
		return nil, err
	}
	der, err := a.sign(&x509.Certificate{
		Subject: pkix.Name{CommonName: ServerName}, DNSNames: []string{ServerName},
		NotBefore: now.Add(-clockSkew), NotAfter: now.Add(serverLifetime),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, key.Public())
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	// The authority is sent too, for agents that only know its hash.
	a.server = &tls.Certificate{Certificate: [][]byte{der, a.certificate.Raw}, PrivateKey: key, Leaf: leaf}
	return a.server, nil
}

// PinnedConfig is the TLS configuration of an agent that only knows the hash of
// the authority.
func PinnedConfig(pin string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13, ServerName: ServerName,
		// VerifyConnection does it instead.
		InsecureSkipVerify: true,
		VerifyConnection: func(s tls.ConnectionState) error {
			i := slices.IndexFunc(s.PeerCertificates, func(c *x509.Certificate) bool { return PinOf(c) == pin })
			if i < 0 {
				return errors.New("the server's certificate authority is not the one with the expected hash: " +
					"the address leads to another server, or its authority was replaced")
			}
			return verifyServer(s.PeerCertificates[0], s.PeerCertificates[i])
		},
	}
}

func verifyServer(leaf *x509.Certificate, authorities ...*x509.Certificate) error {
	pool := x509.NewCertPool()
	for _, c := range authorities {
		pool.AddCert(c)
	}
	_, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: ServerName, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err
}

// AgentConfig is the TLS configuration of an agent with a certificate.
func AgentConfig(own tls.Certificate, trusted []*x509.Certificate) *tls.Config {
	pool := x509.NewCertPool()
	for _, c := range trusted {
		pool.AddCert(c)
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, ServerName: ServerName, RootCAs: pool,
		// The field Certificates would leave it out if the server didn't list the
		// authority that signed it, and the server would only see that there is none.
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &own, nil },
	}
}

// NewKey returns a new private key.
func NewKey() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

// NewRequest returns a certificate request for a key, in DER.
func NewRequest(key crypto.Signer) ([]byte, error) {
	return x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "Sartor agent"}}, key)
}

// EncodeKey returns a private key in PEM.
func EncodeKey(key crypto.Signer) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// DecodeKey reads what EncodeKey wrote.
func DecodeKey(data []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("there is no key in PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("the key can't be read") // without what is in it
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, errors.New("the key can't sign")
	}
	return signer, nil
}

// EncodeCertificates returns certificates in PEM.
func EncodeCertificates(ders ...[]byte) []byte {
	var out bytes.Buffer
	for _, der := range ders {
		_ = pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	return out.Bytes()
}

// DecodeCertificates reads the certificates in PEM. There must be at least one.
func DecodeCertificates(data []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for {
		var block *pem.Block
		if block, data = pem.Decode(data); block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("there is no certificate in PEM")
	}
	return out, nil
}

// ParseCertificates reads certificates in DER.
func ParseCertificates(ders [][]byte) ([]*x509.Certificate, error) {
	out := make([]*x509.Certificate, 0, len(ders))
	for _, der := range ders {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("there is no certificate")
	}
	return out, nil
}

// Fingerprint identifies a certificate.
func Fingerprint(c *x509.Certificate) []byte {
	sum := sha256.Sum256(c.Raw)
	return sum[:]
}
