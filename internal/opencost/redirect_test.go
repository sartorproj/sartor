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

package opencost

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/httptransport/redirecttest"
)

func TestRedirects(t *testing.T) {
	call := func(query string) redirecttest.Call {
		return func(t *testing.T, _ *httptest.Server, address string) error {
			t.Helper()
			address = strings.Replace(address, "://", "://user:example-password@", 1) + query
			err := newClient(t, Config{URL: address, InsecureSkipVerify: true}).HealthCheck(t.Context())
			if err != nil {
				assert.NotContains(t, err.Error(), "example-password")
				assert.NotContains(t, err.Error(), "example-token")
			}
			return err
		}
	}
	redirecttest.Refused(t, call(""))
	redirecttest.Refused(t, call("?token=example-token"))
	redirecttest.Followed(t, call(""))
}

// TestRedirects_WithoutCredentials: these are followed anywhere.
func TestRedirects_WithoutCredentials(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer other.Close()
	server := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	defer server.Close()
	require.NoError(t, newClient(t, Config{URL: server.URL}).HealthCheck(t.Context()))
	require.ErrorContains(t, newClient(t, Config{URL: server.URL + "?token=example-token"}).HealthCheck(t.Context()), "which is not followed")
}
