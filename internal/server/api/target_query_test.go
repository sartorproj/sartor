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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/targetkind"
)

func kafkaTailoring(name, component, deployment, container string) *autoscalingv1alpha1.Tailoring {
	target := autoscalingv1alpha1.TargetRef{APIVersion: "kafka.strimzi.io/v1", Kind: "Kafka", Name: "bus", Component: component}
	tl := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps"},
		Spec:       autoscalingv1alpha1.TailoringSpec{Target: target},
		Status: autoscalingv1alpha1.TailoringStatus{
			TargetFound: true,
			PodSource:   &autoscalingv1alpha1.PodSource{Kind: "Deployment", Names: []string{deployment}},
			LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
				Timestamp:  metav1.Now(),
				Containers: []autoscalingv1alpha1.ContainerRecommendation{{Name: container}},
			},
		},
	}
	observed(tl)
	return tl
}

func TestContainerQuery_OtherKinds(t *testing.T) {
	retargeted := kafkaTailoring("retargeted", "cruise-control", "old", "cruise-control")
	retargeted.Spec.Target.Name = "other"
	s := newTestService(readOnlyClient(t,
		kafkaTailoring("eo", "entity-operator", "bus-entity-operator", "topic-operator"),
		kafkaTailoring("cc", "cruise-control", "bus-cruise-control", "cruise-control"),
		kafkaTailoring("same-1", "one", "bus-one", "shared"), kafkaTailoring("same-2", "two", "bus-two", "shared"), retargeted,
	))
	s.TargetKinds = targetKinds(t, "")
	const base = "namespace=apps&kind=Kafka&name=bus&containerName="
	for _, tt := range []struct{ query, want, err string }{
		{base + "topic-operator", "bus-entity-operator", ""},
		{base + "cruise-control", "bus-cruise-control", ""},
		{base + "shared", "", "several components of Kafka bus can have this container: set component"},
		{base + "shared&component=two", "bus-two", ""},
		{base + "shared&component=three", "", `the pods of Kafka bus are not known: no Tailoring targets it with component "three"`},
		{base + "nothing", "", "set component"},
		{base + "nothing&component=cruise-control", "bus-cruise-control", ""},
		{base + "topic-operator&cluster=east", "", `no Tailoring targets it in cluster "east"`},
		{"namespace=other&kind=Kafka&name=bus&containerName=topic-operator", "", "no Tailoring targets it"},
		{"namespace=apps&kind=Kafka&name=other&containerName=cruise-control", "", "not known to Tailoring retargeted: it was not analyzed yet"},
		{"namespace=apps&kind=Kafka&containerName=x", "", "name"},
		{"namespace=apps&kind=Deployment&name=web&containerName=app", "web", ""},
		{"namespace=apps&name=web&containerName=app", "web", ""},
	} {
		query, err := url.ParseQuery(tt.query + "&resourceType=cpu")
		require.NoError(t, err)
		q, err := s.containerQuery(t.Context(), containerRequest{
			namespace: query.Get("namespace"), kind: query.Get("kind"), name: query.Get("name"),
			component: query.Get("component"), cluster: query.Get("cluster"),
			containerName: query.Get("containerName"), resourceType: query.Get("resourceType"),
		}, time.Hour)
		if tt.err != "" {
			assert.ErrorContains(t, err, tt.err, tt.query)
			continue
		}
		require.NoError(t, err, tt.query)
		assert.Equal(t, metrics.Workload{Kind: "Deployment", Name: tt.want}, q.workload, tt.query)
	}
}

func targetKinds(t *testing.T, config string) *targetkind.Registry {
	t.Helper()
	c, err := targetkind.ParseConfig([]byte(config))
	require.NoError(t, err)
	r, err := targetkind.New(c)
	require.NoError(t, err)
	return r
}

// The chart asks for the pods that the analysis found, also with the legacy
// parameter podNamePrefix.
func TestGetPrometheusMetrics_OtherKinds(t *testing.T) {
	var queries []string
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.FormValue("query"))
		kind := "vector"
		if strings.HasSuffix(r.URL.Path, "query_range") {
			kind = "matrix"
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":%q,"result":[]}}`, kind)
	}))
	defer prom.Close()

	tailoring := func(apiVersion, kind, name, cluster string, source *autoscalingv1alpha1.PodSource, change func(*autoscalingv1alpha1.Tailoring)) *autoscalingv1alpha1.Tailoring {
		tl := &autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Name: strings.ToLower(kind) + "-" + name + "-" + cluster, Namespace: "apps"},
			Spec:       autoscalingv1alpha1.TailoringSpec{Target: autoscalingv1alpha1.TargetRef{APIVersion: apiVersion, Kind: kind, Name: name, Cluster: cluster}},
			Status:     autoscalingv1alpha1.TailoringStatus{TargetFound: true, PodSource: source},
		}
		observed(tl)
		if change != nil {
			change(tl)
		}
		return tl
	}
	through := func(kind, by string, names ...string) *autoscalingv1alpha1.PodSource {
		return &autoscalingv1alpha1.PodSource{Kind: kind, Names: names, Through: by}
	}
	notReady := func(tl *autoscalingv1alpha1.Tailoring) {
		tl.Status.Conditions = []metav1.Condition{{
			Type: engine.ConditionTypeReady, Status: metav1.ConditionFalse, Message: "Kafka apps/bus has no Deployment", LastTransitionTime: metav1.Now(),
		}}
	}
	const cluster = "east"
	objs := []client.Object{
		&autoscalingv1alpha1.Atelier{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: prom.URL, ClusterLabel: "cluster"}},
		},
		tailoring("batch/v1", "CronJob", "report", cluster, through("CronJob", "Job", "report"), nil),
		tailoring("batch/v1", "CronJob", "report", "west", through("CronJob", "Job", "report"), nil),
		tailoring("batch/v1", "Job", "migrate", cluster, through("Job", "Itself", "migrate"), gone),
		tailoring("keda.sh/v1alpha1", "ScaledJob", "worker", cluster, through("ScaledJob", "Job", "worker"), nil),
		tailoring("argoproj.io/v1alpha1", "Rollout", "shop", cluster, through("Rollout", "ReplicaSet", "shop"), nil),
		tailoring("kafka.strimzi.io/v1", "KafkaNodePool", "brokers", cluster, through("StrimziPodSet", "Itself", "bus-brokers"), nil),
		tailoring("kafka.strimzi.io/v1", "Kafka", "bus", cluster, nil, notReady),
		tailoring("example.com/v1", "App", "mine", cluster, through("StatefulSet", "", "mine-a", "mine-b"), nil),
		tailoring("rabbitmq.com/v1beta1", "RabbitmqCluster", "mq", cluster, through("StatefulSet", "", "mq-server"), nil),
		// A second Tailoring of the workload that was never analyzed doesn't give the reason.
		tailoring("wrong.example.com/v1", "RabbitmqCluster", "mq", cluster, nil, func(tl *autoscalingv1alpha1.Tailoring) {
			tl.Name = "zz-mq"
			tl.Status = autoscalingv1alpha1.TailoringStatus{}
		}),
		tailoring("example.com/v1", "Gone", "old", cluster, through("Deployment", "", "old"), nil),
		tailoring("other.example.com/v1", "Rollout", "foreign", cluster, through("Deployment", "", "foreign"), nil),
	}
	h := NewHandler(readOnlyClient(t, objs...))
	h.SetTargetKinds(targetKinds(t, `
presets: {rabbitmq: {enabled: false}}
definitions:
- name: mine
  kinds:
  - {group: example.com, kind: App, resource: apps, versions: [v1], components: [{name: pods, podSpec: spec.template.spec}]}
`))

	for _, tt := range []struct {
		kind, name, err string
		// owner and pods are matched in the metrics.
		owner, pods string
	}{
		{kind: "CronJob", name: "report", owner: `kube_job_owner{cluster="east", namespace="apps", owner_kind="CronJob", owner_name="report"}`, pods: `^report-[0-9]{8,10}`},
		{kind: "Job", name: "migrate", owner: `kube_job_created{cluster="east", namespace="apps", job_name="migrate"}`, pods: `^migrate(-[0-9]{1,5})?-`},
		{kind: "ScaledJob", name: "worker", owner: `owner_kind="ScaledJob", owner_name="worker"`, pods: `^worker-`},
		{kind: "Rollout", name: "shop", owner: `kube_replicaset_owner{cluster="east", namespace="apps", owner_kind="Rollout", owner_name="shop"}`, pods: `^shop-`},
		{kind: "KafkaNodePool", name: "brokers", owner: `owner_kind="StrimziPodSet", owner_name="bus-brokers"`, pods: `^bus-brokers-(0|[1-9]`},
		{kind: "App", name: "mine", owner: `owner_kind="StatefulSet", owner_name=~"mine-a|mine-b"`, pods: `^(mine-a|mine-b)-(0|[1-9]`},
		{kind: "Kafka", name: "bus", err: "the pods of Kafka bus are not known to Tailoring kafka-bus-east: Kafka apps/bus has no Deployment"},
		{kind: "RabbitmqCluster", name: "mq", err: "the preset rabbitmq, which defines RabbitmqCluster.rabbitmq.com, is turned off"},
		{kind: "Gone", name: "old", err: "there is no target kind definition for Gone.example.com"},
		{kind: "Rollout", name: "foreign", err: `there is no kind Rollout in the API group "other.example.com"`},
		{kind: "RabbitmqCluster", name: "none", err: `unsupported workload kind "RabbitmqCluster"`},
		{kind: "CronJob", name: "none", err: "the pods of CronJob none are not known: no Tailoring targets it"},
		{kind: "CronJob", name: `report"} or up{a="`, err: "no Tailoring targets it"},
		{kind: `CronJob"} or up{a="`, name: "report", err: "unsupported workload kind"},
	} {
		for _, parameter := range []string{"name", "podNamePrefix"} {
			queries = nil
			params := url.Values{
				"namespace": {"apps"}, "kind": {tt.kind}, parameter: {tt.name}, "containerName": {"app"}, "cluster": {cluster},
				"resourceType": {"memory"}, "aggregation": {"max"}, "include": {"podCount"},
			}
			rec := httptest.NewRecorder()
			h.GetPrometheusMetrics(rec, httptest.NewRequest(http.MethodGet, "/api/v1/prometheus/metrics?"+params.Encode(), nil))
			var got struct {
				Error string
				Data  UsageSeriesResponse
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			if tt.err != "" {
				assert.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Contains(t, got.Error, tt.err)
				assert.Empty(t, queries)
				continue
			}
			require.Equal(t, http.StatusOK, rec.Code, got.Error)
			assert.Empty(t, got.Data.Points)
			assert.Contains(t, got.Data.Reason, "No memory samples of container app")
			require.Len(t, queries, 3)
			assert.Contains(t, queries[0], tt.owner)
			for _, q := range queries {
				assert.Equal(t, strings.Count(q, `namespace="`), strings.Count(q, `cluster="east", namespace="apps"`), q)
			}
			assert.Contains(t, queries[1], `pod=~"`+tt.pods)
		}
	}

	for kind, want := range map[string]string{"CronJob report": "", "Rollout shop": "5m0s"} {
		kind, name, _ := strings.Cut(kind, " ")
		got := getJSON[UsageSeriesResponse](t, h, "/api/v1/prometheus/metrics?namespace=apps&containerName=app&resourceType=cpu&aggregation=max&cluster=east&kind="+kind+"&name="+name)
		assert.Equal(t, want, got.RateWindow, kind)
	}

	for param, value := range map[string]string{
		"containerName": `app"} or up{a="`, "namespace": `apps"} or up{a="`, "cluster": `east"} or up{a="`, "window": "1h] or up[1h", "aggregation": "max(up) or sum", "resourceType": "up",
	} {
		queries = nil
		params := url.Values{"namespace": {"apps"}, "kind": {"CronJob"}, "podNamePrefix": {"report"}, "containerName": {"app"}, "cluster": {cluster}, "resourceType": {"cpu"}}
		params.Set(param, value)
		rec := httptest.NewRecorder()
		h.GetPrometheusMetrics(rec, httptest.NewRequest(http.MethodGet, "/api/v1/prometheus/metrics?"+params.Encode(), nil))
		assert.Equal(t, http.StatusBadRequest, rec.Code, param)
		assert.Empty(t, queries, param)
	}
}

// Two components of one resource are two workloads everywhere.
func TestComponents_AreApart(t *testing.T) {
	eo := kafkaTailoring("eo", "entity-operator", "bus-entity-operator", "topic-operator")
	cc := kafkaTailoring("cc", "cruise-control", "bus-cruise-control", "cruise-control")
	h := NewHandler(readOnlyClient(t, eo, cc))

	list := getJSON[[]TailoringSummary](t, h, "/api/v1/tailorings")
	require.Len(t, list, 2)
	components := map[string]string{}
	for _, s := range list {
		assert.Equal(t, "kafka.strimzi.io", s.TargetGroup)
		components[s.Name] = s.TargetComponent
	}
	assert.Equal(t, map[string]string{"eo": "entity-operator", "cc": "cruise-control"}, components)
}

func TestManagedWorkloads_ComponentsAreApart(t *testing.T) {
	eo := kafkaTailoring("eo", "entity-operator", "bus-entity-operator", "topic-operator")
	cc := kafkaTailoring("cc", "cruise-control", "bus-cruise-control", "cruise-control")
	targets, _ := managedWorkloads([]*autoscalingv1alpha1.Tailoring{eo, cc}, "")
	names := make([]string, 0, len(targets))
	for _, w := range targets {
		names = append(names, w.Name)
	}
	assert.ElementsMatch(t, []string{"bus-entity-operator", "bus-cruise-control"}, names, "each with its own usage")
}

func TestMCP_OtherKinds(t *testing.T) {
	withReason := func(reason, message string) func(*autoscalingv1alpha1.Tailoring) {
		return func(tl *autoscalingv1alpha1.Tailoring) {
			tl.Status.Conditions = []metav1.Condition{{
				Type: engine.ConditionTypeReady, Status: metav1.ConditionFalse, Reason: reason, Message: message, LastTransitionTime: metav1.Now(),
			}}
		}
	}
	objs := []client.Object{
		recAtelier(), recSecret(),
		recTailoring("east", "generated", withReason(engine.ReasonOwnerTargeted, "Tailoring apps/bus targets Kafka bus")),
		recTailoring("east", "overridden", withReason(engine.ReasonResourcesOverridden, "the memory limit is 6Gi in the RabbitmqCluster")),
		recTailoring("east", "pool", func(tl *autoscalingv1alpha1.Tailoring) {
			tl.Spec.Target.APIVersion, tl.Spec.Target.Kind, tl.Spec.Target.Component = "kafka.strimzi.io/v1", "Kafka", "cruise-control"
			observed(tl)
		}),
	}
	list := newRecEnv(t, objs...).connect(t).list(map[string]any{})
	got := map[string]MCPRecommendation{}
	for _, r := range list.Recommendations {
		got[r.Target.Name] = r
	}
	require.Len(t, got, 3)
	assert.Equal(t, skipOwnerTargeted, got["generated"].NotApplicableReason)
	assert.Contains(t, got["generated"].NotApplicableMessage, "Tailoring apps/bus targets Kafka bus")
	assert.Equal(t, skipOverridden, got["overridden"].NotApplicableReason)
	assert.Equal(t, "kafka.strimzi.io", got["pool"].Target.Group)
	assert.Equal(t, "cruise-control", got["pool"].Target.Component)
	assert.Empty(t, got["generated"].Target.Group)
}
