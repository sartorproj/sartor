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
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/controller"
	"github.com/sartorproj/sartor/internal/metrics"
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
	h := &Handler{client: readOnlyClient(t,
		kafkaTailoring("eo", "entity-operator", "bus-entity-operator", "topic-operator"),
		kafkaTailoring("cc", "cruise-control", "bus-cruise-control", "cruise-control"),
		kafkaTailoring("same-1", "one", "bus-one", "shared"), kafkaTailoring("same-2", "two", "bus-two", "shared"), retargeted,
	)}
	const base = "namespace=apps&kind=Kafka&name=bus&containerName="
	for _, tt := range []struct{ query, want, err string }{
		{base + "topic-operator", "bus-entity-operator", ""},
		{base + "cruise-control", "bus-cruise-control", ""},
		{base + "shared", "", "several components of Kafka bus have this container: set component"},
		{base + "shared&component=two", "bus-two", ""},
		{base + "shared&component=three", "", "no analyzed Tailoring targets this container of bus"},
		{base + "nothing", "", "no analyzed Tailoring"},
		{base + "topic-operator&cluster=east", "", "no analyzed Tailoring"},
		{"namespace=other&kind=Kafka&name=bus&containerName=topic-operator", "", "no analyzed Tailoring"},
		{"namespace=apps&kind=Kafka&name=other&containerName=cruise-control", "", "no analyzed Tailoring"},
		{"namespace=apps&kind=Kafka&containerName=x", "", "name"},
		{"namespace=apps&kind=Deployment&name=web&containerName=app", "web", ""},
		{"namespace=apps&name=web&containerName=app", "web", ""},
	} {
		query, err := url.ParseQuery(tt.query + "&resourceType=cpu")
		require.NoError(t, err)
		q, err := h.containerQuery(t.Context(), query, time.Hour)
		if tt.err != "" {
			assert.ErrorContains(t, err, tt.err, tt.query)
			continue
		}
		require.NoError(t, err, tt.query)
		assert.Equal(t, metrics.Workload{Kind: "Deployment", Name: tt.want}, q.workload, tt.query)
	}
}

// Two components of one resource are two workloads everywhere.
func TestComponents_AreApart(t *testing.T) {
	eo := kafkaTailoring("eo", "entity-operator", "bus-entity-operator", "topic-operator")
	cc := kafkaTailoring("cc", "cruise-control", "bus-cruise-control", "cruise-control")
	h := &Handler{client: readOnlyClient(t, eo, cc)}

	list := getJSON[[]TailoringSummary](t, h, "/api/v1/tailorings")
	require.Len(t, list, 2)
	components := map[string]string{}
	for _, s := range list {
		assert.Equal(t, "kafka.strimzi.io", s.TargetGroup)
		components[s.Name] = s.TargetComponent
	}
	assert.Equal(t, map[string]string{"eo": "entity-operator", "cc": "cruise-control"}, components)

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
				Type: controller.ConditionTypeReady, Status: metav1.ConditionFalse, Reason: reason, Message: message, LastTransitionTime: metav1.Now(),
			}}
		}
	}
	objs := []client.Object{
		recAtelier(), recSecret(),
		recTailoring("east", "generated", withReason(controller.ReasonOwnerTargeted, "Tailoring apps/bus targets Kafka bus")),
		recTailoring("east", "overridden", withReason(controller.ReasonResourcesOverridden, "the memory limit is 6Gi in the RabbitmqCluster")),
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
