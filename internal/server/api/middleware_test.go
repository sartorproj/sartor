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
