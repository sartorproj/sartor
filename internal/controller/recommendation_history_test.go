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

package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// TestEnvtest_RecommendationHistory runs analyses over three days against an
// API server with the generated CRD, which drops fields it does not know, and
// checks what is persisted.
func TestEnvtest_RecommendationHistory(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; envtest binaries unavailable")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)

	ctx := context.Background()
	server := replicaPrometheus(t, "3")
	require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "example"}}))
	objs := reconcileFixtures(server.URL)
	atelier := objs[0].(*autoscalingv1alpha1.Atelier)
	atelier.Spec.GitProvider = autoscalingv1alpha1.GitProviderConfig{
		Type:      autoscalingv1alpha1.GitProviderGitHub,
		SecretRef: corev1.SecretReference{Name: "git", Namespace: "sartor"},
	}
	for _, obj := range objs {
		require.NoError(t, c.Create(ctx, obj))
	}

	var now time.Time
	r := &TailoringReconciler{
		Client: c, Scheme: c.Scheme(), AnalysisInterval: 6 * time.Hour,
		now:    func() time.Time { return now },
		jitter: func(*autoscalingv1alpha1.Tailoring) float64 { return 0 },
	}
	key := types.NamespacedName{Namespace: "example", Name: "web"}
	analyzeAt := func(at time.Time) *autoscalingv1alpha1.Tailoring {
		t.Helper()
		now = at
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
		tl := &autoscalingv1alpha1.Tailoring{}
		require.NoError(t, c.Get(ctx, key, tl))
		return tl
	}

	// Start after the real creation time: first analyses are scheduled from it.
	day1 := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1).Add(6 * time.Hour)
	first := analyzeAt(day1).Status
	require.Len(t, first.RecommendationHistory, 1)
	p := first.RecommendationHistory[0]
	assert.True(t, p.Time.Time.Equal(day1))
	assert.Equal(t, ptr.To[int32](3), p.Replicas)
	requests := first.LastAnalysis.Containers[0].Recommended.Requests
	assert.Equal(t, ptr.To(requests.CPU.MilliValue()), p.CPURequestMilli)
	require.NotNil(t, p.MemoryRequestMiB)

	sameDay := analyzeAt(day1.Add(7 * time.Hour)).Status.RecommendationHistory
	require.Len(t, sameDay, 1)
	assert.True(t, sameDay[0].Time.Time.Equal(day1.Add(7*time.Hour)))

	nextDay := analyzeAt(day1.AddDate(0, 0, 1)).Status.RecommendationHistory
	require.Len(t, nextDay, 2)
	assert.Equal(t, sameDay[0], nextDay[0])

	server.Close()
	failed := analyzeAt(day1.AddDate(0, 0, 2)).Status
	assert.Equal(t, int32(1), failed.ConsecutiveFailures)
	assert.Equal(t, nextDay, failed.RecommendationHistory, "a failed analysis neither adds nor drops a point")
}
