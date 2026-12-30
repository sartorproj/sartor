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

package service

import (
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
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
		q, err := s.ContainerQuery(t.Context(), ContainerRequest{
			Namespace: query.Get("namespace"), Kind: query.Get("kind"), Name: query.Get("name"),
			Component: query.Get("component"), Cluster: query.Get("cluster"),
			ContainerName: query.Get("containerName"), ResourceType: query.Get("resourceType"),
		}, time.Hour)
		if tt.err != "" {
			assert.ErrorContains(t, err, tt.err, tt.query)
			continue
		}
		require.NoError(t, err, tt.query)
		assert.Equal(t, metrics.Workload{Kind: "Deployment", Name: tt.want}, q.Workload, tt.query)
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
