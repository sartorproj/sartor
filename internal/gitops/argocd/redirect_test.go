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

package argocd

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/httptransport/redirecttest"
)

func TestRedirects(t *testing.T) {
	call := func(t *testing.T, _ *httptest.Server, address string) error {
		t.Helper()
		_, err := NewClient(Config{ServerURL: address, Token: "example-token", InsecureSkipVerify: true}, nil).ListApplications(t.Context())
		return err
	}
	redirecttest.Refused(t, call)
	redirecttest.Followed(t, call)
}

func TestLoginPageOnTheSameServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/login" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "<html>Sign in</html>")
	}))
	defer server.Close()
	_, err := NewClient(Config{ServerURL: server.URL, Token: "example-token"}, nil).ListApplications(t.Context())
	require.ErrorContains(t, err, "invalid character")
}
