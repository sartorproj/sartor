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
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

// listed returns the items of all pages of a list of workloads.
func listed(c *tester, query url.Values, between func(page int)) (all []string) {
	c.Helper()
	for page := 0; ; page++ {
		var list WorkloadList
		c.get("/workloads?"+query.Encode(), &list)
		all = append(all, names(list.Items)...)
		if list.NextPageToken == nil {
			return all
		}
		require.NotEmpty(c, list.Items)
		query.Set("pageToken", *list.NextPageToken)
		if between != nil {
			between(page)
		}
	}
}

func TestWorkloadList(t *testing.T) {
	scaled := analyzed("", "apps", "api", "500m")
	scaled.Status.Autoscalers = []autoscalingv1alpha1.DetectedAutoscaler{{Kind: autoscalingv1alpha1.AutoscalerKindVPA}, {Kind: autoscalingv1alpha1.AutoscalerKindHPA}}
	scaled.Status.Scaling = &autoscalingv1alpha1.ScalingSummary{
		Conflicts:  []autoscalingv1alpha1.ScalingConflict{{}},
		Conversion: full().Status.Scaling.Conversion,
	}
	stateful := analyzed("", "apps", "db", "1")
	stateful.Spec.Target.Kind, stateful.Status.ObservedTarget.Kind = "StatefulSet", "StatefulSet"
	stateful.Name = "database"
	c := newTester(t, Options{}, analyzed("", "apps", "web", "250m"), scaled, stateful,
		analyzed("east", "shop", "cart", "2"), tailoring("east", "shop", "new"), tailoring("", "tools", "bus"))

	for query, want := range map[string][]string{
		"":              {"east/shop/cart", "east/shop/new", "home/apps/api", "home/apps/web", "home/apps/db", "home/tools/bus"},
		"order=desc":    {"home/tools/bus", "home/apps/db", "home/apps/web", "home/apps/api", "east/shop/new", "east/shop/cart"},
		"sort=workload": {"east/shop/cart", "east/shop/new", "home/apps/api", "home/apps/web", "home/apps/db", "home/tools/bus"},
		// Those without a saving are last in both directions.
		"sort=cpu":                                       {"east/shop/cart", "home/apps/db", "home/apps/api", "home/apps/web", "east/shop/new", "home/tools/bus"},
		"sort=cpu&order=desc":                            {"home/apps/web", "home/apps/api", "home/apps/db", "east/shop/cart", "home/tools/bus", "east/shop/new"},
		"sort=cost&order=desc":                           {"home/tools/bus", "home/apps/db", "home/apps/web", "home/apps/api", "east/shop/new", "east/shop/cart"}, // no prices
		"cluster=east":                                   {"east/shop/cart", "east/shop/new"},
		"cluster=east&cluster=home":                      {"east/shop/cart", "east/shop/new", "home/apps/api", "home/apps/web", "home/apps/db", "home/tools/bus"},
		"cluster=west":                                   nil,
		"namespace=tools&namespace=nobody":               {"home/tools/bus"},
		"kind=StatefulSet":                               {"home/apps/db"},
		"kind=StatefulSet.apps":                          {"home/apps/db"},
		"kind=StatefulSet.other":                         nil,
		"kind=statefulset":                               nil,
		"direction=mixed":                                {"east/shop/cart"},
		"direction=mixed&direction=over":                 {"east/shop/cart", "home/apps/api", "home/apps/web", "home/apps/db"},
		"autoscaler=HPA":                                 {"home/apps/api"},
		"autoscaler=none":                                {"east/shop/cart", "east/shop/new", "home/apps/web", "home/apps/db", "home/tools/bus"},
		"autoscaler=none&autoscaler=VPA":                 {"east/shop/cart", "east/shop/new", "home/apps/api", "home/apps/web", "home/apps/db", "home/tools/bus"},
		"autoscaler=KEDA":                                nil,
		"conflicts=true":                                 {"home/apps/api"},
		"conflicts=false&kind=Deployment&namespace=apps": {"home/apps/web"},
		"convertible=true":                               {"home/apps/api"},
		"convertible=false&kind=Deployment&cluster=home": {"home/apps/web", "home/tools/bus"},
		"included=false":                                 {"east/shop/new", "home/tools/bus"},
		"search=%20WE%20":                                {"home/apps/web"},
		"search=database":                                {"home/apps/db"},
		"search=":                                        {"east/shop/cart", "east/shop/new", "home/apps/api", "home/apps/web", "home/apps/db", "home/tools/bus"},
		"included=true&search=base":                      {"home/apps/db"},
	} {
		values, err := url.ParseQuery(query)
		require.NoError(t, err)
		var list WorkloadList
		c.get("/workloads?"+query, &list)
		assert.Equal(t, want, names(list.Items), query)
		assert.Equal(t, len(want), list.Total, query)
		for _, size := range []string{"1", "2", "5", "1000"} {
			paged := url.Values{"pageSize": {size}}
			for name, v := range values {
				paged[name] = v
			}
			assert.Equal(t, want, listed(c, paged, nil), "%s in pages of %s", query, size)
		}
	}
}

func TestWorkloadsByCost(t *testing.T) {
	c := newTester(t, Options{}, prometheus(t), analyzed("", "apps", "a", "900m"), analyzed("", "apps", "b", "100m"), tailoring("", "apps", "c"))
	for _, by := range []string{"cost", "memory"} {
		var list WorkloadList
		c.get("/workloads?order=desc&sort="+by, &list)
		want := []string{"home/apps/b", "home/apps/a", "home/apps/c"}
		assert.Equal(t, want, names(list.Items), by)
		assert.Equal(t, want, listed(c, url.Values{"order": {"desc"}, "sort": {by}, "pageSize": {"1"}}, nil), by)
	}
}

func TestPagesWhileWorkloadsChange(t *testing.T) {
	k8s := fakeClient(analyzed("", "apps", "b", "500m"), analyzed("", "apps", "d", "500m"), analyzed("", "apps", "f", "500m"), analyzed("", "apps", "h", "500m"))
	c := newTesterFor(t, Options{}, k8s)
	got := listed(c, url.Values{"pageSize": {"2"}}, func(page int) {
		if page == 0 {
			// The last one of the page is deleted, and one appears before and after it.
			require.NoError(t, k8s.Delete(t.Context(), analyzed("", "apps", "d", "1")))
			require.NoError(t, k8s.Create(t.Context(), analyzed("", "apps", "a", "500m")))
			require.NoError(t, k8s.Create(t.Context(), analyzed("", "apps", "e", "500m")))
		}
	})
	assert.Equal(t, []string{"home/apps/b", "home/apps/d", "home/apps/e", "home/apps/f", "home/apps/h"}, got)
}

func TestPageTokens(t *testing.T) {
	c := newTester(t, Options{}, analyzed("", "apps", "a", "500m"), analyzed("", "apps", "b", "500m"), full())
	var workloads WorkloadList
	c.get("/workloads?pageSize=1&sort=cpu", &workloads)
	var changes ChangeList
	c.get("/changes?pageSize=1", &changes)
	require.NotNil(t, changes.NextPageToken)
	assert.Equal(t, []int{3}, numbers(changes.Items))
	c.get("/changes?pageSize=200&pageToken="+*changes.NextPageToken, &changes)
	assert.Equal(t, []int{2, 1}, numbers(changes.Items), "the size may change")
	assert.Nil(t, changes.NextPageToken)

	token := *workloads.NextPageToken
	c.get("/workloads?sort=cpu&pageToken="+token, &workloads)
	assert.Len(t, workloads.Items, 2)
	for _, path := range []string{
		"/workloads?pageToken=" + token, "/workloads?sort=cpu&order=desc&pageToken=" + token,
		"/workloads?sort=cpu&search=a&pageToken=" + token, "/changes?pageToken=" + token, "/workloads?pageToken=", "/workloads?pageToken=%21",
		"/workloads?pageToken=e30", "/changes?pageToken=" + "eyJsIjp7IklEIjoiXHUwMDAwIn19",
	} {
		c.problem(path, http.StatusBadRequest, auth.CodeInvalidPageToken)
	}
}

func TestSeveralTailoringsForOneWorkload(t *testing.T) {
	older, newer, elsewhere := analyzed("", "apps", "web", "500m"), analyzed("home", "apps", "web", "250m"), analyzed("", "team", "web", "250m")
	newer.Name, newer.CreationTimestamp = "a-second", metav1.NewTime(newest)
	elsewhere.Spec.Target.Namespace = "apps"
	elsewhere.Status.ObservedTarget.Namespace = "apps"
	c := newTester(t, Options{}, older, newer, elsewhere)
	var list WorkloadList
	c.get("/workloads", &list)
	require.Equal(t, []string{"home/apps/web"}, names(list.Items))
	assert.Equal(t, &service.TailoringRef{Cluster: home, Namespace: "apps", Name: "web"}, list.Items[0].Tailoring)
	assert.Equal(t, []service.TailoringRef{{Cluster: home, Namespace: "team", Name: "web"}, {Cluster: home, Namespace: "apps", Name: "a-second"}}, *list.Items[0].OtherTailorings)
	assert.InDelta(t, 1, list.Totals.CPU.ReclaimableCores, 1e-9, "it is counted once")
	var clusters ClusterList
	c.get("/clusters", &clusters)
	assert.Equal(t, 1, clusters.Items[0].Workloads)
}

func TestAmbiguousWorkload(t *testing.T) {
	kafka := func(name, group, component string) *autoscalingv1alpha1.Tailoring {
		k := tailoring("", "apps", "bus")
		k.Name, k.Spec.Target.APIVersion, k.Spec.Target.Kind, k.Spec.Target.Component = name, group+"/v1", "Kafka", component
		return k
	}
	objs := []client.Object{kafka("a", "kafka.strimzi.io", "operator"), kafka("b", "kafka.strimzi.io", "exporter"), kafka("c", "example.com", "")}
	c := newTester(t, Options{}, objs...)
	const base = "/clusters/home/namespaces/apps/workloads/"
	for _, below := range []string{"", "/recommendation", "/history"} {
		p := c.problem(base+"Kafka/bus"+below, http.StatusBadRequest, auth.CodeAmbiguousWorkload)
		assert.Equal(t, []string{"Kafka.example.com", "Kafka.kafka.strimzi.io"}, p.Choices)
		p = c.problem(base+"Kafka.kafka.strimzi.io/bus"+below, http.StatusBadRequest, auth.CodeAmbiguousWorkload)
		assert.Equal(t, []string{"exporter", "operator"}, p.Choices)
	}
	var w WorkloadDetail
	c.get(base+"Kafka.kafka.strimzi.io/bus?component=operator", &w)
	assert.Equal(t, "a", w.Tailoring.Name)
	c.get(base+"Kafka/bus?component=exporter", &w)
	assert.Equal(t, "b", w.Tailoring.Name)
	c.get(base+"Kafka/bus?component=", &w)
	assert.Equal(t, "c", w.Tailoring.Name, "an empty component is the workload as a whole")
}

func TestUnusualClusterNames(t *testing.T) {
	for _, name := range []string{"arn:aws:eks:eu-1:123:cluster/prod", "a%2Fb", "with space", "..", "ä"} {
		c := newTester(t, Options{}, analyzed(name, "apps", "web", "500m"))
		var cluster Cluster
		path := "/clusters/" + url.PathEscape(name)
		if name == ".." {
			path = "/clusters/%2E%2E"
		}
		c.get(path, &cluster)
		assert.Equal(t, name, cluster.Name)
		var w WorkloadDetail
		c.get(path+"/namespaces/apps/workloads/Deployment/web", &w)
		assert.Equal(t, name, w.Cluster)
	}
}

// A Tailoring that got another target still has the history of the one before.
func TestFormerTarget(t *testing.T) {
	moved := full()
	moved.Spec.Target.Cluster, moved.Spec.Target.Name = "east", "new"
	before := moved.Status.ObservedTarget
	for i := range moved.Status.Changes {
		moved.Status.Changes[i].Target = before
	}
	c := newTester(t, Options{}, moved)
	var list WorkloadList
	c.get("/workloads", &list)
	assert.Equal(t, []string{"east/apps/new"}, names(list.Items))
	var past History
	c.get("/clusters/east/namespaces/apps/workloads/Deployment/new/history", &past)
	assert.Empty(t, past.Items, "the points are of the former target")
	var changes ChangeList
	c.get("/changes?cluster=east", &changes)
	assert.Empty(t, changes.Items)
	c.get("/changes?cluster=home&name=web&kind=Deployment.apps&namespace=apps&component=&state=merged", &changes)
	assert.Equal(t, []int{2}, numbers(changes.Items))
	var verified VerifiedSavings
	c.get("/analytics/verified-savings?cluster=east", &verified)
	assert.Zero(t, verified.Counts.Verified)
}

func TestListFails(t *testing.T) {
	c := newTesterFor(t, Options{}, brokenClient{fakeClient()})
	for _, path := range []string{
		"/clusters", "/clusters/a", "/workloads", webPath, webPath + "/recommendation", webPath + "/history", "/changes", "/analytics/savings",
		"/analytics/top-gains", "/analytics/verified-savings", webPath + "/metrics?container=a&resource=cpu", webPath + "/forecast?container=a&resource=cpu",
	} {
		c.problem(path, http.StatusInternalServerError, auth.CodeInternal)
	}
}
