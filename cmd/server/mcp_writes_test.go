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

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/sartorproj/sartor/internal/controller"
)

func TestMCPWriteBack_Gating(t *testing.T) {
	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	tests := []struct {
		name      string
		opts      mcpWriteOptions
		want      bool
		wantError string
		wantInfo  string
	}{
		{name: "off by default", opts: mcpWriteOptions{enableMCP: true, mcpAuth: true, apiKeys: 1}},
		{name: "MCP disabled", opts: mcpWriteOptions{allowWrites: true, mcpAuth: true, apiKeys: 1}, wantInfo: "no effect"},
		{name: "auth off", opts: mcpWriteOptions{allowWrites: true, enableMCP: true, apiKeys: 1},
			wantError: "--mcp-allow-writes requires --mcp-auth=true"},
		{name: "auth on without API keys", opts: mcpWriteOptions{allowWrites: true, enableMCP: true, mcpAuth: true},
			wantError: "no API keys are loaded"},
		{name: "enabled", opts: mcpWriteOptions{allowWrites: true, enableMCP: true, mcpAuth: true, apiKeys: 1},
			want: true, wantInfo: "MCP writes enabled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs []string
			log := funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{})

			wb := mcpWriteBack(log, tt.opts, reader, "sartor-system")

			assert.Equal(t, tt.want, wb != nil)
			all := strings.Join(logs, "\n")
			if tt.wantError != "" {
				require.Len(t, logs, 1)
				assert.Contains(t, all, `"error"="`+errMCPWritesUnauthenticated.Error()+`"`, "logged as an error")
				assert.Contains(t, all, "not registering apply_recommendations")
				assert.Contains(t, all, tt.wantError)
			} else {
				assert.NotContains(t, all, `"error"=`)
			}
			if tt.wantInfo != "" {
				assert.Contains(t, all, tt.wantInfo)
			}
			if wb != nil {
				assert.Equal(t, "sartor-system", wb.ControllerNamespace)
				assert.False(t, wb.LiveFromPods)
			}
		})
	}
}

func writeOptions() handlerOptions {
	return handlerOptions{apiKeys: testKeys, enableMCP: true, mcpAuth: true, mcpWriteBack: &controller.GitWriteBack{}}
}

const applyCallBody = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"apply_recommendations",` +
	`"arguments":{"namespace":"*","dryRun":false,"confirm":true}}}`

func TestMCP_WriteToolRequiresAuth(t *testing.T) {
	h := testHandler(writeOptions())
	headers := func(h map[string]string) map[string]string {
		out := map[string]string{"Mcp-Protocol-Version": "2025-06-18"}
		for k, v := range h {
			out[k] = v
		}
		return out
	}
	for _, tt := range []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"no key", nil, http.StatusUnauthorized},
		{"wrong key", bearer("wrong"), http.StatusForbidden},
		{"empty bearer", bearer(""), http.StatusUnauthorized},
		{"basic auth", map[string]string{"Authorization": "Basic " + testAPIKey}, http.StatusUnauthorized},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(h, http.MethodPost, mcpPath, headers(tt.headers), applyCallBody)
			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), "workloads")
		})
	}

	rec := do(h, http.MethodPost, mcpPath, headers(bearer(testAPIKey)), applyCallBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "no Atelier found", "an authenticated call reaches the tool")

	srv := httptest.NewServer(testHandler(writeOptions()))
	defer srv.Close()
	_, err := connect(t, srv.URL+mcpPath, nil)
	require.Error(t, err)
	cs, err := connect(t, srv.URL+mcpPath, bearer(testAPIKey))
	require.NoError(t, err)
	assert.ElementsMatch(t, append(append([]string{}, toolNames...), toolApplyRecommendations), listToolNames(t, cs))
}

// The write tool is never served by an unauthenticated /mcp, even if a
// write-back is passed to newHandler.
func TestMCP_WriteToolNeverServedUnauthenticated(t *testing.T) {
	for name, opts := range map[string]handlerOptions{
		"auth off":                 {apiKeys: testKeys, enableMCP: true, mcpWriteBack: &controller.GitWriteBack{}},
		"auth on without API keys": {enableMCP: true, mcpAuth: true, mcpWriteBack: &controller.GitWriteBack{}},
		"writes not allowed":       {apiKeys: testKeys, enableMCP: true, mcpAuth: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(testHandler(opts))
			defer srv.Close()
			headers := map[string]string(nil)
			if opts.mcpAuth {
				headers = bearer(testAPIKey)
			}
			cs, err := connect(t, srv.URL+mcpPath, headers)
			require.NoError(t, err)
			requireReadOnlyTools(t, cs)
			_, err = cs.CallTool(context.Background(), &mcp.CallToolParams{
				Name: toolApplyRecommendations, Arguments: map[string]any{"namespace": "*", "dryRun": false, "confirm": true},
			})
			require.Error(t, err, "an unregistered tool cannot be called")
		})
	}
}
