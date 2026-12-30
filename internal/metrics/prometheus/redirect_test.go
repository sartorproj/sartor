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

package prometheus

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
	inURL := func(address string) string { return strings.Replace(address, "://", "://user:example-password@", 1) }
	for name, tt := range map[string]struct {
		config  Config
		address func(string) string
	}{
		"token":           {config: Config{Token: "example-token"}},
		"password":        {config: Config{Username: "user", Password: "example-password"}},
		"password in URL": {address: inURL},
		"GET only":        {config: Config{Token: "example-token", GETOnly: true}},
	} {
		t.Run(name, func(t *testing.T) {
			call := func(t *testing.T, _ *httptest.Server, address string) error {
				t.Helper()
				if tt.address != nil {
					address = tt.address(address)
				}
				tt.config.URL, tt.config.InsecureSkipVerify = address, true
				client, err := NewClient(tt.config)
				require.NoError(t, err)
				err = client.CheckConnection(t.Context())
				if err != nil {
					assert.NotContains(t, err.Error(), "example-")
				}
				return err
			}
			redirecttest.Refused(t, call)
			redirecttest.Followed(t, call)
		})
	}
	t.Run("secret parameter", func(t *testing.T) {
		redirecttest.Refused(t, func(t *testing.T, _ *httptest.Server, address string) error {
			t.Helper()
			client, err := NewClient(Config{URL: address + "?token=example-token", InsecureSkipVerify: true})
			require.NoError(t, err)
			return client.CheckConnection(t.Context())
		})
	})
}

// TestRedirects_WithoutCredentials: these are followed anywhere.
func TestRedirects_WithoutCredentials(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeVector(w, sample{value: "1"}) }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	for _, query := range []string{"", "?extra_label=cluster=example"} {
		client, err := NewClient(Config{URL: server.URL + query})
		require.NoError(t, err)
		require.NoError(t, client.CheckConnection(t.Context()))
	}
}
