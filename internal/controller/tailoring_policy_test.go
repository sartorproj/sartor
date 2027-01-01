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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// policyProm answers usage queries with one sample per container, and the
// node allocatable query with nodeMemory when it is set.
type policyProm struct {
	mu         sync.Mutex
	queries    []string
	cpu        map[string]float64
	memory     map[string]float64
	nodeMemory float64
	failPeak   bool
}

func (p *policyProm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if noHistory(w, r) {
		return
	}
	_ = r.ParseForm()
	q := r.Form.Get("query")
	p.mu.Lock()
	p.queries = append(p.queries, q)
	p.mu.Unlock()
	var samples []string
	add := func(labels string, v float64) {
		samples = append(samples, fmt.Sprintf(`{"metric":{%s},"value":[%d,"%g"]}`, labels, time.Now().Unix(), v))
	}
	switch {
	case strings.Contains(q, "kube_node_status_allocatable"):
		if p.nodeMemory > 0 {
			add("", p.nodeMemory)
		}
	case isPeakQuery(q):
		if p.failPeak {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		for c, v := range p.memory {
			add(fmt.Sprintf(`"container":%q`, c), v*0.9)
		}
	case strings.Contains(q, "memory"):
		for c, v := range p.memory {
			add(fmt.Sprintf(`"container":%q`, c), v)
		}
	case strings.Contains(q, "cpu"):
		for c, v := range p.cpu {
			add(fmt.Sprintf(`"container":%q`, c), v)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[%s]}}`, strings.Join(samples, ","))
}

// isPeakQuery matches the busiest-pod memory query of a percentile other
// than P95 and P99, which the usage queries cover.
func isPeakQuery(q string) bool {
	return strings.Contains(q, "memory") &&
		(strings.Contains(q, "quantile_over_time(0.9,") || strings.Contains(q, "quantile_over_time(0.8,"))
}

func (p *policyProm) askedPeak() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, q := range p.queries {
		if isPeakQuery(q) {
			return true
		}
	}
	return false
}

func (p *policyProm) asked(substr string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, q := range p.queries {
		if strings.Contains(q, substr) {
			return true
		}
	}
	return false
}

func container(name string, requests, limits corev1.ResourceList) corev1.Container {
	return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Requests: requests, Limits: limits}}
}

func res(cpu, memory string) corev1.ResourceList {
	l := corev1.ResourceList{}
	if cpu != "" {
		l[corev1.ResourceCPU] = resource.MustParse(cpu)
	}
	if memory != "" {
		l[corev1.ResourceMemory] = resource.MustParse(memory)
	}
	return l
}

func policyDeployment(pod corev1.PodSpec) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: wbAppNS},
		Spec:       appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: pod}},
	}
}

// policyAnalysis reconciles a paused Tailoring for the api Deployment and
// returns it after the analysis.
func policyAnalysis(t *testing.T, prom *policyProm, mutate func(*autoscalingv1alpha1.Atelier, *autoscalingv1alpha1.Tailoring),
	objs ...client.Object) *autoscalingv1alpha1.Tailoring {
	t.Helper()
	server := httptest.NewServer(prom)
	t.Cleanup(server.Close)
	tl := wbTailoring("150m")
	tl.Status = autoscalingv1alpha1.TailoringStatus{}
	tl.Spec.Paused = true
	atelier := wbAtelier(server.URL, wbControllerNS)
	if mutate != nil {
		mutate(atelier, tl)
	}
	f := newWBFixture(t, false, atelier, append([]client.Object{tl}, objs...)...)
	_, err := f.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tl)})
	require.NoError(t, err)
	got := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, f.client.Get(context.Background(), client.ObjectKeyFromObject(tl), got))
	require.NotNil(t, got.Status.LastAnalysis, got.Status.Conditions)
	require.NotNil(t, got.Status.LastAnalysis.Explanation)
	return got
}

func recommended(t *testing.T, tl *autoscalingv1alpha1.Tailoring, name string) autoscalingv1alpha1.ResourceRequirements {
	t.Helper()
	for _, c := range tl.Status.LastAnalysis.Containers {
		if c.Name == name {
			return c.Recommended
		}
	}
	t.Fatalf("no recommendation for %s", name)
	return autoscalingv1alpha1.ResourceRequirements{}
}

func explained(t *testing.T, tl *autoscalingv1alpha1.Tailoring, name string) autoscalingv1alpha1.ContainerExplanation {
	t.Helper()
	for _, c := range tl.Status.LastAnalysis.Explanation.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no explanation for %s", name)
	return autoscalingv1alpha1.ContainerExplanation{}
}

func guardOf(c autoscalingv1alpha1.ContainerExplanation, kind autoscalingv1alpha1.GuardKind, resName string) *autoscalingv1alpha1.AppliedGuard {
	for i := range c.Guards {
		if c.Guards[i].Guard == kind && c.Guards[i].Resource == resName {
			return &c.Guards[i]
		}
	}
	return nil
}

func joined(s []string) string { return strings.Join(s, "\n") }

// TestPolicy_DefaultLimits: without configuration the memory limit equals
// the request, no cpu limit is recommended, and the explanation says so.
func TestPolicy_DefaultLimits(t *testing.T) {
	prom := &policyProm{cpu: map[string]float64{"api": 0.15}, memory: map[string]float64{"api": 128 << 20}}
	tl := policyAnalysis(t, prom, nil, policyDeployment(corev1.PodSpec{Containers: []corev1.Container{
		container("api", res("100m", "128Mi"), res("500m", "256Mi")),
	}}))

	rec := recommended(t, tl, "api")
	require.NotNil(t, rec.Limits)
	assert.Nil(t, rec.Limits.CPU, "no-limit")
	assert.Equal(t, 0, rec.Limits.Memory.Cmp(*rec.Requests.Memory), "limit-equals-request: %s vs %s", rec.Limits.Memory, rec.Requests.Memory)

	p := tl.Status.LastAnalysis.Explanation.Policy
	require.NotNil(t, p)
	assert.Equal(t, autoscalingv1alpha1.MemoryLimitEqualsRequest, p.MemoryLimit)
	assert.Equal(t, autoscalingv1alpha1.CPUNoLimit, p.CPULimit)
	assert.Equal(t, int32(95), p.MemoryRequestPercentile)
	assert.Equal(t, "enabled", p.RuntimeMemoryCap)
	assert.Equal(t, "default", p.Source)
	assert.Nil(t, tl.Status.LastAnalysis.Explanation.LimitRange)

	c := explained(t, tl, "api")
	assert.NotNil(t, guardOf(c, autoscalingv1alpha1.GuardPeakPodMemory, "memory"))
	assert.Nil(t, guardOf(c, autoscalingv1alpha1.GuardAutoscaler, "cpu"), "no autoscaler, no autoscaler guard")
	assert.Nil(t, guardOf(c, autoscalingv1alpha1.GuardRuntimeMemoryCap, "memory"))
	assert.Empty(t, c.RuntimeMemoryCaps)
	assert.Nil(t, condition(tl, ConditionTypeRuntimeMemoryCap))
	assert.False(t, prom.asked("kube_node_status_allocatable"), "the node size is only read for runtime caps")
	assert.False(t, prom.askedPeak(), "P95 needs no extra query")
}

// TestPolicy_RuntimeCaps: each container's cap only raises its own limit;
// init containers are ignored.
func TestPolicy_RuntimeCaps(t *testing.T) {
	prom := &policyProm{
		cpu:        map[string]float64{"api": 0.15, "worker": 0.1},
		memory:     map[string]float64{"api": 128 << 20, "worker": 64 << 20},
		nodeMemory: 64 << 30,
	}
	api := container("api", res("100m", "128Mi"), res("", "256Mi"))
	api.Env = []corev1.EnvVar{{Name: "NODE_OPTIONS", Value: "--enable-source-maps --max-old-space-size=1024 --trace-warnings"}}
	worker := container("worker", res("100m", "64Mi"), nil)
	worker.Command = []string{"java", "-Xms256m", "-Xmx2g", "-jar", "/app/worker.jar"}
	migrate := container("migrate", nil, nil)
	migrate.Args = []string{"-Xmx16g"}
	tl := policyAnalysis(t, prom, nil, policyDeployment(corev1.PodSpec{
		InitContainers: []corev1.Container{migrate},
		Containers:     []corev1.Container{api, worker},
	}))

	apiRec, workerRec := recommended(t, tl, "api"), recommended(t, tl, "worker")
	assert.Equal(t, "1280Mi", apiRec.Limits.Memory.String(), "1024Mi heap plus 25%")
	assert.Equal(t, "1280Mi", apiRec.Requests.Memory.String(), "limit-equals-request: the request follows")
	assert.Equal(t, "2560Mi", workerRec.Limits.Memory.String(), "2Gi heap plus 25% (above the 128Mi minimum)")

	ac := explained(t, tl, "api")
	require.Len(t, ac.RuntimeMemoryCaps, 1)
	assert.Equal(t, "env NODE_OPTIONS", ac.RuntimeMemoryCaps[0].Source)
	assert.Equal(t, "1Gi", ac.RuntimeMemoryCaps[0].Cap.String())
	g := guardOf(ac, autoscalingv1alpha1.GuardRuntimeMemoryCap, "memory")
	require.NotNil(t, g)
	assert.True(t, g.Clamped)
	assert.Contains(t, joined(ac.Warnings), "--max-old-space-size")
	assert.Contains(t, joined(ac.Warnings), "together with")

	wc := explained(t, tl, "worker")
	require.Len(t, wc.RuntimeMemoryCaps, 1)
	assert.Equal(t, "2Gi", wc.RuntimeMemoryCaps[0].Cap.String())
	assert.NotContains(t, joined(wc.Warnings), "max-old-space-size", "the api cap stays on api")
	for _, c := range tl.Status.LastAnalysis.Explanation.Containers {
		for _, rc := range c.RuntimeMemoryCaps {
			assert.NotEqual(t, "16Gi", rc.Cap.String(), "init containers are not recommended for")
		}
	}

	cond := condition(tl, ConditionTypeRuntimeMemoryCap)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.True(t, prom.asked("kube_node_status_allocatable"))
}

// TestPolicy_RuntimeCapFromConfigMap: values the controller cannot read are
// reported, not guessed.
func TestPolicy_RuntimeCapFromConfigMap(t *testing.T) {
	prom := &policyProm{cpu: map[string]float64{"api": 0.15}, memory: map[string]float64{"api": 128 << 20}}
	api := container("api", res("100m", "128Mi"), nil)
	api.Env = []corev1.EnvVar{{Name: "NODE_OPTIONS", ValueFrom: &corev1.EnvVarSource{
		ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "example-app"}, Key: "node-options"},
	}}, {Name: "GOMEMLIMIT", Value: "lots"}}
	tl := policyAnalysis(t, prom, nil, policyDeployment(corev1.PodSpec{Containers: []corev1.Container{api}}))

	c := explained(t, tl, "api")
	assert.Empty(t, c.RuntimeMemoryCaps)
	assert.Contains(t, joined(c.Warnings), "NODE_OPTIONS")
	assert.Contains(t, joined(c.Warnings), "ConfigMap example-app")
	assert.Contains(t, joined(c.Warnings), "GOMEMLIMIT")
	assert.Nil(t, condition(tl, ConditionTypeRuntimeMemoryCap))
}

// TestPolicy_RuntimeCapLargerThanNode: a cap no node can hold keeps the
// limit, keeps the request on a node and says the cap must come down.
func TestPolicy_RuntimeCapLargerThanNode(t *testing.T) {
	prom := &policyProm{cpu: map[string]float64{"api": 0.15}, memory: map[string]float64{"api": 128 << 20}, nodeMemory: 4 << 30}
	api := container("api", res("100m", "128Mi"), nil)
	api.Args = []string{"-XX:+UseG1GC", "-Xmx8g"}
	tl := policyAnalysis(t, prom, nil, policyDeployment(corev1.PodSpec{Containers: []corev1.Container{api}}))

	rec := recommended(t, tl, "api")
	assert.Equal(t, "10Gi", rec.Limits.Memory.String())
	assert.LessOrEqual(t, rec.Requests.Memory.Cmp(resource.MustParse("4Gi")), 0, "request %s fits the node", rec.Requests.Memory)
	c := explained(t, tl, "api")
	require.NotNil(t, guardOf(c, autoscalingv1alpha1.GuardNodeAllocatable, "memory"))
	assert.Contains(t, joined(c.Warnings), "largest node")
}

// TestPolicy_LimitRange: the namespace's LimitRange bounds the result even
// when it contradicts the policy and the runtime cap.
func TestPolicy_LimitRange(t *testing.T) {
	prom := &policyProm{cpu: map[string]float64{"api": 0.15}, memory: map[string]float64{"api": 128 << 20}, nodeMemory: 64 << 30}
	api := container("api", res("100m", "128Mi"), nil)
	api.Env = []corev1.EnvVar{{Name: "NODE_OPTIONS", Value: "--max-old-space-size=2048"}}
	lr := &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "example-limits", Namespace: wbAppNS},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type:                 corev1.LimitTypeContainer,
			Max:                  res("2", "2Gi"),
			Min:                  res("50m", ""),
			MaxLimitRequestRatio: res("4", ""),
		}}},
	}
	tl := policyAnalysis(t, prom, nil, lr, policyDeployment(corev1.PodSpec{Containers: []corev1.Container{api}}))

	rec := recommended(t, tl, "api")
	assert.Equal(t, "2Gi", rec.Limits.Memory.String(), "the LimitRange maximum wins over the 2560Mi the heap needs")
	assert.Equal(t, "2Gi", rec.Requests.Memory.String())
	require.NotNil(t, rec.Limits.CPU, "maxLimitRequestRatio for cpu requires a cpu limit despite no-limit")
	assert.LessOrEqual(t, rec.Limits.CPU.Cmp(resource.MustParse("2")), 0)
	assert.GreaterOrEqual(t, rec.Limits.CPU.Cmp(*rec.Requests.CPU), 0)

	ex := tl.Status.LastAnalysis.Explanation
	require.NotNil(t, ex.LimitRange)
	assert.Equal(t, []string{"example-limits"}, ex.LimitRange.Names)
	c := explained(t, tl, "api")
	require.NotNil(t, guardOf(c, autoscalingv1alpha1.GuardLimitRange, "memory"))
	require.NotNil(t, guardOf(c, autoscalingv1alpha1.GuardLimitRange, "cpu"))
	assert.Contains(t, joined(c.Warnings), "LimitRange")
	assert.Contains(t, joined(c.Warnings), "--max-old-space-size")
}

// TestPolicy_Override: the Tailoring overrides single fields of the
// Atelier policy.
func TestPolicy_Override(t *testing.T) {
	prom := &policyProm{cpu: map[string]float64{"api": 0.15}, memory: map[string]float64{"api": 128 << 20}}
	tl := policyAnalysis(t, prom, func(a *autoscalingv1alpha1.Atelier, tl *autoscalingv1alpha1.Tailoring) {
		a.Spec.RecommendationPolicy = &autoscalingv1alpha1.RecommendationPolicy{
			Limits: &autoscalingv1alpha1.LimitPolicy{Memory: autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom},
		}
		ratio := resource.MustParse("3")
		tl.Spec.RecommendationPolicy = &autoscalingv1alpha1.RecommendationPolicy{
			Limits:                  &autoscalingv1alpha1.LimitPolicy{CPU: autoscalingv1alpha1.CPULimitRatio, CPULimitRatio: &ratio},
			MemoryRequestPercentile: ptrTo(int32(90)),
		}
	}, policyDeployment(corev1.PodSpec{Containers: []corev1.Container{container("api", res("100m", "128Mi"), nil)}}))

	p := tl.Status.LastAnalysis.Explanation.Policy
	assert.Equal(t, autoscalingv1alpha1.MemoryLimitRequestPlusHeadroom, p.MemoryLimit)
	assert.Equal(t, autoscalingv1alpha1.CPULimitRatio, p.CPULimit)
	assert.Equal(t, "3", p.CPULimitRatio)
	assert.Equal(t, int32(90), p.MemoryRequestPercentile)
	assert.Equal(t, "Atelier+Tailoring", p.Source)
	rec := recommended(t, tl, "api")
	require.NotNil(t, rec.Limits.CPU)
	assert.Equal(t, rec.Requests.CPU.MilliValue()*3, rec.Limits.CPU.MilliValue())
	assert.Equal(t, 1, rec.Limits.Memory.Cmp(*rec.Requests.Memory), "request-plus-headroom")
	assert.True(t, prom.askedPeak(), "P90 of the busiest pod is queried")
}

// TestPolicy_PeakPercentileFallback: when the busiest-pod query fails the
// memory request falls back to P95 and says so.
func TestPolicy_PeakPercentileFallback(t *testing.T) {
	prom := &policyProm{cpu: map[string]float64{"api": 0.15}, memory: map[string]float64{"api": 128 << 20}, failPeak: true}
	tl := policyAnalysis(t, prom, func(_ *autoscalingv1alpha1.Atelier, tl *autoscalingv1alpha1.Tailoring) {
		tl.Spec.RecommendationPolicy = &autoscalingv1alpha1.RecommendationPolicy{MemoryRequestPercentile: ptrTo(int32(80))}
	}, policyDeployment(corev1.PodSpec{Containers: []corev1.Container{container("api", res("100m", "128Mi"), nil)}}))

	c := explained(t, tl, "api")
	assert.Contains(t, joined(c.Warnings), "P80 memory of the busiest pod could not be read")
	assert.NotNil(t, tl.Status.LastAnalysis.Containers[0].Recommended.Requests.Memory)
}

// TestPolicy_Autoscalers: only an HPA that targets the workload counts.
func TestPolicy_Autoscalers(t *testing.T) {
	hpa := func(name, target string) *autoscalingv2.HorizontalPodAutoscaler {
		return &autoscalingv2.HorizontalPodAutoscaler{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: wbAppNS},
			Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: target},
				MinReplicas:    ptrTo(int32(2)), MaxReplicas: 10,
				Metrics: []autoscalingv2.MetricSpec{{
					Type: autoscalingv2.ResourceMetricSourceType,
					Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{
						Type: autoscalingv2.UtilizationMetricType, AverageUtilization: ptrTo(int32(60)),
					}},
				}},
			},
		}
	}
	deploy := func() *appsv1.Deployment {
		return policyDeployment(corev1.PodSpec{Containers: []corev1.Container{container("api", res("100m", "128Mi"), nil)}})
	}
	prom := func() *policyProm {
		return &policyProm{cpu: map[string]float64{"api": 0.15}, memory: map[string]float64{"api": 128 << 20}}
	}

	t.Run("HPA for another workload", func(t *testing.T) {
		tl := policyAnalysis(t, prom(), nil, deploy(), hpa("example-app", "example-other"))
		c := explained(t, tl, "api")
		assert.Nil(t, guardOf(c, autoscalingv1alpha1.GuardAutoscaler, "cpu"))
	})
	t.Run("HPA for this workload", func(t *testing.T) {
		tl := policyAnalysis(t, prom(), nil, deploy(), hpa("api", "api"))
		c := explained(t, tl, "api")
		g := guardOf(c, autoscalingv1alpha1.GuardAutoscaler, "cpu")
		require.NotNil(t, g)
		assert.Contains(t, g.Message, "HorizontalPodAutoscaler/api")
		assert.Nil(t, guardOf(c, autoscalingv1alpha1.GuardAutoscaler, "memory"), "the HPA does not scale on memory")
	})
}
