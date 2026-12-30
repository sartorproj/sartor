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

package gitlab

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// Keys read from the credentials Secret.
const (
	secretKeyToken = "token"
	secretKeyCA    = "ca.crt"
)

const (
	publicURL = "https://gitlab.com"
	apiPath   = "/api/v4"
)

// Config holds the configuration for the GitLab provider.
type Config struct {
	// Token is a personal, project, group or service account access token.
	Token string
	// BaseURL is the URL of a self-hosted GitLab, which can have a path;
	// empty means gitlab.com.
	BaseURL string
	// CA holds PEM certificates to trust besides those of the system.
	CA []byte
}

// NewFromConfig creates a GitLab provider from a credentials Secret holding
// token and, for a private certificate authority, ca.crt.
func NewFromConfig(cfg provider.Config) (provider.Provider, error) {
	p, err := New(Config{
		Token:   strings.TrimSpace(string(cfg.Secret[secretKeyToken])),
		BaseURL: cfg.BaseURL,
		CA:      cfg.Secret[secretKeyCA],
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// New creates a new GitLab provider.
func New(cfg Config) (*Provider, error) {
	if cfg.Token == "" {
		return nil, &provider.SecretError{Err: errors.New("GitLab authentication requires a token")}
	}
	if strings.ContainsAny(cfg.Token, " \t\r\n") {
		return nil, &provider.SecretError{Err: errors.New("the token must be a single word")}
	}
	base, err := parseBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	transport, err := newTransport(cfg.CA)
	if err != nil {
		return nil, &provider.SecretError{Err: err}
	}
	return newProvider(base, cfg.Token, transport), nil
}

// parseBaseURL returns the URL of the GitLab web interface, without the API
// path and a slash at the end.
func parseBaseURL(s string) (*url.URL, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		s = publicURL
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, errors.New("invalid gitProvider.baseURL: expected a URL such as https://gitlab.example.com")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !isLoopback(u.Hostname())) {
		return nil, fmt.Errorf("invalid gitProvider.baseURL: it starts with %s://, but the token is only sent over https", u.Scheme)
	}
	path := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), apiPath)
	return &url.URL{Scheme: u.Scheme, Host: u.Host, Path: strings.TrimRight(path, "/")}, nil
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// newTransport returns a transport that also trusts the certificates in ca.
func newTransport(ca []byte) (http.RoundTripper, error) {
	if len(strings.TrimSpace(string(ca))) == 0 {
		return http.DefaultTransport, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("%s holds no PEM certificate", secretKeyCA)
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	// A provider lives for one operation, so its connections must not stay.
	t.IdleConnTimeout = 5 * time.Second
	return t, nil
}
