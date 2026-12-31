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
package alerts

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/targetkind"
)

func TestSubjectOf(t *testing.T) {
	for name, c := range map[string]struct {
		labels map[string]string
		want   string
	}{
		"nothing":           {nil, ""},
		"namespace":         {map[string]string{"namespace": "a"}, "namespace=a"},
		"pod":               {map[string]string{"namespace": "a", "pod": "p", "container": "c"}, "namespace=a, pod=p"},
		"container":         {map[string]string{"namespace": "a", "container": "c"}, "namespace=a, container=c"},
		"the first counts":  {map[string]string{"namespace": "a", "pod": "p", "statefulset": "s", "job_name": "j"}, "namespace=a, statefulset=s"},
		"job of Prometheus": {map[string]string{"namespace": "a", "job": "web"}, "namespace=a"},
		"labels of the exporter": {map[string]string{
			"namespace": "monitoring", "pod": "kube-state-metrics-0", "container": "kube-state-metrics", "exported_namespace": "a", "exported_pod": "p",
		}, "namespace=a, pod=p"},
		"only the pod of the exporter": {map[string]string{
			"namespace": "monitoring", "pod": "kube-state-metrics-0", "exported_namespace": "a", "deployment": "d",
		}, "namespace=a, deployment=d"},
		"no pod but that of the exporter": {map[string]string{"namespace": "monitoring", "pod": "kube-state-metrics-0", "exported_namespace": "a"}, "namespace=a"},
		"a node": {map[string]string{
			"namespace": "monitoring", "pod": "prometheus-node-exporter-x2x4z", "container": "node-exporter", "job": "node-exporter", "instance": "n1",
		}, ""},
		"the exporter itself": {map[string]string{"namespace": "monitoring", "pod": "kube-state-metrics-0", "job": "kubelet"}, "namespace=monitoring, pod=kube-state-metrics-0"},
	} {
		assert.Equal(t, c.want, subjectOf(c.labels).String(), name)
	}
}

func TestCreates(t *testing.T) {
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	m := (&Alerts{Options: Options{TargetKinds: kinds}}).newMatcher()
	const long = "a-deployment-with-a-name-that-is-really-too-long-for-its-pods"
	for _, c := range []struct {
		group, kind, name, pod string
		want                   bool
	}{
		{groupApps, kindDeployment, "web", "web-6d5f7c9b8d-x2x4z", true},
		{groupApps, kindDeployment, "web", "web-canary-6d5f7c9b8d-x2x4z", false},
		{groupApps, kindDeployment, "web", "web-x2x4z", false},
		{groupApps, kindDeployment, "web", "web-0", false},
		{groupApps, kindDeployment, "web", "web", false},
		{groupApps, kindDeployment, long, long[:longestPrefix] + "x2x4z", true},
		{groupApps, kindDeployment, long[:50], long[:50] + "-6d5f7c9x2x4z", true},
		{groupApps, kindDeployment, long[:40], long[:longestPrefix] + "x2x4z", false},
		{groupApps, kindStatefulSet, "db", "db-12", true},
		{groupApps, kindStatefulSet, "db", "db-main-0", false},
		{groupApps, kindDaemonSet, "logs", "logs-x2x4z", true},
		{groupApps, kindDaemonSet, "logs", "logs-aeiou", false},
		{groupBatch, kindJob, "import", "import-x2x4z", true},
		{groupBatch, kindJob, "import", "import-3-x2x4z", true},
		{groupBatch, kindCronJob, "report", "report-29123456-x2x4z", true},
		{groupBatch, kindCronJob, "report", "report-x2x4z", false},
		{"argoproj.io", "Rollout", "web", "web-6d5f7c9b8d-x2x4z", true},
		{"postgresql.cnpg.io", "Cluster", "pg", "pg-1", true},
		{"core.strimzi.io", "StrimziPodSet", "kafka-main", "kafka-main-2", true},
		{"rabbitmq.com", "RabbitmqCluster", "mq", "mq-server-0", false},
	} {
		got := m.creates(targetkind.Ref{GroupKind: schema.GroupKind{Group: c.group, Kind: c.kind}, Name: c.name}, c.pod)
		assert.Equal(t, c.want, got, "%s %s: %s", c.kind, c.name, c.pod)
	}
}

// object adds an object that the agent of the cluster east sent. The owner is Kind/name in group.
func (f *fixture) object(group, version, kind, namespace, name string, owner *targetkind.Ref, spec map[string]any) {
	f.t.Helper()
	metadata := map[string]any{"name": name, "namespace": namespace, "uid": kind + "-" + name}
	if owner != nil {
		metadata["ownerReferences"] = []any{map[string]any{
			"apiVersion": owner.Group + "/v1beta1", "kind": owner.Kind, "name": owner.Name, "uid": owner.Kind + "-" + owner.Name, "controller": true,
		}}
	}
	content, err := json.Marshal(map[string]any{"apiVersion": group + "/" + version, "kind": kind, "metadata": metadata, "spec": spec})
	require.NoError(f.t, err)
	f.exec(`INSERT INTO cluster_objects (cluster_id, api_group, kind, namespace, name, version, hash, content, memory)
		SELECT id, $2, $3, $4, $5, $6, 'x', $7, '[]' FROM clusters WHERE name = $1`, "east", group, kind, namespace, name, version, content)
}

func (f *fixture) agent(cluster string, sent bool) {
	f.t.Helper()
	require.NoError(f.t, clusters.NewStore(f.db).Create(f.t.Context(), cluster, actor.Actor{Kind: actor.System}))
	collectors := `[
		{"capability": "snapshot/v1", "group": "apps", "version": "v1", "kind": "Deployment", "state": "active"},
		{"capability": "snapshot/v1", "group": "apps", "version": "v1", "kind": "StatefulSet", "state": "active"},
		{"capability": "snapshot/v1", "group": "batch", "version": "v1", "kind": "CronJob", "state": "active"},
		{"capability": "snapshot/v1", "group": "rabbitmq.com", "version": "v1beta1", "kind": "RabbitmqCluster", "state": "active"}]`
	f.exec("UPDATE agents SET collectors = $2, snapshot_at = CASE WHEN $3 THEN now() END FROM clusters c WHERE c.id = cluster_id AND c.name = $1", cluster, collectors, sent)
}

func TestMatch(t *testing.T) {
	f := newFixture(t)
	f.agent("east", true)
	f.agent("new", false)
	container := map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "app"}}}}}
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, container)
	f.object(groupApps, "v1", kindDeployment, "shop", "twin-bcdfg", nil, container)
	f.object(groupApps, "v1", kindDeployment, "shop", "twin", nil, nil)
	f.object(groupApps, "v1", kindDaemonSet, "shop", "twin-bcdfghj", nil, nil)
	f.object(groupBatch, "v1", kindCronJob, "shop", "report", nil, nil)
	f.object(groupApps, "v1", kindStatefulSet, "shop", "mq-server", &targetkind.Ref{GroupKind: schema.GroupKind{Group: "rabbitmq.com", Kind: "RabbitmqCluster"}, Name: "mq"}, nil)
	f.object("rabbitmq.com", "v1beta1", "RabbitmqCluster", "shop", "mq", nil, nil)
	f.object(groupApps, "v1", kindDeployment, "other", "web", nil, container)
	f.exec("INSERT INTO clusters (name) VALUES ('home')")
	f.exec("INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters WHERE name = 'home'")

	in := func(cluster string, pairs ...string) place {
		t.Helper()
		l := map[string]string{"namespace": "shop"}
		for i := 0; i < len(pairs); i += 2 {
			l[pairs[i]] = pairs[i+1]
		}
		p, err := f.newMatcher().match(t.Context(), integration.Signal{Cluster: cluster, Labels: l})
		require.NoError(t, err)
		assert.Equal(t, p.workload.Name == "", p.unmatched != "", "either a workload or why there is none")
		return p
	}
	for _, c := range []struct{ label, value, want string }{
		{"pod", "web-6d5f7c9b8d-x2x4z", "Deployment shop/web"},
		{"deployment", "web", "Deployment shop/web"},
		{"pod", "mq-server-0", "RabbitmqCluster shop/mq"},
		{"statefulset", "mq-server", "RabbitmqCluster shop/mq"},
		{"job_name", "report-29123456", "CronJob shop/report"},
		{"cronjob", "report", "CronJob shop/report"},
		{"pod", "report-29123456-x2x4z", "CronJob shop/report"},
	} {
		p := in("east", c.label, c.value)
		assert.Equal(t, c.want, p.workload.String(), c.value)
		assert.NotNil(t, p.cluster)
	}
	assert.Equal(t, "Deployment shop/web", in("home", "pod", "web-6d5f7c9b8d-x2x4z").workload.String(), "a cluster without an agent")
	assert.Equal(t, "Deployment other/web", in("east", "namespace", "other", "container", "app").workload.String())

	for _, c := range []struct {
		p    place
		want string
	}{
		{in("east", "deployment", "gone", "pod", "web-6d5f7c9b8d-x2x4z"), "No workload found in labels: namespace=shop, deployment=gone"},
		{in("east", "container", "app"), "2 workloads match the labels: namespace=shop, container=app"},
		{in("east", "pod", "twin-bcdfghj-x2x4z"), "2 workloads match the labels: namespace=shop, pod=twin-bcdfghj-x2x4z"},
		{in("east"), "No workload found in labels: namespace=shop"},
		{in("east", "namespace", "", "pod", "web-6d5f7c9b8d-x2x4z"), "No workload found in labels: pod=web-6d5f7c9b8d-x2x4z"},
		{in("east", "namespace", ""), "No label says which workload it is about"},
		{in("new", "deployment", "web"), "The agent of the cluster has not sent its workloads yet"},
		{in("West", "deployment", "web"), `Sartor has no cluster "West"`},
		{in("", "deployment", "web"), "The alert doesn't say which cluster it is from"},
	} {
		assert.Equal(t, c.want, c.p.unmatched)
		assert.Empty(t, c.p.workload.Name)
	}

	f.alertmanager(amBody("g", amAlert{"f1", labels("cluster", "east", "namespace", "shop", "pod", "web-6d5f7c9b8d-x2x4z"), 0, firing},
		amAlert{"f2", labels("cluster", "east", "namespace", "shop", "pod", "web-6d5f7c9b8d-z4x2x"), 0, firing}))
	a := f.one()
	assert.Equal(t, []string{"east", "shop", "apps", "Deployment", "web", ""}, []string{a.Cluster, a.Namespace, a.Group, a.Kind, a.Name, a.Unmatched})
	assert.Equal(t, 2, a.SignalCount, "two pods of a workload are one alert")
}

func TestMatch_DefaultCluster(t *testing.T) {
	f := fixtureFor(t, databasetest.New(t), "SARTOR_ALERTMANAGER_CLUSTER", "home")
	unmatched := func(l map[string]string) string {
		t.Helper()
		f.alertmanager(amBody(l["alertname"], amAlert{l["alertname"], l, 0, firing}))
		return f.list()[0].Unmatched
	}
	assert.Equal(t, `Sartor has no cluster "home", which SARTOR_ALERTMANAGER_CLUSTER names`, unmatched(map[string]string{"alertname": "a"}))
	assert.Equal(t, `Sartor has no cluster "west"`, unmatched(map[string]string{"alertname": "b", "cluster": "west"}))

	f.exec("INSERT INTO clusters (name) VALUES ('home'), ('west')")
	unmatched(map[string]string{"alertname": "c"})
	assert.Equal(t, "home", f.list()[0].Cluster)
	unmatched(map[string]string{"alertname": "d", "cluster": "west"})
	assert.Equal(t, "west", f.list()[0].Cluster, "the alert knows better")
}

// A cluster can be added, or its agent connected, after the first alerts.
func TestMatch_KnownLater(t *testing.T) {
	f := newFixture(t)
	about := func(deployment string) map[string]string {
		return labels("cluster", "east", "namespace", "shop", "deployment", deployment)
	}
	fire := func() {
		t.Helper()
		f.alertmanager(amBody("g", amAlert{"f1", about("web"), time.Hour, firing}, amAlert{"f2", about("api"), time.Hour, firing}, amAlert{"f3", about("gone"), time.Hour, firing}))
	}
	state := func() map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, a := range f.list() {
			out[a.Cluster+"/"+a.Name] = fmt.Sprint(a.State, " ", a.Generation)
		}
		return out
	}
	fire()
	assert.Equal(t, map[string]string{"/": "firing 1"}, state())
	f.agent("east", false)
	fire()
	assert.Equal(t, map[string]string{"/": "resolved 1", "east/": "firing 1"}, state(), "keys for the cluster see it from now on")
	f.exec("UPDATE agents SET snapshot_at = now()")
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.object(groupApps, "v1", kindDeployment, "shop", "api", nil, nil)
	want := map[string]string{"/": "resolved 1", "east/": "firing 1", "east/web": "firing 1", "east/api": "firing 1"}
	for range 3 {
		fire()
		assert.Equal(t, want, state())
	}

	f.exec("DELETE FROM cluster_objects")
	fire()
	assert.Equal(t, want, state(), "it isn't forgotten again")

	ended := amAlert{"f1", about("web"), time.Hour, time.Minute}
	f.alertmanager(amBody("g", ended))
	want["east/web"] = "resolved 1"
	assert.Equal(t, want, state())
	f.alertmanager(amBody("g", ended, amAlert{"f3", about("gone"), time.Hour, 0}))
	want["east/"] = "resolved 1"
	assert.Equal(t, want, state())
}

func TestMatch_KnownWhenItFiresAgain(t *testing.T) {
	f := newFixture(t)
	about := labels("cluster", "east", "namespace", "shop", "deployment", "web")
	f.alertmanager(amBody("g", amAlert{"f1", about, 2 * time.Hour, firing}))
	f.alertmanager(amBody("g", amAlert{"f1", about, 2 * time.Hour, 2 * time.Minute}))
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	for range 2 {
		f.alertmanager(amBody("g", amAlert{"f1", about, time.Minute, firing}))
		list := f.list()
		require.Len(t, list, 2)
		assert.Equal(t, []string{"web", "firing", "", "resolved"}, []string{list[0].Name, list[0].State, list[1].Name, list[1].State})
		assert.EqualValues(t, 1, list[1].Generation)
	}
}
