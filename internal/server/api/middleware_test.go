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

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func TestRequestMiddleware(t *testing.T) {
	for name, test := range map[string]struct {
		proxies   int
		remote    string
		forwarded []string
		want      string
	}{
		"direct":                   {0, "192.0.2.1:1234", nil, "192.0.2.1"},
		"nobody is trusted":        {0, "192.0.2.1:1234", []string{"10.0.0.1"}, "192.0.2.1"},
		"one proxy":                {1, "192.0.2.1:1234", []string{"198.51.100.7"}, "198.51.100.7"},
		"forged before it":         {1, "192.0.2.1:1234", []string{"127.0.0.1, 10.0.0.1,198.51.100.7"}, "198.51.100.7"},
		"in several headers":       {1, "192.0.2.1:1234", []string{"127.0.0.1", "198.51.100.7"}, "198.51.100.7"},
		"two proxies":              {2, "192.0.2.1:1234", []string{"127.0.0.1, 198.51.100.7, 10.0.0.2"}, "198.51.100.7"},
		"around the proxies":       {2, "192.0.2.1:1234", []string{"127.0.0.1"}, "192.0.2.1"},
		"without the header":       {1, "192.0.2.1:1234", nil, "192.0.2.1"},
		"not an address":           {1, "192.0.2.1:1234", []string{"<script>"}, "192.0.2.1"},
		"with a port":              {1, "192.0.2.1:1234", []string{"198.51.100.7:4321"}, "198.51.100.7"},
		"IPv6":                     {0, "[2001:db8::1]:1234", nil, "2001:db8::1"},
		"IPv6 with a zone":         {0, "[fe80::1%eth0]:1234", nil, "fe80::1"},
		"IPv4 as IPv6":             {0, "[::ffff:192.0.2.1]:1234", nil, "192.0.2.1"},
		"IPv6 of a proxy and port": {1, "192.0.2.1:1234", []string{"[2001:db8::7]:99"}, "2001:db8::7"},
		"no address at all":        {0, "@", nil, ""},
	} {
		var got audit.Request
		h := RequestMiddleware(test.proxies, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = audit.RequestOf(r.Context()) }))
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = test.remote
		r.Header["X-Forwarded-For"] = test.forwarded
		r.Header.Set(RequestIDHeader, "forged")
		first, second := httptest.NewRecorder(), httptest.NewRecorder()
		h.ServeHTTP(first, r)
		assert.Equal(t, test.want, got.Address, name)
		assert.Equal(t, got.ID, first.Header().Get(RequestIDHeader), name)
		assert.Regexp(t, "^req_[a-z0-9]{26}$", got.ID, name)
		h.ServeHTTP(second, r)
		assert.NotEqual(t, first.Header().Get(RequestIDHeader), second.Header().Get(RequestIDHeader))
	}
}

func TestAuthMiddleware(t *testing.T) {
	tests := []struct {
		name           string
		apiKeys        map[string]bool
		headerKey      string
		queryKey       string
		expectedStatus int
	}{
		{
			name:           "valid header key",
			apiKeys:        map[string]bool{"valid-key": true},
			headerKey:      "valid-key",
			expectedStatus: http.StatusOK,
		},
		{
			name:           "valid query key",
			apiKeys:        map[string]bool{"valid-key": true},
			queryKey:       "valid-key",
			expectedStatus: http.StatusOK,
		},
		{
			name:           "invalid key",
			apiKeys:        map[string]bool{"valid-key": true},
			headerKey:      "invalid-key",
			expectedStatus: http.StatusForbidden,
		},
		{
			name:           "missing key",
			apiKeys:        map[string]bool{"valid-key": true},
			expectedStatus: http.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})

			middleware := auth.Middleware(auth.Keys{Secret: tt.apiKeys}, handler)

			path := "/mcp"
			if tt.queryKey != "" {
				path += "?api_key=" + tt.queryKey
			}

			req := httptest.NewRequest(http.MethodGet, path, nil)
			if tt.headerKey != "" {
				req.Header.Set("X-API-Key", tt.headerKey)
			}

			rec := httptest.NewRecorder()
			middleware.ServeHTTP(rec, req)

			assert.Equal(t, tt.expectedStatus, rec.Code)
		})
	}
}

func TestAuthMiddleware_SkipHealthEndpoints(t *testing.T) {
	healthPaths := []string{"/healthz", "/readyz"}

	for _, path := range healthPaths {
		t.Run(path, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})

			// Empty API keys - should still pass for health endpoints
			middleware := auth.Middleware(auth.Keys{}, handler)

			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			middleware.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
		})
	}
}

func TestAuthMiddleware_BearerToken(t *testing.T) {
	handler := auth.Middleware(auth.Keys{Secret: map[string]bool{"example-key": true}}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for header, want := range map[string]int{
		"Bearer example-key": http.StatusOK,
		"Bearer wrong":       http.StatusForbidden,
		"Basic example-key":  http.StatusUnauthorized,
	} {
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.Header.Set("Authorization", header)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.Equal(t, want, rec.Code, header)
	}
}

func TestCORSMiddleware(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	tests := []struct {
		name        string
		origins     []string
		method      string
		origin      string
		preflight   bool
		wantStatus  int
		wantAllowed string
	}{
		{"allowed origin GET", []string{"https://ui.example.com"}, http.MethodGet, "https://ui.example.com", false, http.StatusOK, "https://ui.example.com"},
		{"allowed origin with trailing slash in config", []string{"https://ui.example.com/"}, http.MethodGet, "https://ui.example.com", false, http.StatusOK, "https://ui.example.com"},
		{"disallowed origin GET gets no CORS headers", []string{"https://ui.example.com"}, http.MethodGet, "https://evil.example.com", false, http.StatusOK, ""},
		{"same-origin request without Origin", []string{"https://ui.example.com"}, http.MethodGet, "", false, http.StatusOK, ""},
		{"allowed preflight", []string{"https://ui.example.com"}, http.MethodOptions, "https://ui.example.com", true, http.StatusNoContent, "https://ui.example.com"},
		{"disallowed preflight", []string{"https://ui.example.com"}, http.MethodOptions, "https://evil.example.com", true, http.StatusNoContent, ""},
		{"explicit wildcard", []string{"*"}, http.MethodGet, "https://any.example.com", false, http.StatusOK, "*"},
		{"no origins configured", nil, http.MethodGet, "https://ui.example.com", false, http.StatusOK, ""},
		{"non-preflight OPTIONS passes through", []string{"https://ui.example.com"}, http.MethodOptions, "https://ui.example.com", false, http.StatusOK, "https://ui.example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/mcp", nil)
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			if tt.preflight {
				req.Header.Set("Access-Control-Request-Method", "GET")
				req.Header.Set("Access-Control-Request-Headers", "x-api-key")
			}
			rec := httptest.NewRecorder()
			CORSMiddleware(tt.origins, ok).ServeHTTP(rec, req)

			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantAllowed, rec.Header().Get("Access-Control-Allow-Origin"))
			if tt.wantAllowed != "" {
				assert.Contains(t, rec.Header().Get("Access-Control-Allow-Headers"), "X-API-Key")
				assert.Contains(t, rec.Header().Get("Access-Control-Allow-Methods"), "GET")
			}
		})
	}
}

func TestWrapHandler_CORSOutsideAuth(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	keys := map[string]bool{"k1": true}
	origins := []string{"https://ui.example.com"}

	tests := []struct {
		name        string
		keys        map[string]bool
		method      string
		preflight   bool
		apiKey      string
		wantStatus  int
		wantAllowed string
	}{
		{"preflight without key is not rejected by auth", keys, http.MethodOptions, true, "", http.StatusNoContent, "https://ui.example.com"},
		{"GET without key is rejected but readable cross-origin", keys, http.MethodGet, false, "", http.StatusUnauthorized, "https://ui.example.com"},
		{"GET with wrong key", keys, http.MethodGet, false, "nope", http.StatusForbidden, "https://ui.example.com"},
		{"GET with key", keys, http.MethodGet, false, "k1", http.StatusOK, "https://ui.example.com"},
		{"non-preflight OPTIONS still needs a key", keys, http.MethodOptions, false, "", http.StatusUnauthorized, "https://ui.example.com"},
		{"no keys configured", nil, http.MethodGet, false, "", http.StatusOK, "https://ui.example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/mcp", nil)
			req.Header.Set("Origin", "https://ui.example.com")
			if tt.preflight {
				req.Header.Set("Access-Control-Request-Method", "GET")
			}
			if tt.apiKey != "" {
				req.Header.Set("X-API-Key", tt.apiKey)
			}
			rec := httptest.NewRecorder()
			WrapHandler(ok, auth.Keys{Secret: tt.keys}, origins).ServeHTTP(rec, req)
			assert.Equal(t, tt.wantStatus, rec.Code)
			assert.Equal(t, tt.wantAllowed, rec.Header().Get("Access-Control-Allow-Origin"))
		})
	}

	t.Run("no CORS by default", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.Header.Set("Origin", "https://evil.example.com")
		req.Header.Set("X-API-Key", "k1")
		rec := httptest.NewRecorder()
		WrapHandler(ok, auth.Keys{Secret: keys}, ParseOrigins("")).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
	})
}

func TestParseOrigins(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{" , ", nil},
		{"https://a.example.com", []string{"https://a.example.com"}},
		{"https://a.example.com, https://b.example.com,", []string{"https://a.example.com", "https://b.example.com"}},
		{"*", []string{"*"}},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseOrigins(tt.in))
		})
	}
}
