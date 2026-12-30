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

// Package httptransport has the HTTP transports of clients that are created
// often.
package httptransport

import (
	"crypto/tls"
	"net/http"
	"net/url"
	"time"
)

// Shared are the transports of all clients of one backend. Every request to the
// API server and every reconciliation creates a client, and each transport keeps
// its own connections. They hold no credentials: a client adds its own to every
// request.
type Shared struct{ verifying, insecure *http.Transport }

// New creates the transports. proxy selects the proxy of a request, nil uses none.
func New(proxy func(*http.Request) (*url.URL, error)) *Shared {
	return &Shared{verifying: newTransport(proxy, false), insecure: newTransport(proxy, true)}
}

// Get returns the transport that verifies certificates, or the one that doesn't.
// They never share a connection.
func (s *Shared) Get(insecureSkipVerify bool) *http.Transport {
	if insecureSkipVerify {
		return s.insecure
	}
	return s.verifying
}

func newTransport(proxy func(*http.Request) (*url.URL, error), insecureSkipVerify bool) *http.Transport {
	return &http.Transport{
		Proxy: proxy,
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: insecureSkipVerify,
		},
		// The default of 2 would close most connections after parallel requests.
		MaxIdleConnsPerHost: 10,
		// Shorter than the idle timeouts of usual servers and proxies, so that
		// they don't close a connection that is about to be used.
		IdleConnTimeout: 30 * time.Second,
	}
}
