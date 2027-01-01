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
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// The target of an HPA becomes a fixed value, and the CPU request in Git is higher at once or later.
func TestReconcile_TargetOfHigherGitRequest(t *testing.T) {
	for name, atOnce := range map[string]bool{"at once": true, "later": false} {
		t.Run(name, func(t *testing.T) {
			backend := goldenBackend(func(b *metricsBackend, _ *workloadSnapshot) {
				b.signals = signalSamples(map[string]float64{"p50": 0.15, "max": 0.2, "total_median": 0.45},
					map[string]float64{"p50": 280 * mi, "max": 310 * mi, "total_median": 850 * mi}, map[string]float64{"min": 2, "p50": 3, "max": 6})
			})
			server := httptest.NewServer(backend)
			defer server.Close()
			scaler := &autoscalingv2.HorizontalPodAutoscaler{
				ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: wbAppNS},
				Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
					ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "api"},
					MinReplicas:    ptrTo(int32(2)), MaxReplicas: 10,
					Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
						Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptrTo(int32(80))}}}},
				},
				Status: autoscalingv2.HorizontalPodAutoscalerStatus{CurrentMetrics: []autoscalingv2.MetricStatus{{
					Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricStatus{
						Name: corev1.ResourceCPU, Current: autoscalingv2.MetricValueStatus{AverageUtilization: ptrTo(int32(50)), AverageValue: q("125m")}},
				}}},
			}
			tl := wbTailoring("150m")
			tl.Status = autoscalingv1alpha1.TailoringStatus{}
			tl.Spec.Autoscaling = &autoscalingv1alpha1.AutoscalingPolicy{UtilizationTargets: autoscalingv1alpha1.UtilizationTargetsConvert}
			tl.Spec.WriteBack.Autoscaler = &autoscalingv1alpha1.AutoscalerWriteBack{Path: scalerFile}
			atelier := wbAtelier(server.URL, wbControllerNS)
			atelier.Spec.PRSettings.MinChangePercent = ptrTo(int32(10))
			f := newWBFixture(t, true, atelier, tl, scaler,
				policyDeployment(corev1.PodSpec{Containers: []corev1.Container{container("app", res("250m", "512Mi"), res("1", "1Gi"))}}))
			f.git.SetFile("main", scalerFile, scalerManifest)
			now := goldenNow
			f.reconciler.now = func() time.Time { return now }
			f.reconciler.jitter = func(*autoscalingv1alpha1.Tailoring) float64 { return 0 }
			main, _ := f.git.File("main", wbValuesPath)
			raise := func() {
				f.git.SetFile("main", wbValuesPath, strings.NewReplacer("cpu: 100m", "cpu: 2").Replace(main))
			}
			next := func() (values, hpa, body string, converted bool) {
				_, err := f.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tl)})
				require.NoError(t, err)
				got := &autoscalingv1alpha1.Tailoring{}
				require.NoError(t, f.client.Get(context.Background(), client.ObjectKeyFromObject(tl), got))
				values, _ = f.git.File(got.Status.BranchName, wbValuesPath)
				hpa, _ = f.git.File(got.Status.BranchName, scalerFile)
				now = now.Add(7 * time.Hour)
				require.NotEmpty(t, got.Status.Changes)
				c := got.Status.Changes[0].Autoscaling
				return values, hpa, f.git.Body(got.Status.PRNumber), c != nil && len(c.Targets) > 0
			}
			if atOnce {
				raise()
			} else {
				_, hpa, _, converted := next()
				require.Contains(t, hpa, "averageValue: 200m")
				require.True(t, converted)
				raise()
			}
			commits := 0
			for i := range 3 {
				values, hpa, body, converted := next()
				assert.Contains(t, values, "cpu: 2 ")
				assert.Contains(t, hpa, "averageUtilization: 80")
				assert.NotContains(t, hpa, "averageValue")
				assert.NotContains(t, body, "### Scaling targets")
				assert.False(t, converted, "the record still has the target")
				if i > 0 {
					assert.Equal(t, commits, f.git.Commits())
				}
				commits = f.git.Commits()
			}
		})
	}
}
