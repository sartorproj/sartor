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

package integrationenv

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

const (
	appsNamespace  = "example-apps"
	storyNamespace = "example-story"
	mebibyte       = 1 << 20
	// stepTimeout covers the 5 minute steps of the queries: what happened now
	// is visible from the next full step on.
	stepTimeout = 8 * time.Minute
)

// sources returns Sartor's clients of the two real backends, which got the
// same metrics from the same targets.
func sources(t *testing.T, c client.Client) map[string]metrics.Source {
	t.Helper()
	prom, err := prometheus.NewClient(prometheus.Config{URL: nodePort(t, c, 30090), ClusterLabel: "cluster"})
	require.NoError(t, err)
	click, err := clickhouse.NewClient(clickhouse.Config{
		URL: nodePort(t, c, 30123), Username: "sartor", Password: credential(t, c, "clickhouse-password"),
		Preset: clickhouse.PresetPrometheusNames, ClusterAttribute: "cluster",
	})
	require.NoError(t, err)
	return map[string]metrics.Source{"Prometheus": prom, "ClickHouse": click}
}

// TestMetricsSources reads a workload with steady usage from both backends.
func TestMetricsSources(t *testing.T) {
	c := cluster(t)
	w := metrics.Workload{Kind: metrics.KindDeployment, Name: "example-api", Cluster: testCluster}
	for name, source := range sources(t, c) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, source.CheckConnection(t.Context()))

			eventually(t, "the state is known", 2*time.Minute, func(ctx context.Context) error {
				state, err := source.GetWorkloadState(ctx, appsNamespace, w)
				if err != nil {
					return err
				}
				if !state.Exists || state.Pods != 2 || state.Replicas == nil || *state.Replicas != 2 {
					return fmt.Errorf("unexpected state %+v", state)
				}
				api := state.Containers["api"]
				if api.Requests.Memory == nil || api.Requests.Memory.Cmp(resource.MustParse("96Mi")) != 0 {
					return fmt.Errorf("unexpected resources %+v", api)
				}
				return nil
			})
			nodeMemory, err := source.GetLargestNodeMemory(t.Context(), testCluster)
			require.NoError(t, err)
			require.NotNil(t, nodeMemory)
			assert.Positive(t, nodeMemory.Value())

			eventually(t, "usage is known", stepTimeout, func(ctx context.Context) error {
				usage, err := source.GetContainerMetrics(ctx, appsNamespace, w, time.Hour)
				if err != nil {
					return err
				}
				if len(usage) != 1 || usage[0].ContainerName != "api" || usage[0].P99Memory == nil {
					return fmt.Errorf("unexpected usage %+v", usage)
				}
				// The container holds 40 MiB.
				if used := usage[0].P99Memory.Value() / mebibyte; used < 40 || used > 60 {
					return fmt.Errorf("it uses %d MiB", used)
				}
				return nil
			})

			other := w
			other.Cluster = "other-cluster"
			state, err := source.GetWorkloadState(t.Context(), appsNamespace, other)
			require.NoError(t, err)
			assert.False(t, state.Exists, "the same workload of another cluster")
		})
	}
	t.Run("ClickHouse with a wrong password", func(t *testing.T) {
		const wrong = "a-wrong-password"
		click, err := clickhouse.NewClient(clickhouse.Config{URL: nodePort(t, c, 30123), Username: "sartor", Password: wrong})
		require.NoError(t, err)
		err = click.CheckConnection(t.Context())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), wrong)
	})
}

// TestAlertStory follows a bad rollout through the real tools: the container
// is OOM-killed, Prometheus fires, Alertmanager delivers although the receiver
// is down at first, and both metrics backends know about the kill and the
// rollout before it. After the fix, the alert is resolved.
func TestAlertStory(t *testing.T) {
	c := cluster(t)
	r := &receiver{token: credential(t, c, "alertmanager-token"), failures: 1}
	serve(t, "POST /api/v2/alert-receivers/alertmanager", r)

	require.NoError(t, client.IgnoreAlreadyExists(c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: storyNamespace}})))
	name := "example-worker"
	require.NoError(t, deploy(t.Context(), c, name, 8, "64Mi"))
	key := client.ObjectKey{Namespace: storyNamespace, Name: name}
	t.Cleanup(func() {
		_ = c.Delete(context.Background(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: storyNamespace, Name: name}})
	})
	rolledOut(t, c, key)

	changed := time.Now().Truncate(time.Second)
	require.NoError(t, deploy(t.Context(), c, name, 48, "24Mi"))
	var fired delivery
	eventually(t, "the alert arrived", 3*time.Minute, func(context.Context) (err error) {
		fired, err = r.last("firing", storyNamespace)
		return err
	})
	assert.Equal(t, 1, r.refused, "Alertmanager tries again after 503")
	assert.Equal(t, "4", fired.Version)
	assert.NotEmpty(t, fired.GroupKey)
	alert := fired.Alerts[0]
	assert.Equal(t, "firing", alert.Status)
	assert.NotEmpty(t, alert.Fingerprint)
	assert.True(t, alert.StartsAt.After(changed), "the alert started after the change")
	assert.Contains(t, alert.Labels["pod"], name)
	delete(alert.Labels, "pod")
	assert.Equal(t, map[string]string{
		"alertname": "ContainerOutOfMemory", "severity": "critical", "cluster": testCluster, "namespace": storyNamespace, "container": "worker",
	}, alert.Labels)

	t.Run("evidence", func(t *testing.T) {
		w := metrics.Workload{Kind: metrics.KindDeployment, Name: name, Cluster: testCluster}
		for backend, source := range sources(t, c) {
			t.Run(backend, func(t *testing.T) {
				t.Parallel()
				eventually(t, "the kill is known", stepTimeout, func(ctx context.Context) error {
					signals, err := source.(metrics.SafetySignalReader).GetSafetySignals(ctx, storyNamespace, w, time.Hour)
					if err != nil {
						return err
					}
					s := signals["worker"]
					if s.OOMKills == nil || *s.OOMKills < 1 || s.Restarts == nil || *s.Restarts < 1 {
						return fmt.Errorf("unexpected signals %+v", s)
					}
					if s.OOMKillMemory == nil || math.Abs(*s.OOMKillMemory-24*mebibyte) > 1 {
						return fmt.Errorf("unexpected memory at the kill %+v", s)
					}
					return nil
				})
				window, err := source.(metrics.WindowSignalReader).GetWindowSignals(t.Context(), storyNamespace, w, time.Hour, 0)
				require.NoError(t, err)
				require.NotNil(t, window.LastRollout)
				assert.False(t, window.LastRollout.Before(changed), "the bad version was created at %s, not before %s", window.LastRollout, changed)
				assert.True(t, window.LastRollout.Before(alert.StartsAt), "the rollout came before the alert")
			})
		}
	})

	require.NoError(t, deploy(t.Context(), c, name, 8, "64Mi"))
	rolledOut(t, c, key)
	eventually(t, "the alert was resolved", 3*time.Minute, func(context.Context) error {
		resolved, err := r.last("resolved", storyNamespace)
		if err == nil {
			assert.Equal(t, fired.GroupKey, resolved.GroupKey)
			assert.Equal(t, alert.Fingerprint, resolved.Alerts[0].Fingerprint)
			assert.True(t, resolved.Alerts[0].EndsAt.After(alert.StartsAt))
		}
		return err
	})
}

// deploy creates or changes a Deployment whose container takes megabytes of
// memory again and again.
func deploy(ctx context.Context, c client.Client, name string, megabytes int, limit string) error {
	var base appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: appsNamespace, Name: "example-api"}, &base); err != nil {
		return err
	}
	labels := map[string]string{"app": name}
	memory := corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(limit)}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: storyNamespace, Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: new(int64),
					Containers: []corev1.Container{{
						Name:      "worker",
						Image:     base.Spec.Template.Spec.Containers[0].Image,
						Command:   []string{"sh", "-c", fmt.Sprintf("while dd if=/dev/zero of=/dev/null bs=%dM count=1; do sleep 2; done; exit 1", megabytes)},
						Resources: corev1.ResourceRequirements{Requests: memory, Limits: memory},
					}},
				},
			},
		},
	}
	err := c.Create(ctx, d)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	var current appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKeyFromObject(d), &current); err != nil {
		return err
	}
	current.Spec.Template = d.Spec.Template
	return c.Update(ctx, &current)
}
