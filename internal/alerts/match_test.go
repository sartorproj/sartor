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
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/visible"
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

// A cluster can be added, or its agent connected, after the first alerts. Nobody may read
// then that something is over that still fires.
func TestMatch_KnownLater(t *testing.T) {
	about := func(deployment string) map[string]string {
		return labels("cluster", "east", "namespace", "shop", "deployment", deployment)
	}
	for name, again := range map[string]func(*fixture, string){
		"sent again": func(f *fixture, body string) { f.alertmanager(body) },
		"by the job": func(f *fixture, _ string) { f.placed() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			body := func() string {
				return amBody("g", amAlert{"f1", about("web"), time.Hour, firing}, amAlert{"f2", about("web"), time.Hour, firing})
			}
			f.alertmanager(body())
			id := f.one().ID
			f.agent("east", false)
			again(f, body())
			a := f.one()
			assert.Equal(t, []string{id, "east", "", "The agent of the cluster has not sent its workloads yet"}, []string{a.ID, a.Cluster, a.Name, a.Unmatched})

			f.exec("UPDATE agents SET snapshot_at = now()")
			f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
			for range 2 {
				again(f, body())
				a = f.one()
				assert.Equal(t, []string{id, "east", "web", "", "firing"}, []string{a.ID, a.Cluster, a.Name, a.Unmatched, a.State})
			}
			f.exec("DELETE FROM cluster_objects")
			f.exec("UPDATE agents SET snapshot_at = now()")
			again(f, body())
			assert.Equal(t, "web", f.one().Name, "it isn't forgotten again")
			f.alertmanager(amBody("g", amAlert{"f3", about("web"), time.Hour, firing}))
			assert.Len(t, f.list(), 2, "nothing says anymore that this is the same")
			assert.Equal(t, []string{"alert.fired", "cluster.create", "alert.fired", "alert.fired"}, f.events(), "the second one has the cluster")

			f.alertmanager(amBody("g", amAlert{"f1", about("web"), time.Hour, 0}, amAlert{"f2", about("web"), time.Hour, 0}))
			d, err := f.Get(t.Context(), visible.Everything(), id)
			require.NoError(t, err)
			assert.Equal(t, "resolved", d.State)
		})
	}
}

func TestMatch_KnownLater_SeveralWorkloads(t *testing.T) {
	f := newFixture(t)
	about := func(deployment string) map[string]string {
		return labels("cluster", "east", "namespace", "shop", "deployment", deployment)
	}
	f.agent("east", false)
	send := func() {
		f.alertmanager(amBody("g", amAlert{"f1", about("web"), time.Hour, firing}, amAlert{"f2", about("web"), time.Hour, firing},
			amAlert{"f3", about("api"), time.Hour, firing}, amAlert{"f4", about("gone"), time.Hour, firing}))
	}
	send()
	id := f.one().ID
	names := func() map[string]int {
		t.Helper()
		out := map[string]int{}
		for _, a := range f.list() {
			assert.Equal(t, "firing", a.State)
			assert.EqualValues(t, 1, a.Generation)
			assert.Equal(t, a.ID == id, a.Name == "", "the alert goes on for what isn't known")
			out[a.Name] = a.SignalCount
		}
		return out
	}
	f.exec("UPDATE agents SET snapshot_at = now()")
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.object(groupApps, "v1", kindDeployment, "shop", "api", nil, nil)
	want := map[string]int{"web": 2, "api": 1, "": 1}
	f.placed()
	assert.Equal(t, want, names())
	assert.Equal(t, "No workload found in labels: namespace=shop, deployment=gone", f.detail(id).Unmatched, "the reason is up to date")
	send()
	assert.Equal(t, want, names())
	assert.Equal(t, []string{"cluster.create", "alert.fired", "alert.fired", "alert.fired"}, f.events())

	// When all are known, the alert is about what most of them are about.
	f = newFixture(t)
	f.agent("east", false)
	f.alertmanager(amBody("g", amAlert{"f1", about("web"), time.Hour, firing}, amAlert{"f2", about("web"), time.Hour, firing}, amAlert{"f3", about("api"), time.Hour, firing}))
	id = f.one().ID
	f.exec("UPDATE agents SET snapshot_at = now()")
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.object(groupApps, "v1", kindDeployment, "shop", "api", nil, nil)
	f.placed()
	assert.Len(t, f.list(), 2)
	assert.Equal(t, "web", f.detail(id).Name)
	assert.NotContains(t, f.events(), "alert.resolved")
}

// The alert for the workload can be there already, from a delivery with only new signals.
func TestMatch_KnownLater_BothFire(t *testing.T) {
	f := newFixture(t)
	about := labels("cluster", "east", "namespace", "shop", "deployment", "web")
	f.alertmanager(amBody("g", amAlert{"f1", about, time.Hour, firing}))
	id := f.one().ID
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.alertmanager(amBody("g", amAlert{"f2", about, time.Hour, firing}))
	f.placed()
	f.alertmanager(amBody("g", amAlert{"f1", about, time.Hour, firing}, amAlert{"f2", about, time.Hour, firing}, amAlert{"f3", about, time.Hour, firing}))
	list := f.list()
	require.Len(t, list, 2)
	for _, a := range list {
		assert.Equal(t, []string{"firing", "web"}, []string{a.State, a.Name})
	}
	assert.Equal(t, 1, f.detail(id).SignalCount)
	assert.NotContains(t, f.events(), "alert.resolved")
}

// The setting is corrected with a restart.
func TestMatch_CorrectedSetting(t *testing.T) {
	db := databasetest.New(t)
	f := fixtureFor(t, db, "SARTOR_ALERTMANAGER_CLUSTER", "nowhere")
	f.exec("INSERT INTO clusters (name) VALUES ('home')")
	f.exec("INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters")
	f.alertmanager(amBody("g", amAlert{"f1", labels("namespace", "shop", "deployment", "web"), time.Hour, firing}))
	id := f.one().ID
	f.placed()
	assert.Empty(t, f.one().Cluster)
	f = fixtureFor(t, db, "SARTOR_ALERTMANAGER_CLUSTER", "home")
	f.placed()
	a := f.one()
	assert.Equal(t, []string{id, "home", "web", "firing"}, []string{a.ID, a.Cluster, a.Name, a.State})
	assert.Equal(t, []string{"alert.fired", "alert.fired"}, f.events(), "the second one has the cluster")
}

func TestMatch_KnownWhenItFiresAgain(t *testing.T) {
	f := newFixture(t)
	about := labels("cluster", "east", "namespace", "shop", "deployment", "web")
	f.alertmanager(amBody("g", amAlert{"f1", about, 2 * time.Hour, firing}))
	f.alertmanager(amBody("g", amAlert{"f1", about, 2 * time.Hour, 2 * time.Minute}))
	id := f.one().ID
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.placed()
	assert.Empty(t, f.one().Name, "one that ended stays as it was")
	for range 2 {
		f.alertmanager(amBody("g", amAlert{"f1", about, time.Minute, firing}))
		a := f.one()
		assert.Equal(t, []string{id, "web", "firing"}, []string{a.ID, a.Name, a.State})
		assert.EqualValues(t, 2, a.Generation)
	}
}

// Matching again reads and changes many alerts in parts.
func TestMatch_ManyKnownLater(t *testing.T) {
	f := newFixture(t)
	for i := range 2*placeAtOnce + 1 {
		f.alertmanager(amBody(fmt.Sprint("g", i), amAlert{fmt.Sprint("f", i), labels("cluster", "east", "namespace", "shop", "deployment", "web"), time.Hour, firing}))
	}
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.placed()
	var placed, all int
	require.NoError(t, f.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&placed, &all) },
		"SELECT count(*) FILTER (WHERE name = 'web' AND ended_at IS NULL), count(*) FROM alerts"))
	assert.Equal(t, []int{2*placeAtOnce + 1, 2*placeAtOnce + 1}, []int{placed, all})
}

// The signals are read before other deliveries have to wait.
func TestMatch_ResolvedInBetween(t *testing.T) {
	f := newFixture(t)
	about := labels("cluster", "east", "namespace", "shop", "deployment", "web")
	f.alertmanager(amBody("g", amAlert{"f1", about, time.Hour, firing}, amAlert{"f2", about, time.Hour, firing}))
	f.alertmanager(amBody("h", amAlert{"f3", about, time.Hour, firing}))
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	times := 0
	between := func(ctx context.Context, fn func(pgx.Tx) error) error {
		times++
		f.alertmanager(amBody("g", amAlert{"f1", about, time.Hour, 0}))
		f.alertmanager(amBody("h", amAlert{"f3", about, time.Hour, 0}))
		return f.db.InTx(ctx, fn)
	}
	require.NoError(t, f.placeAgain(t.Context(), between))
	got := map[string]int{}
	for _, a := range f.list() {
		got[a.State+" "+a.Name]++
	}
	assert.Equal(t, map[string]int{"firing web": 1, "resolved ": 1}, got)

	require.NoError(t, f.placeAgain(t.Context(), between))
	assert.Equal(t, 1, times, "nothing new is known")
}

// A signal that was over when its alert got a workload may be about another one.
func TestMatch_FiresAgainAfterTheOthersWerePlaced(t *testing.T) {
	about := func(deployment string) map[string]string {
		return labels("cluster", "east", "namespace", "shop", "deployment", deployment)
	}
	for name, webEnded := range map[string]bool{"web fires": false, "web ended": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			web := amAlert{"f1", about("web"), 3 * time.Hour, firing}
			f.alertmanager(amBody("g", web, amAlert{"f2", about("api"), 3 * time.Hour, firing}))
			over := amAlert{"f2", about("api"), 3 * time.Hour, 10 * time.Minute}
			f.alertmanager(amBody("g", web, over))
			id := f.one().ID
			f.agent("east", true)
			f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
			f.object(groupApps, "v1", kindDeployment, "shop", "api", nil, nil)
			f.placed()
			require.Equal(t, "web", f.one().Name)
			if webEnded {
				web.ended = 6 * time.Minute
				f.alertmanager(amBody("g", web))
			}

			f.alertmanager(amBody("g", amAlert{"f2", about("api"), 5 * time.Minute, firing}))
			got := map[string]string{}
			for _, a := range f.list() {
				got[a.Name] = a.State
				assert.Equal(t, a.ID == id, a.Name == "web")
			}
			state := map[bool]string{false: "firing", true: "resolved"}[webEnded]
			assert.Equal(t, map[string]string{"web": state, "api": "firing"}, got)

			// What is late is still compared with what was last known of it.
			f.alertmanager(amBody("g", amAlert{"f2", about("api"), 5 * time.Minute, 2 * time.Minute}))
			f.alertmanager(amBody("g", amAlert{"f2", about("api"), 5 * time.Minute, firing}))
			got = map[string]string{}
			for _, a := range f.list() {
				got[a.Name] = a.State
			}
			assert.Equal(t, map[string]string{"web": state, "api": "resolved"}, got)
		})
	}
}

// What ended before the alert had a workload can be from elsewhere, also when it is sent again.
func TestMatch_SignalsFromElsewhere(t *testing.T) {
	f := newFixture(t)
	about := func(cluster, namespace string) map[string]string {
		return labels("cluster", cluster, "namespace", namespace, "deployment", "web")
	}
	shop := amAlert{"shop", about("east", "shop"), time.Hour, firing}
	f.alertmanager(amBody("g", shop, amAlert{"bank", about("east", "bank"), time.Hour, firing}, amAlert{"west", about("west", "shop"), time.Hour, firing}))
	over := func() {
		f.alertmanager(amBody("g", shop, amAlert{"bank", about("east", "bank"), time.Hour, 0}, amAlert{"west", about("west", "shop"), time.Hour, 0}))
	}
	over()
	id := f.one().ID
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.placed()
	over()
	for name, c := range map[string]struct {
		scope visible.Scope
		want  []string
	}{
		"everything": {visible.Everything(), []string{"bank", "shop", "west"}},
		"cluster":    {visible.Exactly([]string{"east"}), []string{"bank", "shop"}},
		"namespace":  {access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{"shop"}}), []string{"shop"}},
	} {
		d, err := f.Get(t.Context(), c.scope, id)
		require.NoError(t, err)
		var got []string
		for _, s := range d.Signals {
			got = append(got, s.Fingerprint)
		}
		assert.ElementsMatch(t, c.want, got, name)
		assert.Equal(t, len(c.want), d.SignalCount, name)
		list, total, err := f.List(t.Context(), c.scope, Filter{Limit: 10})
		require.NoError(t, err)
		assert.Equal(t, 1, total)
		assert.Equal(t, len(c.want), list[0].SignalCount, name)
	}
	for _, namespaces := range [][]string{{"bank"}, {}} {
		_, err := f.Get(t.Context(), access.In(access.Place{Namespaces: namespaces}), id)
		require.ErrorIs(t, err, ErrNotFound)
	}
}

// An alert without a workload ended, and the one of the workload fires when it comes back.
func TestMatch_FiresAgainInAnother(t *testing.T) {
	f := newFixture(t)
	about := labels("cluster", "east", "namespace", "shop", "deployment", "web")
	f.alertmanager(amBody("g", amAlert{"f1", about, 2 * time.Hour, firing}))
	f.alertmanager(amBody("g", amAlert{"f1", about, 2 * time.Hour, 5 * time.Minute}))
	id := f.one().ID
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.alertmanager(amBody("g", amAlert{"f2", about, time.Hour, firing}))
	f.alertmanager(amBody("g", amAlert{"f1", about, time.Minute, firing}))
	require.Len(t, f.list(), 2)
	for _, a := range f.list() {
		if a.ID == id {
			assert.Equal(t, "resolved", a.State)
			continue
		}
		assert.Equal(t, []string{"firing", "web"}, []string{a.State, a.Name})
		assert.Equal(t, 2, a.SignalCount)
	}
}

// When there is no room for another alert, the signals stay where they are, and the alert
// doesn't say what it is about.
func TestMatch_KnownLater_TooMany(t *testing.T) {
	f := newFixture(t)
	about := func(deployment string) map[string]string {
		return labels("cluster", "east", "namespace", "shop", "deployment", deployment)
	}
	f.alertmanager(amBody("g", amAlert{"f1", about("web"), time.Hour, firing}, amAlert{"f2", about("web"), time.Hour, firing}, amAlert{"f3", about("api"), time.Hour, firing}))
	id := f.one().ID
	f.exec(`INSERT INTO alerts (id, receiver, group_key, state, severity, title, unmatched, opened_at, last_seen_at)
		SELECT 'other' || i, 'alertmanager', sha256(i::text::bytea), 'firing', 'info', 'x', $1, now(), now() FROM generate_series(2, $2) i`, unmatchedWatchdog, maxOpen)
	f.agent("east", true)
	f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
	f.object(groupApps, "v1", kindDeployment, "shop", "api", nil, nil)
	f.placed()
	d := f.detail(id)
	assert.Equal(t, []string{"firing", ""}, []string{d.State, d.Name})
	assert.Equal(t, 3, d.SignalCount, "none is lost")
}

// crowded adds so many labels that not all are kept. By name they are before the others.
func crowded(labels map[string]string) map[string]string {
	for i := range 2 * maxLabels {
		labels[fmt.Sprintf("a_%03d", i)] = "x"
	}
	return labels
}

// A signal with too many labels isn't taken for one of the default cluster.
func TestMatch_TooManyLabels(t *testing.T) {
	const label, cluster = "SARTOR_ALERTMANAGER_CLUSTER_LABEL", "SARTOR_ALERTMANAGER_CLUSTER"
	for name, c := range map[string]struct {
		before string // the setting with the label when the signals came
		other  map[string]string
		want   []string
	}{
		"named by its label":           {"zone", labels("zone", "west"), []string{"shop"}},
		"in the same cluster":          {"zone", labels("zone", "east"), []string{"other", "shop"}},
		"the label is another one now": {"cluster", labels("zone", "west"), []string{"shop"}},
		"no label":                     {"zone", labels(), []string{"shop"}},
	} {
		t.Run(name, func(t *testing.T) {
			db := databasetest.New(t)
			f := fixtureFor(t, db, label, c.before, cluster, "east")
			shop := amAlert{"shop", labels("namespace", "shop", "deployment", "web"), time.Hour, firing}
			other := amAlert{"other", crowded(c.other), time.Hour, firing}
			other.labels["namespace"], other.labels["deployment"] = "shop", "web"
			f.alertmanager(amBody("g", shop))
			id := f.one().ID
			f.alertmanager(amBody("g", shop, other))
			// Both have to be in the same alert, whatever was known when they came.
			f.exec("UPDATE alert_signals SET alert_id = $1", id)
			f.exec("UPDATE alert_signals SET state = 'resolved', ends_at = now() WHERE fingerprint = 'other'")
			f.exec("DELETE FROM alerts WHERE id <> $1", id)
			f.agent("east", true)
			f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
			f = fixtureFor(t, db, label, "zone", cluster, "east")
			f.placed()
			require.Equal(t, "east", f.detail(id).Cluster)

			for _, scope := range []visible.Scope{
				visible.Exactly([]string{"east"}), access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{"shop"}}),
			} {
				d, err := f.Get(t.Context(), scope, id)
				require.NoError(t, err)
				var got []string
				for _, s := range d.Signals {
					got = append(got, s.Fingerprint)
				}
				assert.ElementsMatch(t, c.want, got)
				assert.Equal(t, len(c.want), d.SignalCount)
			}
			assert.Equal(t, 2, f.detail(id).SignalCount)
		})
	}
}

// The labels that say what an alert is about are kept, so it gets its workload, at once and later.
func TestMatch_TooManyLabels_Workload(t *testing.T) {
	for _, later := range []bool{false, true} {
		f := newFixture(t)
		know := func() {
			f.agent("east", true)
			f.object(groupApps, "v1", kindDeployment, "shop", "web", nil, nil)
		}
		if !later {
			know()
		}
		f.alertmanager(amBody("g", amAlert{"f", crowded(labels("cluster", "east", "namespace", "shop", "deployment", "web")), time.Hour, firing}))
		if later {
			know()
			f.placed()
		}
		a := f.one()
		assert.Equal(t, []string{"east", "shop", "web"}, []string{a.Cluster, a.Namespace, a.Name})
		assert.Len(t, a.Signals[0].Labels, maxLabels)
	}
}

func TestMatch_TooManyLabels_NotSure(t *testing.T) {
	db := databasetest.New(t)
	f := fixtureFor(t, db)
	f.alertmanager(amBody("g", amAlert{"f", crowded(labels("zone", "west")), time.Hour, firing}))
	f.agent("east", true)
	f = fixtureFor(t, db, "SARTOR_ALERTMANAGER_CLUSTER_LABEL", "zone", "SARTOR_ALERTMANAGER_CLUSTER", "east")
	f.placed()
	assert.Empty(t, f.one().Cluster, "it can't be known that the alert has no such label")
}

func TestCleanLabels(t *testing.T) {
	f := newFixture(t)
	assert.Equal(t, map[string]string{"cluster": "west", "zone": "…", "empty": ""}, cleanLabels(map[string]string{
		"cluster": "west", "cluster\x00": "east", "\u202ecluster": "east", "zone": "\x00", "empty": " ",
	}, f.locatorOf(am)))
	assert.Len(t, cleanLabels(crowded(labels("cluster", "west")), nil), maxLabels)
	assert.Nil(t, f.locatorOf(signed))
	assert.Nil(t, f.locatorOf("nobody"))
}
