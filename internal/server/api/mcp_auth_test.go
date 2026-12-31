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
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

func TestMCP_WriteToolNeedsTheRole(t *testing.T) {
	keys := apikey.NewStore(databasetest.New(t))
	mux := http.NewServeMux()
	mux.Handle("/mcp", NewHandler(newFakeClient()).MCPHandler("test", &service.ApplyOptions{}))
	server := httptest.NewServer(auth.Middleware(auth.Keys{Database: keys}, mux))
	defer server.Close()
	canWrite := func(headers ...string) bool {
		t.Helper()
		client := &http.Client{Transport: headerTransport(headers)}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(t.Context(),
			&mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: client}, nil)
		require.NoError(t, err)
		defer func() { _ = cs.Close() }()
		tools, err := cs.ListTools(t.Context(), nil)
		require.NoError(t, err)
		listed := false
		for _, tool := range tools.Tools {
			listed = listed || tool.Name == "apply_recommendations"
		}
		_, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "apply_recommendations", Arguments: map[string]any{}})
		assert.Equal(t, listed, err == nil || !strings.Contains(err.Error(), "unknown tool"), "it can be called when it is listed")
		return listed
	}
	assert.False(t, canWrite(), "nobody needs a key yet")
	newKey := func(role access.Role) string {
		token, _, err := keys.Create(t.Context(), apikey.Key{Name: "test", Role: role, CreatedBy: actor.Actor{Kind: actor.System}}, time.Hour)
		require.NoError(t, err)
		return token
	}
	viewer, operator := newKey(access.Viewer), newKey(access.Operator)
	assert.False(t, canWrite("X-API-Key", viewer))
	assert.True(t, canWrite("X-API-Key", operator))
	assert.False(t, canWrite("X-API-Key", operator, "X-Sartor-Max-Role", "viewer"))
}

type headerTransport []string

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for i := 0; i < len(h); i += 2 {
		r.Header.Set(h[i], h[i+1])
	}
	return http.DefaultTransport.RoundTrip(r)
}
