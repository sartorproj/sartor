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
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/webhook"
)

func keysOf(t *testing.T, databaseURL string, args ...string) (code int, out, errOut string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code = runKeys(t.Context(), args, databaseURL, noKube, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestKeys(t *testing.T) {
	databaseURL := databasetest.URL(t) // not migrated yet: the command can run before the server
	code, out, errOut := keysOf(t, databaseURL, "create", "--name", "ci", "--role", "operator", "--expires-in", "30d",
		"--cluster", "a", "--cluster=b")
	require.Zero(t, code, errOut)
	token := strings.TrimSpace(out)
	assert.True(t, apikey.Issued(token), "only the key is written to stdout")
	assert.NotContains(t, errOut, token)
	assert.Contains(t, errOut, "from now on every request needs an API key")

	saved := apikey.NewStore(databasetest.Connect(t, databaseURL))
	key, err := saved.Check(t.Context(), token)
	require.NoError(t, err)
	assert.Equal(t, access.Operator, key.Role)
	assert.Equal(t, []string{"a", "b"}, key.Clusters)
	assert.Equal(t, actor.Actor{Kind: actor.System, Name: "server keys", Origin: "command"}, key.CreatedBy)
	assert.WithinDuration(t, time.Now().Add(30*24*time.Hour), key.ExpiresAt, time.Minute)

	code, out, errOut = keysOf(t, databaseURL, "create", "--name", "short", "--expires-in", "2h")
	require.Zero(t, code, errOut)
	assert.NotContains(t, errOut, "from now on")
	second := strings.TrimSpace(out)
	code, _, errOut = keysOf(t, databaseURL, "revoke", key.ID)
	require.Zero(t, code, errOut)
	_, err = saved.Check(t.Context(), token)
	require.ErrorIs(t, err, apikey.ErrRevoked)

	code, out, _ = keysOf(t, databaseURL, "list")
	require.Zero(t, code)
	assert.NotContains(t, out, second)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 3)
	assert.Regexp(t, key.ID+` +ci +operator +a,b +all +revoked .+Z +\d{4}-.+Z$`, lines[1])
	assert.Regexp(t, `short +viewer +all +all +active .+ never$`, lines[2])
	_, err = databasetest.Connect(t, databaseURL).Exec(t.Context(), "UPDATE api_keys SET expires_at = now()")
	require.NoError(t, err)
	_, out, _ = keysOf(t, databaseURL, "list")
	assert.Contains(t, out, "expired")
}

func TestKeys_Limits(t *testing.T) {
	databaseURL := databasetest.URL(t)
	code, out, errOut := keysOf(t, databaseURL, "create", "--name", "shop", "--role", "operator",
		"--cluster", "prod-*", "--namespace", "shop", "--namespace=shop-*")
	require.Zero(t, code, errOut)
	saved := apikey.NewStore(databasetest.Connect(t, databaseURL))
	key, err := saved.Check(t.Context(), strings.TrimSpace(out))
	require.NoError(t, err)
	want := access.Grant{Role: access.Operator, Clusters: []string{"prod-*"}, Namespaces: []string{"shop", "shop-*"}}
	assert.Equal(t, []access.Grant{want}, key.Grants())
	_, out, _ = keysOf(t, databaseURL, "list")
	assert.Regexp(t, `shop +operator +prod-\* +shop,shop-\* +active`, out)

	code, _, errOut = keysOf(t, databaseURL, "create", "--name", "x", "--role", "admin", "--namespace", "shop")
	assert.NotZero(t, code)
	assert.Contains(t, errOut, "namespaces")
	code, _, errOut = keysOf(t, databaseURL, "create", "--name", "x", "--role", "approver")
	assert.Equal(t, 2, code)
	assert.Contains(t, errOut, "use viewer, operator or admin")
}

func TestKeys_LastAdmin(t *testing.T) {
	databaseURL := databasetest.URL(t)
	create := func() string {
		t.Helper()
		code, out, errOut := keysOf(t, databaseURL, "create", "--name", "root", "--role", "admin")
		require.Zero(t, code, errOut)
		key, err := apikey.NewStore(databasetest.Connect(t, databaseURL)).Check(t.Context(), strings.TrimSpace(out))
		require.NoError(t, err)
		return key.ID
	}
	first := create()
	code, _, errOut := keysOf(t, databaseURL, "revoke", first)
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "--allow-no-admin")
	assert.Contains(t, errOut, "server keys create")

	second := create()
	code, _, errOut = keysOf(t, databaseURL, "revoke", first)
	require.Zero(t, code, errOut)
	code, _, _ = keysOf(t, databaseURL, "revoke", second)
	assert.Equal(t, 1, code)
	code, _, errOut = keysOf(t, databaseURL, "revoke", second, "--allow-no-admin")
	require.Zero(t, code, errOut)
	_, out, _ := keysOf(t, databaseURL, "list")
	assert.NotContains(t, out, "active")
}

func TestKeys_Mistakes(t *testing.T) {
	const databaseURL = "postgres://user:hunter2@127.0.0.1:1/none"
	for name, test := range map[string]struct {
		databaseURL string
		args        []string
		code        int
		want        string
	}{
		"nothing":        {databaseURL, nil, 2, "server keys create"},
		"help":           {databaseURL, []string{"help"}, 0, "server keys create"},
		"create help":    {databaseURL, []string{"create", "-h"}, 0, "server keys create"},
		"unknown":        {databaseURL, []string{"delete"}, 2, "server keys create"},
		"unknown flag":   {databaseURL, []string{"create", "--nam", "x"}, 2, "flag provided but not defined"},
		"role":           {databaseURL, []string{"create", "--name", "x", "--role", "root"}, 2, "unknown role"},
		"days":           {databaseURL, []string{"create", "--name", "x", "--expires-in", "-1d"}, 2, "number of days"},
		"duration":       {databaseURL, []string{"create", "--name", "x", "--expires-in", "soon"}, 2, "invalid duration"},
		"more arguments": {databaseURL, []string{"create", "--name", "my", "key"}, 2, "server keys create"},
		"no id":          {databaseURL, []string{"revoke"}, 2, "server keys create"},
		"no database":    {"", []string{"list"}, 1, database.URLVariable + " is not set"},
		"invalid URL":    {"postgres://a:hunter2@b:c/d", []string{"list"}, 1, "invalid " + database.URLVariable},
		"away":           {databaseURL, []string{"list"}, 1, "connect"},
	} {
		code, out, errOut := keysOf(t, test.databaseURL, test.args...)
		assert.Equal(t, test.code, code, name)
		assert.Empty(t, out, name)
		assert.Contains(t, errOut, test.want, name)
		assert.NotContains(t, errOut, "hunter2", name)
	}

	valid := databasetest.URL(t)
	code, _, errOut := keysOf(t, valid, "create")
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "needs a name")
	code, _, errOut = keysOf(t, valid, "revoke", "nothing")
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "unknown API key")

	code = runKeys(t.Context(), []string{"create", "--name", "x"}, valid, noKube, brokenWriter{}, &bytes.Buffer{})
	assert.Equal(t, 1, code)
	keys, err := apikey.NewStore(databasetest.Connect(t, valid)).List(t.Context())
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.NotNil(t, keys[0].RevokedAt, "nobody has seen this key")
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestUseDatabase(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	proxy.Cut()
	db, err := database.Open(proxy.URL)
	require.NoError(t, err)
	defer db.Close()
	tailoring := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web"}}
	tailoring.Spec.Target = autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"}
	tailoring.Status.RecommendationHistory = []autoscalingv1alpha1.RecommendationPoint{{Time: metav1.Now()}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tailoring).Build()

	options := handlerOptions{clusterName: "home"}
	auditLog := audit.NewLog(db, "home", logr.Discard())
	webhooks := webhook.NewStore(db, nil, webhook.Networks{})
	options.useDatabase(db, auditLog, webhooks)
	h := newHandler(api.NewHandler(c), options)
	assert.Equal(t, http.StatusServiceUnavailable, do(h, http.MethodGet, "/readyz", nil, "").Code)
	assert.Equal(t, http.StatusOK, do(h, http.MethodGet, "/healthz", nil, "").Code)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	fixer := newFixer(db, &fleet.Fleet{}, &troubleshoot.Troubleshooter{}, auditLog, api.NewHandler(c), logr.Discard())
	go func() {
		recorder := history.NewRecorder(tailoringsOf(store.Kubernetes{Client: c}, nil), "home", logr.Discard())
		sender := webhook.NewSender(webhooks, "test", logr.Discard())
		watcher := troubleshoot.New(troubleshoot.Options{DB: db, Cluster: "home", Log: logr.Discard()})
		done <- useDatabase(ctx, db, auditLog, nil, nil, nil, watcher, fixer, logr.Discard(), nothingAtStart,
			recorder.Job(), sender.Job())
	}()
	proxy.Restore()
	ready := func() bool { return do(h, http.MethodGet, "/readyz", nil, "").Code == http.StatusOK }
	require.Eventually(t, ready, 10*time.Second, 10*time.Millisecond)
	recorded := func() (cluster string) {
		_ = db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&cluster) },
			"SELECT c.name FROM recommendation_points p JOIN workloads w ON w.id = p.workload_id "+
				"JOIN clusters c ON c.id = w.cluster_id")
		return cluster
	}
	require.Eventually(t, func() bool { return recorded() == "home" }, 10*time.Second, 10*time.Millisecond)
	proxy.Cut()
	assert.True(t, ready(), "a later outage doesn't take the server out of service")
	cancel()
	require.NoError(t, <-done)
}

func TestNewFixer(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	assert.Nil(t, newFixer(nil, nil, nil, nil, api.NewHandler(c), logr.Discard()), "it analyzes nothing")
	fixer := newFixer(nil, &fleet.Fleet{}, &troubleshoot.Troubleshooter{}, nil, api.NewHandler(c), logr.Discard())
	assert.Nil(t, fixer.Prices(t.Context()).CPUPricePerCoreHour, "there is no Atelier")
}

// The API v2 behind the same middleware as everything else.
func TestAPIV2(t *testing.T) {
	const cluster = "arn:aws:eks:eu-central-1:123:cluster/prod"
	tailoring := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "web"}}
	tailoring.Spec.Target = autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"}
	clusterPath := "/api/v2/clusters/" + url.PathEscape(cluster)

	h := testHandler(handlerOptions{clusterName: cluster}, tailoring)
	workloadPath := clusterPath + "/namespaces/apps/workloads/Deployment/web"
	for _, path := range []string{"/api/v2/clusters", clusterPath, workloadPath} {
		rec := do(h, http.MethodGet, path, nil, "")
		assert.Equal(t, http.StatusOK, rec.Code, path)
		assert.Contains(t, rec.Body.String(), cluster)
	}
	for _, path := range []string{"/api/v2", "/api/v2/", "/api/v2/nothing"} {
		rec := do(h, http.MethodGet, path, nil, "")
		assert.Equal(t, http.StatusNotFound, rec.Code, path)
		assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"), path)
	}
	assert.Equal(t, http.StatusMethodNotAllowed, do(h, http.MethodPost, "/api/v2/workloads", nil, "").Code)

	h = testHandler(handlerOptions{
		clusterName: cluster, apiKeys: testKeys, corsOrigins: []string{"https://ui.example.com"},
	}, tailoring)
	assert.Equal(t, http.StatusOK, do(h, http.MethodGet, "/api/v2/workloads", bearer(testAPIKey), "").Code)
	for _, path := range []string{
		"/api/v2/workloads", "/api/v2/openapi.yaml", "/api/v2/workloads?api_key=" + testAPIKey, "/api/v2/nothing",
	} {
		rec := do(h, http.MethodGet, path, nil, "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, path)
		assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"), path)
	}
	rec := do(h, http.MethodOptions, "/api/v2/workloads", map[string]string{
		"Origin": "https://ui.example.com", "Access-Control-Request-Method": "GET",
	}, "")
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, "https://ui.example.com", rec.Header().Get("Access-Control-Allow-Origin"))
}

func nothingAtStart(context.Context) error { return nil }
