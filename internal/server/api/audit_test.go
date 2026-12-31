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
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/gitops/argocd"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

func TestAudit_Apply(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db := databasetest.Connect(t, proxy.URL)
	log := audit.NewLog(db, "home", logr.Discard())
	keys := apikey.NewStore(db)
	token, key, err := keys.Create(t.Context(), apikey.Key{Name: "bot", Role: access.Operator, CreatedBy: actor.Actor{Kind: actor.System}}, time.Hour)
	require.NoError(t, err)

	env := newRecEnv(t, recFleet()...)
	options := env.writeOptions()
	options.Audit = log
	mux := http.NewServeMux()
	mux.Handle("/mcp", env.h.MCPHandler("test", options))
	server := httptest.NewServer(auth.Middleware(auth.Keys{Secret: map[string]bool{"secret": true}, Database: keys}, mux))
	defer server.Close()
	apply := func(key, workload, cluster string) service.ApplyResult {
		t.Helper()
		client := &http.Client{Transport: headerTransport{"X-API-Key", key}}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(t.Context(),
			&mcp.StreamableClientTransport{Endpoint: server.URL + "/mcp", HTTPClient: client}, nil)
		require.NoError(t, err)
		defer func() { _ = cs.Close() }()
		return (&recSession{t: t, cs: cs}).apply(map[string]any{"workload": workload, "cluster": cluster, "dryRun": false, "confirm": true})
	}
	applied := apply(token, "web", recClusterA)
	require.Len(t, applied.Workloads, 1)
	require.Equal(t, service.ResultApplied, applied.Workloads[0].Result, applied.Workloads[0].Message)
	events, err := log.Events(t.Context(), audit.Query{Scope: access.Everything(), Action: string(audit.RecommendationApply), Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 2)
	done, started := events[0], events[1]
	assert.Equal(t, audit.Started, started.Result)
	assert.Equal(t, audit.Succeeded, done.Result)
	assert.Equal(t, started.OperationID, done.OperationID)
	assert.Equal(t, actor.Actor{Kind: actor.APIKey, ID: key.ID, Name: "bot", CredentialID: key.ID, Origin: actor.OriginMCP, Client: "test v0"}, done.Actor)
	assert.Equal(t, recClusterA, done.Object.Cluster)
	assert.Equal(t, "web", done.Object.Name)
	assert.NotEmpty(t, done.Details["pullRequest"])
	assert.NotEmpty(t, done.Details["changes"])

	// Without the database nobody could tell who did it, so it isn't done.
	calls := len(env.git.Calls)
	proxy.Cut()
	applied = apply("secret", "web", recClusterB)
	require.Len(t, applied.Workloads, 1)
	assert.Equal(t, service.ResultFailed, applied.Workloads[0].Result)
	assert.Contains(t, applied.Workloads[0].Message, "nothing was written")
	assert.Len(t, env.git.Calls, calls)
}

func TestAudit_ArgoCD(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	log := audit.NewLog(databasetest.Connect(t, proxy.URL), "home", logr.Discard())
	atelier := &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       autoscalingv1alpha1.AtelierSpec{ArgoCD: &autoscalingv1alpha1.ArgoCDConfig{Enabled: true}},
	}
	app := &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "shop", "namespace": "argocd"}, "spec": map[string]any{},
	}}
	app.SetGroupVersionKind(schema.GroupVersionKind{Group: argocd.ApplicationGroup, Version: argocd.ApplicationVersion, Kind: argocd.ApplicationKind})
	post := func(log *audit.Log, path string) (int, string) {
		t.Helper()
		mux := http.NewServeMux()
		h := NewHandler(newFakeClient(atelier.DeepCopy(), app.DeepCopy()))
		h.SetAudit(log)
		h.RegisterRoutes(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/argocd/apps/argocd/"+path, nil))
		return rec.Code, rec.Body.String()
	}
	paths := []string{"shop/sync", "shop/refresh?hard=true", "none/sync"}
	codes, bodies := make([]int, 0, len(paths)), make([]string, 0, len(paths))
	for _, path := range paths {
		code, body := post(nil, path)
		codes, bodies = append(codes, code), append(bodies, body)
	}
	same := func() {
		t.Helper()
		for i, path := range paths {
			code, body := post(log, path)
			assert.Equal(t, codes[i], code, path)
			assert.Equal(t, bodies[i], body, path)
		}
	}
	same()
	events, err := log.Events(t.Context(), audit.Query{Scope: access.Everything(), Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 3)
	assert.Equal(t, audit.Failed, events[0].Result)
	assert.NotEmpty(t, events[0].Reason)
	assert.Equal(t, audit.ArgoCDRefresh, events[1].Action)
	assert.Equal(t, true, events[1].Details["hard"])
	assert.Equal(t, audit.Succeeded, events[2].Result)
	assert.Equal(t, audit.Object{Type: audit.TypeArgoCDApplication, Cluster: "home", Namespace: "argocd", Name: "shop"}, events[2].Object)

	proxy.Cut()
	same()
}
