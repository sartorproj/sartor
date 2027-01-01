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
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/service"
)

const testAPIKey = "example-api-key"

var toolNames = []string{
	"list_tailorings", "get_tailoring", "get_workload_metrics", "get_savings_summary", "list_recommendations",
	"get_gpu_report",
	"get_consolidation_blockers", "list_alerts", "get_alert", "list_cluster_changes",
}

const applyTool = "apply_recommendations"

var testKeys = map[string]bool{testAPIKey: true}

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
	`"capabilities":{},"clientInfo":{"name":"example-client","version":"v0"}}}`

func testHandler(opts handlerOptions, objs ...client.Object) http.Handler {
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return newHandler(api.NewHandler(c), opts)
}

// headerTransport adds headers to every request.
type headerTransport struct {
	headers map[string]string
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.headers {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// connect connects an MCP client over Streamable HTTP, sending headers with
// every request, as `claude mcp add --transport http --header` does.
func connect(t *testing.T, endpoint string, headers map[string]string) (*mcp.ClientSession, error) {
	t.Helper()
	transport := &mcp.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: &http.Client{Transport: headerTransport{headers: headers}},
		MaxRetries: -1,
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "example-client", Version: "v0"}, nil).
		Connect(context.Background(), transport, nil)
	if err == nil {
		t.Cleanup(func() { _ = cs.Close() })
	}
	return cs, err
}

func requireReadOnlyTools(t *testing.T, cs *mcp.ClientSession) {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	require.NoError(t, err)
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	assert.ElementsMatch(t, toolNames, names)
}

// do sends a request straight to the handler, so that paths are not cleaned
// by an HTTP client.
func do(h http.Handler, method, target string, headers map[string]string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func bearer(key string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + key}
}

func TestMCP_OpenWithoutAPIKeys(t *testing.T) {
	for name, keys := range map[string]map[string]bool{"no Secret": nil, "Secret without keys": {}} {
		t.Run(name, func(t *testing.T) {
			h := testHandler(handlerOptions{apiKeys: keys, enableMCP: true})
			srv := httptest.NewServer(h)
			defer srv.Close()

			// A client that sends no key works, and so does one that sends any.
			for _, headers := range []map[string]string{nil, bearer("any")} {
				cs, err := connect(t, srv.URL+mcpPath, headers)
				require.NoError(t, err)
				requireReadOnlyTools(t, cs)
				res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_tailorings"})
				require.NoError(t, err)
				assert.False(t, res.IsError)
			}
			assert.Equal(t, http.StatusOK, do(h, http.MethodGet, "/api/v2/strategies", nil, "").Code)
		})
	}
}

func TestMCP_RequiresAPIKey(t *testing.T) {
	opts := handlerOptions{apiKeys: testKeys, enableMCP: true}
	h := testHandler(opts)

	assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodPost, mcpPath, nil, initializeBody).Code)
	assert.Equal(t, http.StatusForbidden, do(h, http.MethodPost, mcpPath, bearer("wrong"), initializeBody).Code)
	basic := map[string]string{"Authorization": "Basic " + testAPIKey}
	assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodPost, mcpPath, basic, initializeBody).Code)

	srv := httptest.NewServer(testHandler(opts))
	defer srv.Close()

	_, err := connect(t, srv.URL+mcpPath, nil)
	require.Error(t, err, "an MCP client without a key must not connect")

	cs, err := connect(t, srv.URL+mcpPath, bearer(testAPIKey))
	require.NoError(t, err)
	requireReadOnlyTools(t, cs)

	cs, err = connect(t, srv.URL+mcpPath, map[string]string{"X-API-Key": testAPIKey})
	require.NoError(t, err)
	requireReadOnlyTools(t, cs)

	// For clients that can only be given a URL.
	cs, err = connect(t, srv.URL+mcpPath+"?api_key="+testAPIKey, nil)
	require.NoError(t, err)
	requireReadOnlyTools(t, cs)
}

// secretKeys returns the keys that a server loads when it starts with a Secret
// that has these entries.
func secretKeys(t *testing.T, data map[string]string) map[string]bool {
	t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "sartor-system", Name: "sartor-api-keys"}}
	secret.Data = map[string][]byte{}
	for name, value := range data {
		secret.Data[name] = []byte(value)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
	keys, err := apiKeySecret{reader: c, namespace: secret.Namespace, name: secret.Name}.load(context.Background())
	require.NoError(t, err)
	return keys
}

func TestMCP_SeveralAPIKeysAndRotation(t *testing.T) {
	// Each step is a restart of the server with the changed Secret.
	for _, step := range []struct {
		name          string
		secret        map[string]string
		valid, denied []string
	}{
		{"one key", map[string]string{"api-key": "old"}, []string{"old"}, []string{"new", "other"}},
		{"new key added", map[string]string{"api-key": "old", "key-2": "new", "key-3": "third", "note": "other"},
			[]string{"old", "new", "third"}, []string{"other", "old,new", "ol", "OLD"}},
		{"old key removed", map[string]string{"key-2": "new"}, []string{"new"}, []string{"old", "third"}},
	} {
		t.Run(step.name, func(t *testing.T) {
			h := testHandler(handlerOptions{apiKeys: secretKeys(t, step.secret), enableMCP: true})
			for _, key := range step.valid {
				assert.Equal(t, http.StatusOK, do(h, http.MethodPost, mcpPath, bearer(key), initializeBody).Code, key)
			}
			for _, key := range step.denied {
				assert.Equal(t, http.StatusForbidden, do(h, http.MethodPost, mcpPath, bearer(key), initializeBody).Code, key)
			}
			assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodPost, mcpPath, nil, initializeBody).Code)
		})
	}

	// An empty entry next to a key never lets a request without a key in.
	keys := secretKeys(t, map[string]string{"api-key": "", "key-2": "new"})
	h := testHandler(handlerOptions{apiKeys: keys, enableMCP: true})
	for _, headers := range []map[string]string{nil, bearer(""), {"X-API-Key": ""}} {
		assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodPost, mcpPath, headers, initializeBody).Code)
	}
}

func TestMCP_CannotBeBypassed(t *testing.T) {
	h := testHandler(handlerOptions{apiKeys: testKeys, enableMCP: true})
	targets := []string{
		"/mcp", "/mcp/", "/mcp/tools", "/mcp/../mcp", "//mcp", "/./mcp", "/MCP", "/%6dcp", "/mcp%2f", "/mcp;x",
		"/healthz/../mcp", "/readyz/../mcp", "/healthz/mcp", "/healthz%2f..%2fmcp", "//healthz", "/api/v2/../../mcp", "/api/v1/atelier/../../../mcp",
		"/mcp?api_key=", "/mcp?api_key=wrong", "/mcp?api_key=&api_key=" + testAPIKey, "/mcp?API_KEY=" + testAPIKey,
		"http://healthz/mcp",
	}
	methods := []string{
		http.MethodPost, http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPatch, http.MethodDelete,
		http.MethodOptions, http.MethodTrace, http.MethodConnect, "post", "FOO",
	}
	credentials := []map[string]string{
		nil,
		{"Authorization": testAPIKey},
		{"Authorization": "Bearer"},
		{"Authorization": "Basic " + testAPIKey},
		{"Proxy-Authorization": "Bearer " + testAPIKey},
		{"Cookie": "api_key=" + testAPIKey},
		{"X-API-Key": "wrong", "Authorization": "Bearer " + testAPIKey},
		{"Mcp-Session-Id": "any", "X-Forwarded-For": "127.0.0.1", "X-Original-URL": "/healthz"},
	}
	for _, target := range targets {
		for _, method := range methods {
			for _, headers := range credentials {
				rec := do(h, method, target, headers, initializeBody)
				assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, rec.Code,
					"%s %s %v: %s", method, target, headers, rec.Body.String())
				assert.NotContains(t, rec.Body.String(), "protocolVersion", "%s %s %v", method, target, headers)
			}
		}
	}
	// A preflight without CORS configured is not answered before authentication.
	preflight := map[string]string{"Origin": "https://ui.example.com", "Access-Control-Request-Method": "POST"}
	rec := do(h, http.MethodOptions, mcpPath, preflight, "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestMCP_InitializeOverHTTP(t *testing.T) {
	h := testHandler(handlerOptions{apiKeys: testKeys, enableMCP: true})
	rec := do(h, http.MethodPost, mcpPath, bearer(testAPIKey), initializeBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	assert.Contains(t, rec.Body.String(), `"name":"sartor"`)
	assert.Empty(t, rec.Header().Get("Mcp-Session-Id"), "the server is stateless")

	// Stateless: a later request needs no session from initialize.
	headers := bearer(testAPIKey)
	headers["Mcp-Protocol-Version"] = "2025-06-18"
	rec = do(h, http.MethodPost, mcpPath, headers, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, name := range toolNames {
		assert.Contains(t, rec.Body.String(), `"name":"`+name+`"`)
	}

	// Malformed JSON is rejected without a crash.
	rec = do(h, http.MethodPost, mcpPath, bearer(testAPIKey), `{"jsonrpc":`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestMCP_GetAndDeleteAreNotAllowed(t *testing.T) {
	for _, keys := range []map[string]bool{nil, testKeys} {
		h := testHandler(handlerOptions{apiKeys: keys, enableMCP: true})
		for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut} {
			rec := do(h, method, mcpPath, bearer(testAPIKey), "")
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "%s with %d keys", method, len(keys))
			assert.Equal(t, http.MethodPost, rec.Header().Get("Allow"))
		}
	}
}

func TestMCP_Disabled(t *testing.T) {
	h := testHandler(handlerOptions{apiKeys: testKeys})
	assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodPost, mcpPath, nil, initializeBody).Code)
	assert.Equal(t, http.StatusNotFound, do(h, http.MethodPost, mcpPath, bearer(testAPIKey), initializeBody).Code)
	assert.Equal(t, http.StatusOK, do(h, http.MethodGet, "/api/v2/strategies", bearer(testAPIKey), "").Code)
}

func TestMCP_OtherRoutesUnaffected(t *testing.T) {
	for _, enableMCP := range []bool{false, true} {
		h := testHandler(handlerOptions{apiKeys: testKeys, enableMCP: enableMCP})
		assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodGet, "/api/v2/strategies", nil, "").Code)
		key := map[string]string{"X-API-Key": testAPIKey}
		assert.Equal(t, http.StatusOK, do(h, http.MethodGet, "/healthz", nil, "").Code)
		assert.Equal(t, http.StatusOK, do(h, http.MethodGet, "/readyz", nil, "").Code)
		assert.Equal(t, http.StatusOK, do(h, http.MethodGet, "/api/v2/strategies", key, "").Code)
		assert.Equal(t, http.StatusOK, do(h, http.MethodGet, "/api/v2/analytics/savings", key, "").Code)
		assert.Equal(t, http.StatusNotFound, do(h, http.MethodGet, "/api/v2/clusters/home/namespaces/example/workloads/Deployment/missing", key, "").Code)
		assert.Equal(t, http.StatusNotFound, do(h, http.MethodGet, "/unknown", key, "").Code)
	}
}

func TestMCP_CORSPreflight(t *testing.T) {
	h := testHandler(handlerOptions{
		apiKeys: testKeys, corsOrigins: []string{"https://ui.example.com"}, enableMCP: true,
	})
	rec := do(h, http.MethodOptions, mcpPath, map[string]string{
		"Origin": "https://ui.example.com", "Access-Control-Request-Method": "POST",
	}, "")
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, "https://ui.example.com", rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Contains(t, rec.Header().Get("Access-Control-Allow-Headers"), "Authorization")
	assert.Contains(t, rec.Header().Get("Access-Control-Allow-Headers"), "Mcp-Protocol-Version")
}

// The server's WriteTimeout is shorter than a Prometheus query may take; it
// must not cut MCP responses, while it still applies to the REST API.
func TestMCP_OutlivesServerWriteTimeout(t *testing.T) {
	const writeTimeout = 150 * time.Millisecond
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * writeTimeout)
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "query_range") {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
			return
		}
		start, _ := strconv.ParseFloat(r.FormValue("start"), 64)
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[` +
			strconv.FormatInt(int64(start), 10) + `,"0.5"]]}]}}`))
	}))
	defer prom.Close()
	atelier := &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: prom.URL}},
	}

	web := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "example-apps"},
		Spec:       autoscalingv1alpha1.TailoringSpec{Target: autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"}},
	}

	srv := httptest.NewUnstartedServer(testHandler(handlerOptions{clusterName: "home", enableMCP: true}, atelier, web))
	srv.Config.WriteTimeout = writeTimeout
	srv.Start()
	defer srv.Close()

	cs, err := connect(t, srv.URL+mcpPath, nil)
	require.NoError(t, err)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_workload_metrics",
		Arguments: map[string]any{"namespace": "example-apps", "workload": "web", "container": "app", "resource": "cpu"},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"value":0.5`)

	resp, err := http.Get(srv.URL + "/api/v2/clusters/home/namespaces/example-apps/workloads/Deployment/web/metrics?container=app&resource=cpu")
	if err == nil {
		_, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	assert.Error(t, err, "the REST API keeps the server's WriteTimeout")
}

// errorLog records the messages and errors logged through a logr.Logger.
type errorLog struct {
	errors []string
	infos  []string
}

func (l *errorLog) logger() logr.Logger {
	return funcr.New(func(prefix, args string) {
		if strings.Contains(args, `"error"`) {
			l.errors = append(l.errors, args)
		} else {
			l.infos = append(l.infos, args)
		}
	}, funcr.Options{})
}

func TestMCPWritesAllowed(t *testing.T) {
	tests := []struct {
		name                   string
		enableMCP, allowWrites bool
		keys                   int
		want                   bool
		wantError              string
	}{
		{name: "writes off", enableMCP: true, keys: 1},
		{name: "writes off without keys", enableMCP: true},
		{name: "MCP off", allowWrites: true, keys: 1},
		{name: "no keys", enableMCP: true, allowWrites: true, wantError: "requires at least one API key"},
		{name: "keys", enableMCP: true, allowWrites: true, keys: 2, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var log errorLog
			got := mcpWritesAllowed(tt.enableMCP, tt.allowWrites, tt.keys > 0, log.logger())
			assert.Equal(t, tt.want, got)
			if tt.wantError == "" {
				assert.Empty(t, log.errors)
				return
			}
			require.Len(t, log.errors, 1)
			assert.Contains(t, log.errors[0], tt.wantError)
			assert.Contains(t, log.errors[0], "apply_recommendations is not registered")
		})
	}
}

func TestLogMCP(t *testing.T) {
	const open, ignored = "served without authentication", "--mcp-auth=false is ignored"
	for _, tt := range []struct {
		name               string
		enableMCP, mcpAuth bool
		keys               int
		want               []string
	}{
		{"keys", true, true, 1, nil},
		{"keys, opt-out asked for", true, false, 1, []string{ignored}},
		{"no keys", true, true, 0, []string{open}},
		{"no keys, opt-out asked for", true, false, 0, []string{open}},
		{"MCP off", false, false, 1, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var log errorLog
			logMCP(tt.enableMCP, tt.mcpAuth, tt.keys, log.logger())
			require.Len(t, log.infos, 1+len(tt.want))
			for i, want := range tt.want {
				assert.Contains(t, log.infos[1+i], want)
			}
		})
	}
}

func listToolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	require.NoError(t, err)
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestMCP_ApplyToolGating(t *testing.T) {
	writes := &service.ApplyOptions{ControllerNamespace: "sartor-system"}
	withWrites := handlerOptions{apiKeys: testKeys, enableMCP: true, mcpWrites: writes}
	tests := []struct {
		name    string
		opts    handlerOptions
		headers map[string]string
		want    bool
	}{
		{"flag off", handlerOptions{apiKeys: testKeys, enableMCP: true}, bearer(testAPIKey), false},
		{"writes without keys", handlerOptions{enableMCP: true, mcpWrites: writes}, nil, false},
		{"writes with keys", withWrites, bearer(testAPIKey), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(testHandler(tt.opts))
			defer srv.Close()
			cs, err := connect(t, srv.URL+mcpPath, tt.headers)
			require.NoError(t, err)
			names := listToolNames(t, cs)
			assert.Subset(t, names, toolNames)
			assert.Equal(t, tt.want, slices.Contains(names, applyTool))
			if !tt.want {
				_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
					Name: applyTool, Arguments: map[string]any{"workload": "web", "dryRun": false, "confirm": true},
				})
				require.Error(t, err, "an unregistered tool cannot be called")
				assert.Contains(t, err.Error(), applyTool)
			}
		})
	}
}

func TestMCP_ApplyToolRequiresAPIKey(t *testing.T) {
	h := testHandler(handlerOptions{
		apiKeys: testKeys, enableMCP: true,
		mcpWrites: &service.ApplyOptions{ControllerNamespace: "sartor-system"},
	})
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"apply_recommendations",` +
		`"arguments":{"workload":"web","dryRun":false,"confirm":true}}}`
	for _, body := range []string{initializeBody, call, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`} {
		assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodPost, mcpPath, nil, body).Code)
		assert.Equal(t, http.StatusForbidden, do(h, http.MethodPost, mcpPath, bearer("wrong"), body).Code)
		assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodPost, mcpPath+"?api_key=", nil, body).Code)
		assert.Equal(t, http.StatusForbidden, do(h, http.MethodPost, mcpPath+"?api_key=wrong", nil, body).Code)
	}

	headers := bearer(testAPIKey)
	headers["Mcp-Protocol-Version"] = "2025-06-18"
	rec := do(h, http.MethodPost, mcpPath, headers, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"name":"apply_recommendations"`)
	assert.Contains(t, rec.Body.String(), `"destructiveHint":true`)
}
