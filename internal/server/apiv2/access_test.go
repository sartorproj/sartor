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

package apiv2

import (
	"cmp"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

func TestEveryOperationHasAPermission(t *testing.T) {
	server := reflect.TypeFor[StrictServerInterface]()
	operations := make([]string, 0, server.NumMethod())
	for i := range server.NumMethod() {
		operations = append(operations, server.Method(i).Name)
	}
	assert.ElementsMatch(t, operations, slices.Collect(maps.Keys(access.V2)))
}

func TestAuthorize_UnknownOperation(t *testing.T) {
	h := newHandler(Options{})
	_, err := h.authorize(nil, "DropEverything")(t.Context(), nil, httptest.NewRequest(http.MethodPost, "/", nil), nil)
	require.ErrorContains(t, err, "Nobody may use this")
}

func keyFor(t *testing.T, db *database.DB, k apikey.Key) []string {
	t.Helper()
	k.Name, k.CreatedBy = cmp.Or(k.Name, "test"), actor.Actor{Kind: actor.System, Name: "test"}
	token, _, err := apikey.NewStore(db).Create(t.Context(), k, apikey.MaxLifetime)
	require.NoError(t, err)
	return []string{"Authorization", "Bearer " + token}
}

// hidden is in every name that a key for the namespace shop of the cluster east can't see.
const hidden = "zzhidden"

// applied is what an agent keeps that applies a change of a Deployment in a namespace.
func applied(namespace, name string) *autoscalingv1alpha1.AppliedResources {
	now := metav1.Now()
	return &autoscalingv1alpha1.AppliedResources{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: autoscalingv1alpha1.AppliedResourcesName},
		Notices:    []autoscalingv1alpha1.AppliedNotice{{Reason: "NodesHidden", Message: "The agent in " + namespace + " can't see the nodes."}},
		Workloads: map[string]autoscalingv1alpha1.AppliedWorkload{"Deployment/" + name: {
			UID: "uid-" + name, Change: "chg_" + namespace, Revision: 1, Phase: autoscalingv1alpha1.AppliedBatches, Message: "2 of 5 pods in " + namespace,
			Since: now, StartedAt: &now, ActiveAt: &now, Active: true, Wanted: 5, Live: 2,
			Containers: map[string]autoscalingv1alpha1.AppliedContainer{"app": {
				Template: autoscalingv1alpha1.AppliedValues{CPURequest: new(resource.MustParse("1"))},
				From:     autoscalingv1alpha1.AppliedValues{CPURequest: new(resource.MustParse("1"))},
				To:       autoscalingv1alpha1.AppliedValues{CPURequest: new(resource.MustParse("500m")), CPULimit: new(resource.MustParse("2"))},
			}},
			Notices: []autoscalingv1alpha1.AppliedNotice{{Reason: "NoRoom", Message: "3 pods in " + namespace + " have no room on their node.", Count: 3}},
		}},
	}
}

// hiddenNumber finds the numbers of what a key must not see, 31337 and those
// close to it. The fraction of a time and an id can have the same digits.
var hiddenNumber = regexp.MustCompile(`(^|[^\w.-]|\W-)3133\d`)

// newHidingTester has things that aren't in that namespace wherever something can be.
func newHidingTester(t *testing.T) (*tester, *database.DB) {
	t.Helper()
	db := databasetest.New(t)
	return newHidingTesterOn(t, db), db
}

func newHidingTesterOn(t *testing.T, db *database.DB) *tester {
	t.Helper()
	profile := func(namespace, name string) *autoscalingv1alpha1.FitProfile {
		return &autoscalingv1alpha1.FitProfile{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: autoscalingv1alpha1.FitProfileSpec{Strategy: "percentile"}}
	}
	changed := func(namespace, name string, number int) *autoscalingv1alpha1.Tailoring {
		out := analyzed("", namespace, name, "250m")
		out.Status.PRState, out.Status.PRNumber = "open", number
		out.Status.Changes = []autoscalingv1alpha1.ChangeRecord{change(number, "open", 1), change(number+1, "merged", 2)}
		return out
	}
	web, secret := changed("shop", "web", 10), changed(hidden, hidden+"-web", 20)
	web.Spec.FitProfileRef = autoscalingv1alpha1.FitProfileRef{Name: "shared", Namespace: "profiles"}
	stages := slices.Concat(promoted(t, "shop", "web", "web", hidden+"-web"), promoted(t, "shop", hidden, hidden+"-web"), promoted(t, hidden, hidden, "web"))
	east := fleettest.NewCluster(t, db, "east", append(stages, web, secret, argoCD("shop", "web"), deployment("shop", "bare"), argoCD(hidden, hidden+"-web"), deployment(hidden, hidden+"-bare"),
		profile("profiles", "shared"), profile("profiles", hidden), profile(hidden, "balanced"), profile("shop", "balanced"),
		applied("shop", "bare"), applied(hidden, hidden+"-bare"))...)
	east.Results(t, web, secret)
	east.Set(t, "capabilities = array_append(capabilities, 'apply/v1')")
	remote := changed(hidden, hidden+"-web", 30)
	fleettest.NewCluster(t, db, hidden+"-cluster", append(promoted(t, "shop", "web", "web"), remote)...).Results(t, remote)
	fleettest.NewCluster(t, db, "north", deployment("shop", "web"))
	own := changed("shop", hidden+"-own", 40)
	record(t, db, own)
	for _, sql := range []string{
		`INSERT INTO discovery_reports (cluster_id, report, generated_at, error, failed_at) SELECT id, '{
			"schemaVersion": 1, "generatedAt": "2026-01-01T00:00:00Z", "cluster": "east", "window": "168h", "partial": true,
			"totals": {"workloads": 4, "analyzed": 2, "underProvisioned": 0, "protected": 0, "signalsUnknown": 0, "cpuCores": 31338.5, "memoryGiB": 31338.5, "requestedCpuCores": 31338.5,
				"requestedMemoryGiB": 31338.5, "lowConfidence": {"workloads": 0, "cpuCores": 0, "memoryGiB": 0}},
			"pricing": {}, "warnings": ["zzhidden"], "gpu": {"message": "zzhidden"}, "workloads": [
				{"namespace": "shop", "kind": "Deployment", "name": "web", "replicas": 2, "containers": [], "provisioning": "over", "protected": false,
					"cpuCores": 1, "memoryGiB": 2, "requestedCpuCores": 3, "requestedMemoryGiB": 4, "notes": []},
				{"namespace": "zzhidden", "kind": "Deployment", "name": "zzhidden", "replicas": 2, "containers": [], "provisioning": "over", "protected": false,
					"cpuCores": 31337.5, "memoryGiB": 31337.5, "requestedCpuCores": 31337.5, "requestedMemoryGiB": 31337.5, "notes": []}],
			"skipped": [{"namespace": "zzhidden", "kind": "Deployment", "name": "zzhidden", "reason": "failed"}, {"namespace": "shop", "kind": "Deployment", "name": "idle", "reason": "noMetrics"}]
			}', now(), 'zzhidden can''t be read', now() FROM clusters WHERE name = 'east'`,
	} {
		_, err := db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	addAlertsAndChanges(t, db)
	require.NoError(t, clusters.NewStore(db).SetMetricsCheck(t.Context(), east.ID, hidden))
	kube := fakeClient(own, prometheus(t), deployment("shop", hidden+"-own"))
	f := fleet.New(fleet.Options{
		DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(), Kubernetes: kube, Own: store.Kubernetes{Client: kube},
		Cluster: home, Log: logr.Discard(), Discovery: &service.DiscoveryOptions{Interval: time.Hour},
	})
	c := newTesterFor(t, Options{Database: db, Agents: clusters.NewStore(db), Fleet: f}, kube)
	c.scan()

	admin := keyFor(t, db, apikey.Key{Role: access.Admin})
	for path, body := range map[string]string{
		"/policies/shop":            `{"priority": 1, "scope": {"include": [{"clusters": ["east", "zzhidden-cluster"], "namespaces": ["shop", "zzhidden"]}]}}`,
		"/policies/all":             `{"priority": 2}`,
		"/policies/zzhidden-policy": `{"priority": 3, "scope": {"include": [{"clusters": ["east"], "namespaces": ["zzhidden"]}]}}`,
		"/webhooks/zzhidden":        `{"url": "https://zzhidden.example", "secret": "whsec_MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3"}`,
		"/clusters/east/namespaces/shop/workloads/Deployment/web/override":                          `{"paused": true}`,
		"/clusters/east/namespaces/zzhidden/workloads/Deployment/zzhidden-web/override":             `{"paused": true, "reason": "zzhidden"}`,
		"/clusters/zzhidden-cluster/namespaces/zzhidden/workloads/Deployment/zzhidden-web/override": `{"paused": true}`,
	} {
		rec := c.sendBody(http.MethodPut, path, body, admin...)
		require.Equal(t, http.StatusCreated, rec.Code, "%s: %s", path, rec.Body)
	}
	return c
}

// TestNamespaceKey asks everything there is with a key for one namespace. A new operation is
// tested too, without a change here.
func TestNamespaceKey(t *testing.T) {
	c, db := newHidingTester(t)
	key := keyFor(t, db, apikey.Key{Role: access.Operator, Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	admin := keyFor(t, db, apikey.Key{Role: access.Admin})
	require.Contains(t, c.send(http.MethodGet, "/workloads", admin...).Body.String(), hidden)

	var changes ChangeList
	c.get("/changes", &changes, key...)
	assert.ElementsMatch(t, []int{10, 11}, numbers(changes.Items))
	var all ChangeList
	c.get("/changes", &all, admin...)
	var secretChange string
	for _, item := range all.Items {
		if strings.Contains(item.Workload.Name, hidden) {
			secretChange = item.ID
		}
	}
	require.NotEmpty(t, secretChange)

	seen := map[string]string{
		"cluster": "east", "namespace": "shop", "kind": "Deployment", "name": "web", "change": changes.Items[0].ID, "policy": "shop", "webhook": "none", "rule": "none",
		"provider": "none", "drain": "none", "token": "none", "user": "none",
		"alert": "shop-alert", "incident": hidden, "route": hidden, "integration": "kargo", "receiver": "none",
	}
	concealed := maps.Clone(seen)
	maps.Copy(concealed, map[string]string{"namespace": hidden, "name": hidden + "-web", "change": secretChange, "policy": hidden + "-policy", "webhook": hidden, "alert": hidden + "-alert"})
	nothing := maps.Clone(concealed)
	maps.Copy(nothing, map[string]string{"namespace": "zznothing", "name": "zznothing-web", "change": "chg_nothing", "policy": "zznothing-policy", "webhook": "zznothing", "alert": "zznothing-alert", "incident": "zznothing", "route": "zznothing"})
	at := func(template string, values map[string]string) string {
		for name, value := range values {
			template = strings.ReplaceAll(template, "{"+name+"}", value)
		}
		require.NotContains(t, template, "{", "the test needs a value")
		return template
	}
	bodies := map[string]string{
		http.MethodPut: `{"paused": true, "priority": 9}`, http.MethodPost: `{"override": {"paused": true}, "name": "x", "version": "x"}`,
	}
	queries := map[string]string{"getWorkloadMetrics": "?container=app&resource=cpu", "getMetrics": "?container=app&resource=cpu", "getForecast": "?container=app&resource=cpu"}
	asked := 0
	for template, item := range c.spec.Paths.Map() {
		for method, op := range item.Operations() {
			name := method + " " + template
			query := queries[op.OperationID]
			rec := c.sendBody(method, at(template, seen)+query, bodies[method], key...)
			if op.OperationID != "getSpecification" {
				assert.NotContains(t, rec.Body.String(), hidden, name)
				assert.NotRegexp(t, hiddenNumber, rec.Body.String(), name)
			}
			assert.NotEqual(t, http.StatusInternalServerError, rec.Code, "%s: %s", name, rec.Body)
			asked++
			if !slices.ContainsFunc([]string{"{namespace}", "{change}", "{policy}", "{alert}", "{incident}", "{route}"}, func(part string) bool { return strings.Contains(template, part) }) {
				continue
			}
			// What can't be seen looks like what doesn't exist.
			secret := c.sendBody(method, at(template, concealed)+query, bodies[method], key...)
			none := c.sendBody(method, at(template, nothing)+query, bodies[method], key...)
			assert.GreaterOrEqual(t, secret.Code, 400, name)
			assert.Equal(t, none.Code, secret.Code, name)
			assert.Equal(t, strings.ReplaceAll(none.Body.String(), "zznothing", hidden), secret.Body.String(), name)
		}
	}
	assert.Greater(t, asked, 50)

	// Nor does an admin of another cluster see any of it.
	seen["cluster"], seen["policy"] = "north", "all"
	north := keyFor(t, db, apikey.Key{Role: access.Admin, Clusters: []string{"north"}})
	for template, item := range c.spec.Paths.Map() {
		for method, op := range item.Operations() {
			if op.OperationID == "getSpecification" {
				continue
			}
			body := c.sendBody(method, at(template, seen)+queries[op.OperationID], bodies[method], north...).Body.String()
			assert.NotContains(t, body, hidden, "%s %s", method, template)
			assert.NotRegexp(t, hiddenNumber, body, "%s %s", method, template)
			assert.NotContains(t, body, `"east"`, "%s %s", method, template)
		}
	}

	for _, path := range []string{"/workloads", "/fit-profiles", "/changes", "/overrides", "/discovery/workloads", "/discovery/skipped"} {
		var list struct{ Items []any }
		c.get(path+"?namespace="+hidden, &list, key...)
		assert.Empty(t, list.Items, path)
		c.problem(path+"?cluster="+hidden+"-cluster", http.StatusForbidden, auth.CodeForbidden, key...)
	}
	c.problem("/costs", http.StatusForbidden, auth.CodeForbidden, key...)
}

func TestNamespaceKey_Answers(t *testing.T) {
	c, db := newHidingTester(t)
	key := keyFor(t, db, apikey.Key{Role: access.Operator, Clusters: []string{"ea*"}, Namespaces: []string{"shop"}})
	admin := keyFor(t, db, apikey.Key{Role: access.Admin})

	var info ServerInfo
	c.get("/server-info", &info, key...)
	assert.Equal(t, []Grant{{Role: access.Operator, Clusters: &[]string{"ea*"}, Namespaces: &[]string{"shop"}}}, info.Caller.Grants)
	assert.Equal(t, &[]string{"ea*"}, info.Caller.Clusters)

	var one Cluster
	c.get("/clusters/east", &one, key...)
	assert.Equal(t, 1, one.Workloads)
	assert.Equal(t, 1, one.OpenPullRequests)
	assert.Empty(t, one.Agent.Problems)
	assert.Zero(t, one.Agent.Objects)
	c.get("/clusters/east", &one, admin...)
	assert.NotEmpty(t, one.Agent.Problems)

	var found Discovery
	c.get("/discovery", &found, key...)
	require.Len(t, found.Items, 1)
	item := found.Items[0]
	assert.Equal(t, 2, item.Totals.Workloads)
	assert.Equal(t, 1, item.Totals.Analyzed)
	assert.InDelta(t, 1, item.Totals.CPUCores, 1e-9)
	assert.False(t, *item.Partial, "what failed is in another namespace")
	assert.Equal(t, "The last scan of the cluster failed", *item.Message)
	assert.Equal(t, &Coverage{Clusters: 1, Namespaces: 1}, item.Coverage)
	c.get("/discovery?cluster=east", &found, admin...)
	assert.InDelta(t, 31338.5, found.Items[0].Totals.CPUCores, 1e-9)
	assert.Nil(t, found.Items[0].Coverage)

	var savings Savings
	c.get("/analytics/savings", &savings, key...)
	assert.Equal(t, &Coverage{Clusters: 1, Namespaces: 1}, savings.Coverage)
	assert.Len(t, savings.ByNamespace, 1)
	c.get("/analytics/savings", &savings, admin...)
	assert.Nil(t, savings.Coverage)
	var verified VerifiedSavings
	c.get("/analytics/verified-savings", &verified, key...)
	assert.NotNil(t, verified.Coverage)
	var chart Fleet
	c.get("/analytics/fleet", &chart, key...)
	assert.Equal(t, &Coverage{Clusters: 1, Namespaces: 1}, chart.Coverage)

	var profiles FitProfileList
	c.get("/fit-profiles", &profiles, key...)
	require.Len(t, profiles.Items, 2, "its own, and the one that its workload uses")
	assert.Equal(t, "shared", profiles.Items[0].Name)
	assert.Equal(t, "balanced", profiles.Items[1].Name)
	var policies PolicyList
	c.get("/policies", &policies, key...)
	require.Len(t, policies.Items, 2)
	for _, p := range policies.Items {
		if p.Name == "shop" {
			assert.True(t, p.Scope.OtherClusters)
			assert.True(t, p.Scope.OtherNamespaces)
		}
	}
	reader := keyFor(t, db, apikey.Key{Role: access.Viewer, Namespaces: []string{"shop"}})
	const web = "/clusters/east/namespaces/shop/workloads/Deployment/web/override"
	c.problemOf(c.sendBody(http.MethodPut, web, `{"paused": false}`, reader...), web, http.StatusForbidden, auth.CodeForbidden)
	assert.Equal(t, http.StatusOK, c.sendBody(http.MethodPut, web, `{"paused": false}`, append(slices.Clone(key), "If-Match", *etag(overrideRevision(c, web, key)))...).Code)
}

func overrideRevision(c *tester, path string, key []string) int64 {
	c.Helper()
	var o Override
	c.get(path, &o, key...)
	return o.Revision
}
