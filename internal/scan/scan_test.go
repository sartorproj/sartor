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

package scan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
	"github.com/sartorproj/sartor/internal/pricing"
)

var testNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func podTemplate(cpu, memory string) corev1.PodTemplateSpec {
	c := corev1.Container{Name: "app"}
	if cpu != "" {
		c.Resources.Requests = corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory),
		}
	}
	return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{c}}}
}

func deployment(ns, name string, replicas int32, cpu, memory string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas, Template: podTemplate(cpu, memory)},
	}
}

func usage(cpu, memory string) []metricsapi.ContainerMetrics {
	c, m := resource.MustParse(cpu), resource.MustParse(memory)
	return []metricsapi.ContainerMetrics{{ContainerName: "app", P95CPU: &c, P99CPU: &c, P95Memory: &m, P99Memory: &m}}
}

// testSource returns usage by workload name, no metrics for unknown ones.
func testSource(byName map[string][]metricsapi.ContainerMetrics) *metricstest.Source {
	return &metricstest.Source{
		GetContainerMetricsFunc: func(_ context.Context, _ string, w metricsapi.Workload, _ time.Duration) ([]metricsapi.ContainerMetrics, error) {
			if w.Name == "broken" {
				return nil, errors.New("query failed")
			}
			return slices.Clone(byName[w.Name]), nil
		},
	}
}

func testPrices() pricing.Prices {
	var p pricing.Prices
	p.Fill(pricing.UnitPrice{
		CPUPerCoreHour: 0.04, MemoryPerGiBHour: 0.005, Source: pricing.SourceStatic,
		Provider: "aws", Region: "us-east-1", Currency: "USD", AsOf: "2026-12-01",
	})
	return p
}

func testObjects() []client.Object {
	return []client.Object{
		deployment("apps", "example-api", 3, "2", "4Gi"),
		deployment("apps", "example-idle", 0, "1", "1Gi"),
		deployment("apps", "example-new", 1, "1", "1Gi"),
		deployment("other", "example-small", 2, "100m", "128Mi"),
		deployment("other", "example-unset", 1, "", ""),
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "example-db"},
			Spec: appsv1.StatefulSetSpec{Template: podTemplate("1", "1Gi")}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "example-agent"},
			Spec:   appsv1.DaemonSetSpec{Template: podTemplate("1", "1Gi")},
			Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 5}},
	}
}

func testUsage() map[string][]metricsapi.ContainerMetrics {
	return map[string][]metricsapi.ContainerMetrics{
		"example-api":   usage("200m", "512Mi"),
		"example-idle":  usage("200m", "512Mi"),
		"example-small": usage("1", "1Gi"),
		"example-unset": usage("100m", "128Mi"),
		"example-db":    usage("300m", "300Mi"),
		"example-agent": usage("100m", "100Mi"),
	}
}

func byName(r *Report) map[string]Workload {
	out := map[string]Workload{}
	for _, w := range r.Workloads {
		out[w.Name] = w
	}
	return out
}

func TestRun(t *testing.T) {
	var lists atomic.Int32
	c := fake.NewClientBuilder().WithObjects(testObjects()...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("a scan must not get single objects")
		},
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			lists.Add(1)
			return c.List(ctx, l, opts...)
		},
	}).Build()

	r, err := Run(context.Background(), c, testSource(testUsage()), testPrices(), Options{Cluster: "example-cluster", Now: func() time.Time { return testNow }})
	require.NoError(t, err)

	assert.LessOrEqual(t, lists.Load(), int32(8), "one request per kind")
	assert.Equal(t, SchemaVersion, r.SchemaVersion)
	assert.Equal(t, testNow, r.GeneratedAt)
	assert.Equal(t, "168h", r.Window)
	assert.False(t, r.Partial)
	assert.Equal(t, 7, r.Totals.Workloads)
	assert.Equal(t, 5, r.Totals.Analyzed)
	assert.Equal(t, []Skipped{
		{Namespace: "apps", Kind: "Deployment", Name: "example-idle", Reason: SkippedScaledToZero},
		{Namespace: "apps", Kind: "Deployment", Name: "example-new", Reason: SkippedNoMetrics},
	}, r.Skipped)

	got := byName(r)
	assert.Equal(t, int32(1), got["example-db"].Replicas, "the default of spec.replicas")
	assert.Equal(t, int32(5), got["example-agent"].Replicas)
	assert.Equal(t, autoscalingv1alpha1.ProvisioningOver, got["example-api"].Provisioning)
	assert.Positive(t, got["example-api"].Cost.NetPerMonth)
	assert.Equal(t, autoscalingv1alpha1.ProvisioningUnder, got["example-small"].Provisioning)
	assert.Negative(t, got["example-small"].Cost.NetPerMonth)
	assert.Equal(t, autoscalingv1alpha1.ProvisioningUnknown, got["example-unset"].Provisioning)
	assert.Zero(t, got["example-unset"].Cost.NetPerMonth)
	assert.Contains(t, got["example-unset"].Notes[0], "has no CPU and memory request")

	var sum, cpu float64
	for i, w := range r.Workloads {
		sum += w.Cost.NetPerMonth
		cpu += w.CPUCores
		if i > 0 {
			assert.GreaterOrEqual(t, r.Workloads[i-1].Cost.NetPerHour, w.Cost.NetPerHour, "sorted by saving")
		}
	}
	assert.InDelta(t, sum, r.Totals.Cost.NetPerMonth, 1e-6)
	assert.InDelta(t, cpu, r.Totals.CPUCores, 1e-9)
	assert.Positive(t, r.Totals.Cost.IncreasePerMonth)
	assert.InDelta(t, 6+1+5+0.2, r.Totals.RequestedCPUCores, 1e-9)
}

func TestRun_Namespaces(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(testObjects()...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			var o client.ListOptions
			o.ApplyOptions(opts)
			if o.Namespace != "other" {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "", nil)
			}
			return c.List(ctx, l, opts...)
		},
	}).Build()
	r, err := Run(context.Background(), c, testSource(testUsage()), pricing.Prices{}, Options{Namespaces: []string{"other", "other"}})
	require.NoError(t, err)
	assert.Equal(t, 2, r.Totals.Workloads)
	assert.Nil(t, r.Totals.Cost)
	assert.Nil(t, r.Workloads[0].Cost)

	_, err = Run(context.Background(), c, testSource(nil), pricing.Prices{}, Options{})
	assert.True(t, apierrors.IsForbidden(err), "%v", err)
}

func TestRun_OptionalKindsForbidden(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(testObjects()...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if _, ok := l.(*autoscalingv2.HorizontalPodAutoscalerList); ok {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "horizontalpodautoscalers"}, "", nil)
			}
			return c.List(ctx, l, opts...)
		},
	}).Build()
	r, err := Run(context.Background(), c, testSource(testUsage()), testPrices(), Options{})
	require.NoError(t, err)
	require.Len(t, r.Warnings, 1)
	assert.Contains(t, r.Warnings[0], "HorizontalPodAutoscalers could not be read")
	assert.Equal(t, 5, r.Totals.Analyzed)
}

func TestRun_DetectsAutoscalers(t *testing.T) {
	target := int32(70)
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "example-api"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "example-api"},
			MaxReplicas:    5,
			Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
				Name:   corev1.ResourceCPU,
				Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: &target},
			}}},
		},
	}
	src := testSource(testUsage())
	c := fake.NewClientBuilder().WithObjects(append(testObjects(), hpa)...).Build()
	_, err := Run(context.Background(), c, src, testPrices(), Options{})
	require.NoError(t, err)
	var names []string
	for _, call := range src.Calls() {
		if call.Method == "GetScalingSignals" {
			names = append(names, call.Namespace+"/"+call.Workload.Name)
		}
	}
	assert.Equal(t, []string{"apps/example-api"}, names)
}

func TestRun_QueryFailure(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(deployment("apps", "broken", 1, "1", "1Gi"), deployment("apps", "example-api", 1, "1", "1Gi")).Build()
	r, err := Run(context.Background(), c, testSource(testUsage()), testPrices(), Options{})
	require.NoError(t, err)
	assert.True(t, r.Partial)
	assert.Equal(t, 1, r.Totals.Analyzed)
	require.Len(t, r.Skipped, 1)
	assert.Equal(t, SkippedFailed, r.Skipped[0].Reason)
	assert.Contains(t, r.Skipped[0].Message, "query failed")
}

// TestRun_Deadline checks that a scan returns at the deadline with the largest
// workloads, and never more queries at a time than allowed.
func TestRun_Deadline(t *testing.T) {
	const total, concurrency, finish = 40, 4, 12
	b := fake.NewClientBuilder()
	for i := range total {
		b.WithObjects(deployment("apps", fmt.Sprintf("example-%02d", i), 1, fmt.Sprint(i+1), "1Gi"))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var running, calls atomic.Int32
	src := &metricstest.Source{GetContainerMetricsFunc: func(ctx context.Context, _ string, _ metricsapi.Workload, _ time.Duration) ([]metricsapi.ContainerMetrics, error) {
		assert.LessOrEqual(t, running.Add(1), int32(concurrency))
		defer running.Add(-1)
		if calls.Add(1) > finish {
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		time.Sleep(time.Millisecond)
		return usage("100m", "100Mi"), nil
	}}
	r, err := Run(ctx, b.Build(), src, testPrices(), Options{Concurrency: concurrency})
	require.NoError(t, err)
	assert.True(t, r.Partial)
	assert.Equal(t, total, r.Totals.Workloads)
	assert.Equal(t, total, r.Totals.Analyzed+len(r.Skipped))
	assert.LessOrEqual(t, r.Totals.Analyzed, finish)
	assert.GreaterOrEqual(t, r.Totals.Analyzed, finish-concurrency)
	for _, w := range r.Workloads {
		assert.GreaterOrEqual(t, w.RequestedCPUCores, float64(total-finish-concurrency), "largest first")
	}
	for _, s := range r.Skipped {
		assert.Equal(t, SkippedTimeout, s.Reason)
	}
}

func TestSnapshot_Pages(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			var o client.ListOptions
			o.ApplyOptions(opts)
			assert.EqualValues(t, listPageSize, o.Limit)
			if d, ok := l.(*appsv1.DeploymentList); ok {
				page := map[string]int{"": 0, "p1": 1, "p2": 2}[o.Continue]
				d.Items = []appsv1.Deployment{*deployment("apps", fmt.Sprintf("example-%d", page), 1, "1", "1Gi")}
				d.Continue = []string{"p1", "p2", ""}[page]
			}
			return nil
		},
	}).Build()
	s, err := takeSnapshot(context.Background(), c, nil, nil)
	require.NoError(t, err)
	assert.Len(t, s.targets(t.Context(), ""), 3)

	var got appsv1.Deployment
	require.NoError(t, s.Get(context.Background(), client.ObjectKey{Namespace: "apps", Name: "example-1"}, &got))
	assert.Equal(t, "example-1", got.Name)
	assert.True(t, apierrors.IsNotFound(s.Get(context.Background(), client.ObjectKey{Namespace: "other", Name: "example-1"}, &got)))
	assert.Error(t, s.List(context.Background(), &corev1.SecretList{}), "kinds outside the snapshot fail")
}

func withLimits(d *appsv1.Deployment, cpu, memory string) *appsv1.Deployment {
	d.Spec.Template.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory),
	}
	return d
}

// TestRun_ShortOfResources checks that a workload that was OOM-killed or
// throttled is not counted as a saving, although its usage alone would lower
// the requests, and that missing signals stay unknown.
func TestRun_ShortOfResources(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(
		withLimits(deployment("apps", "example-oom", 1, "2", "1Gi"), "2", "1Gi"),
		withLimits(deployment("apps", "example-throttled", 1, "1", "4Gi"), "1", "4Gi"),
		withLimits(deployment("apps", "example-healthy", 1, "2", "4Gi"), "2", "4Gi"),
		withLimits(deployment("apps", "example-unknown", 1, "2", "4Gi"), "2", "4Gi"),
	).Build()
	small := usage("100m", "100Mi")
	src := testSource(map[string][]metricsapi.ContainerMetrics{
		"example-oom": small, "example-throttled": small, "example-healthy": small, "example-unknown": small})
	src.GetSafetySignalsFunc = func(_ context.Context, _ string, w metricsapi.Workload, _ time.Duration) (map[string]metricsapi.SafetySignals, error) {
		zero, throttled, limit, memory := 0.0, 40.0, 1.0, float64(1<<30)
		none, kills := int32(0), int32(3)
		switch w.Name {
		case "example-oom":
			return map[string]metricsapi.SafetySignals{"app": {OOMKills: &kills, OOMKillMemory: &memory, ThrottledPercent: &zero}}, nil
		case "example-throttled":
			return map[string]metricsapi.SafetySignals{"app": {OOMKills: &none, ThrottledPercent: &throttled, CPULimit: &limit}}, nil
		case "example-healthy":
			return map[string]metricsapi.SafetySignals{"app": {OOMKills: &none, ThrottledPercent: &zero}}, nil
		}
		return nil, nil
	}
	r, err := Run(context.Background(), c, src, testPrices(), Options{Cluster: "example-cluster"})
	require.NoError(t, err)
	got := byName(r)

	for name, reason := range map[string]string{"example-oom": "OOMKilled", "example-throttled": "CPUThrottled"} {
		w := got[name]
		assert.Equal(t, autoscalingv1alpha1.ProvisioningUnder, w.Provisioning, name)
		assert.Equal(t, reason, w.Reason)
		assert.True(t, w.Protected)
		assert.Zero(t, w.Cost.ReclaimablePerMonth, name)
		assert.LessOrEqual(t, w.CPUCores, 0.0)
		assert.LessOrEqual(t, w.MemoryGiB, 0.0)
	}
	assert.Contains(t, strings.Join(got["example-throttled"].Notes, " "), "Raise the CPU limit of container app from 1 to 1500m.")
	assert.Contains(t, strings.Join(got["example-oom"].Notes, " "), "Raise the memory limit of container app from 1Gi to")
	for _, name := range []string{"example-healthy", "example-unknown"} {
		assert.Equal(t, autoscalingv1alpha1.ProvisioningOver, got[name].Provisioning, name)
		assert.Positive(t, got[name].Cost.ReclaimablePerMonth)
	}
	assert.Empty(t, got["example-healthy"].Reason)
	assert.Equal(t, "SignalsUnavailable", got["example-unknown"].Reason)
	assert.Equal(t, "none", workloadSignals(got["example-healthy"]))
	assert.Equal(t, "unknown", workloadSignals(got["example-unknown"]))
	assert.Equal(t, "3 OOM kills", workloadSignals(got["example-oom"]))
	uncertain := got["example-oom"]
	uncertain.Signals = slices.Clone(uncertain.Signals)
	uncertain.Signals[0].OOMKillsAtLeast = true
	assert.Equal(t, "at least 3 OOM kills", workloadSignals(uncertain))
	assert.Equal(t, "throttled 40%", workloadSignals(got["example-throttled"]))

	assert.Equal(t, 2, r.Totals.UnderProvisioned)
	assert.Equal(t, 2, r.Totals.Protected)
	assert.Equal(t, 1, r.Totals.SignalsUnknown)
	assert.InDelta(t, got["example-healthy"].Cost.ReclaimablePerMonth+got["example-unknown"].Cost.ReclaimablePerMonth,
		r.Totals.Cost.ReclaimablePerMonth, 1e-6)

	for _, format := range []string{FormatTable, FormatMarkdown} {
		out := write(t, r, format)
		under, savings := strings.Index(out, "Under-provisioned workloads"), strings.Index(out, "Savings by workload")
		require.Positive(t, under)
		require.Greater(t, savings, under)
		assert.Contains(t, out[under:savings], "example-oom")
		assert.Contains(t, out[under:savings], "example-throttled")
		assert.NotContains(t, out[under:savings], "example-healthy")
		assert.Contains(t, out, "For 1 workload the metrics do not tell whether")
		assert.Contains(t, out, "2, of which 2 were OOM-killed or throttled")
	}
}

// TestRun_LowConfidence checks that decreases Sartor would not apply by itself
// are totaled apart from the savings, and increases are not.
func TestRun_LowConfidence(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(
		deployment("apps", "example-certain", 1, "2", "4Gi"),
		deployment("apps", "example-quiet", 2, "2", "4Gi"),
		deployment("apps", "example-mixed", 1, "2", "128Mi"),
	).Build()
	src := testSource(map[string][]metricsapi.ContainerMetrics{
		"example-certain": usage("100m", "100Mi"), "example-quiet": usage("100m", "100Mi"), "example-mixed": usage("100m", "1Gi")})
	var longer time.Duration
	src.GetWindowSignalsFunc = func(_ context.Context, _ string, w metricsapi.Workload, _, l time.Duration) (*metricsapi.WindowSignals, error) {
		longer = l
		if l == 0 {
			return &metricsapi.WindowSignals{}, nil
		}
		cpu := "100m"
		if w.Name != "example-certain" {
			cpu = "3"
		}
		from := testNow.Add(-l)
		return &metricsapi.WindowSignals{Longer: map[string]metricsapi.LongerUsage{
			"app": {ContainerMetrics: usage(cpu, "100Mi")[0], OldestSample: &from},
		}}, nil
	}
	opts := Options{Concurrency: 1, Now: func() time.Time { return testNow }}
	r, err := Run(context.Background(), c, src, testPrices(), opts)
	require.NoError(t, err)
	assert.Equal(t, 720*time.Hour, longer)
	assert.Equal(t, "720h", r.ComparisonWindow)
	got := byName(r)
	certain, quiet, mixed := got["example-certain"], got["example-quiet"], got["example-mixed"]
	assert.NotEqual(t, autoscalingv1alpha1.ConfidenceLow, certain.Confidence.Level)
	assert.Equal(t, autoscalingv1alpha1.ConfidenceLow, quiet.Confidence.Level)
	assert.Equal(t, "QuietWindow", quiet.Confidence.Reasons[0].Code)
	assert.Equal(t, autoscalingv1alpha1.ConfidenceLow, mixed.Confidence.Level)
	require.Positive(t, mixed.CPUCores)
	require.Negative(t, mixed.MemoryGiB)

	low := r.Totals.LowConfidence
	assert.Equal(t, 2, low.Workloads)
	assert.InDelta(t, quiet.CPUCores+mixed.CPUCores, low.CPUCores, 1e-9)
	assert.InDelta(t, quiet.MemoryGiB, low.MemoryGiB, 1e-9)
	assert.InDelta(t, quiet.Cost.ReclaimablePerMonth+mixed.Cost.ReclaimablePerMonth, low.Cost.NetPerMonth, 1e-6)
	assert.InDelta(t, certain.CPUCores, r.Totals.CPUCores, 1e-9)
	assert.InDelta(t, certain.MemoryGiB+mixed.MemoryGiB, r.Totals.MemoryGiB, 1e-9, "increases count")
	assert.InDelta(t, certain.Cost.ReclaimablePerMonth, r.Totals.Cost.ReclaimablePerMonth, 1e-6)
	assert.InDelta(t, mixed.Cost.IncreasePerMonth, r.Totals.Cost.IncreasePerMonth, 1e-6)

	for _, format := range []string{FormatTable, FormatMarkdown} {
		out := write(t, r, format)
		savings, apart := strings.Index(out, "Savings by workload"), strings.Index(out, "Low confidence, not in the net savings")
		require.Positive(t, savings)
		require.Greater(t, apart, savings)
		assert.Contains(t, out[savings:apart], "example-certain")
		assert.NotContains(t, out[savings:apart], "example-quiet")
		assert.Contains(t, out[apart:], "example-quiet")
		assert.Contains(t, out, "per month more from 2 workloads, not counted above")
		assert.Contains(t, out, "of 100). Usage was lower than usual")
		assert.NotContains(t, out, "not compared with earlier weeks")
	}

	opts.SkipComparison = true
	r, err = Run(context.Background(), c, src, testPrices(), opts)
	require.NoError(t, err)
	assert.Zero(t, longer, "the longer window is not queried")
	assert.Empty(t, r.ComparisonWindow)
	assert.Zero(t, r.Totals.LowConfidence.Workloads)
	assert.Contains(t, write(t, r, FormatTable), "not compared with earlier weeks")
}

func workloadSignals(w Workload) string { return w.signals() }

func node(name, providerID, region string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{ProviderID: providerID}}
	if region != "" {
		n.Labels = map[string]string{corev1.LabelTopologyRegion: region}
	}
	return n
}

func TestGuessPrices(t *testing.T) {
	tests := []struct {
		name         string
		nodes        []client.Object
		wantProvider string
		wantRegion   string
		wantNote     string
	}{
		{name: "aws", nodes: []client.Object{node("a", "aws:///eu-west-1a/i-1", "eu-west-1")},
			wantProvider: "aws", wantRegion: "eu-west-1", wantNote: "aws eu-west-1 is guessed from the provider ID and region; set"},
		{name: "gcp", nodes: []client.Object{node("a", "gce://example/europe-west1-b/a", "europe-west1")},
			wantProvider: "gcp", wantRegion: "europe-west1", wantNote: "guessed"},
		{name: "most common", nodes: []client.Object{
			node("a", "aws:///x", "us-east-1"), node("b", "aws:///y", "eu-west-1"), node("c", "aws:///z", "eu-west-1"), node("d", "example://x", "")},
			wantProvider: "aws", wantRegion: "eu-west-1", wantNote: "of 2 of 4 nodes"},
		{name: "unknown region is not replaced", nodes: []client.Object{node("a", "aws:///x", "example-1")},
			wantNote: "no built-in price for aws region example-1"},
		{name: "no region label", nodes: []client.Object{node("a", "aws:///x", "")}, wantNote: "do not name their region"},
		{name: "no provider", nodes: []client.Object{node("a", "kind://docker/x", "")}, wantNote: "do not name a cloud provider"},
		{name: "no nodes", wantNote: "do not name a cloud provider"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := GuessPrices(context.Background(), fake.NewClientBuilder().WithObjects(tt.nodes...).Build())
			assert.Equal(t, tt.wantProvider, p.Provider)
			assert.Equal(t, tt.wantRegion, p.Region)
			assert.Equal(t, tt.wantProvider != "", p.Priced())
			assert.Contains(t, p.Note, tt.wantNote)
			assert.Contains(t, p.Note, "--pricing-provider")
		})
	}

	forbidden := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("forbidden")
		},
	}).Build()
	p := GuessPrices(context.Background(), forbidden)
	assert.False(t, p.Priced())
	assert.Contains(t, p.Note, "nodes cannot be read (forbidden)")
}

func testReport(t *testing.T, prices pricing.Prices) *Report {
	t.Helper()
	c := fake.NewClientBuilder().WithObjects(testObjects()...).Build()
	r, err := Run(context.Background(), c, testSource(testUsage()), prices, Options{
		Cluster: "example-cluster", MetricsSource: "service monitoring/prometheus-server:80", Now: func() time.Time { return testNow }})
	require.NoError(t, err)
	return r
}

func write(t *testing.T, r *Report, format string) string {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, r.Write(&b, format))
	return b.String()
}

func TestWrite(t *testing.T) {
	r := testReport(t, testPrices())
	for _, format := range []string{FormatTable, FormatMarkdown} {
		out := write(t, r, format)
		assert.Contains(t, out, "example-cluster")
		assert.Contains(t, out, "apps/Deployment/example-api")
		assert.Contains(t, out, "5 of 7 analyzed, 1 no usage metrics, 1 scaled to zero")
		assert.Contains(t, out, "$0.04 per core hour, $0.005 per GiB hour, aws us-east-1 list price as of 2026-12-01")
		assert.Contains(t, out, "monitoring/prometheus-server:80")
	}
	assert.Error(t, r.Write(&bytes.Buffer{}, "yaml"))

	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(write(t, r, FormatJSON)), &decoded))
	for _, key := range []string{"schemaVersion", "generatedAt", "cluster", "window", "partial", "totals", "pricing", "workloads", "skipped"} {
		assert.Contains(t, decoded, key)
	}
	totals := decoded["totals"].(map[string]any)
	for _, key := range []string{"workloads", "analyzed", "cpuCores", "memoryGiB", "cost"} {
		assert.Contains(t, totals, key)
	}
}

func TestWrite_EmptyReport(t *testing.T) {
	r, err := Run(context.Background(), fake.NewClientBuilder().Build(), testSource(nil), pricing.Prices{Note: "no provider"}, Options{})
	require.NoError(t, err)
	out := write(t, r, FormatJSON)
	assert.Contains(t, out, `"workloads": []`)
	assert.Contains(t, out, `"skipped": []`)
	assert.Contains(t, write(t, r, FormatTable), "0 of 0 analyzed")
	assert.Contains(t, write(t, r, FormatMarkdown), "0 of 0 analyzed")
}

func TestWrite_Prices(t *testing.T) {
	cpu := 0.04
	tests := []struct {
		name          string
		prices        pricing.Prices
		want, notWant []string
	}{
		{name: "none", prices: pricing.Prices{Note: "the provider is unknown"},
			want: []string{"no cost figures", "About the prices: the provider is unknown."}, notWant: []string{"$", "per month", "PER MONTH"}},
		{name: "opencost without currency", prices: pricing.Prices{CPUPricePerCoreHour: &cpu, MemPricePerGiBHour: &cpu, Source: pricing.SourceOpenCost},
			want: []string{"OpenCost does not report the currency of its prices", "0.04 per core hour", "from OpenCost"}, notWant: []string{"$"}},
		{name: "one price missing", prices: pricing.Prices{CPUPricePerCoreHour: &cpu, Source: pricing.SourceOverride, Currency: "EUR", Note: "memory has no price"},
			want: []string{"0.04 EUR per core hour, no price per GiB hour", "memory has no price"}, notWant: []string{"$"}},
	}
	for _, tt := range tests {
		for _, format := range []string{FormatTable, FormatMarkdown} {
			t.Run(tt.name+"/"+format, func(t *testing.T) {
				out := write(t, testReport(t, tt.prices), format)
				for _, s := range tt.want {
					assert.Contains(t, out, s)
				}
				for _, s := range tt.notWant {
					assert.NotContains(t, out, s)
				}
			})
		}
	}
}

func TestWrite_LimitsAndEscapes(t *testing.T) {
	r := testReport(t, testPrices())
	r.Partial = true
	for i := range 30 {
		w := r.Workloads[0]
		w.Name, w.Notes = fmt.Sprintf("extra-%02d", i), nil
		r.Workloads = append(r.Workloads, w)
	}
	r.Workloads[0].Notes = []string{"a|b <script>\x1b[31m\nnext"}
	table := write(t, r, FormatTable)
	assert.Contains(t, table, "14 more workloads not shown")
	assert.Contains(t, table, "This report is partial")
	assert.NotContains(t, table, "\x1b")
	assert.NotContains(t, table, "extra-29")

	md := write(t, r, FormatMarkdown)
	assert.Contains(t, md, "extra-29")
	assert.Contains(t, md, `a\|b &lt;script&gt;`)
	assert.NotContains(t, md, "\x1b")
	for line := range strings.SplitSeq(md, "\n") {
		if strings.HasPrefix(line, "| apps/") || strings.HasPrefix(line, "| other/") {
			n := strings.Count(line, " | ")
			assert.True(t, n == 7 || n == 1, line)
		}
	}
}

func TestNumber(t *testing.T) {
	for v, want := range map[float64]string{0: "0", -0.001: "0", 0.5: "0.50", 12: "12", 99.5: "99.50", 100: "100", 1234.6: "1,235", -1234567: "-1,234,567"} {
		assert.Equal(t, want, number(v), "%v", v)
	}
	assert.Equal(t, "-$5", (&Report{Pricing: pricing.Prices{Currency: "USD"}}).money(-5))
}

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{168 * time.Hour: "168h", 90 * time.Minute: "1h30m", 30 * time.Second: "30s", 10 * time.Minute: "10m"} {
		assert.Equal(t, want, formatDuration(d))
	}
}

// Init containers are reported with their values, but not counted: a Tailoring
// changes sidecars only on request.
func TestRun_InitContainers(t *testing.T) {
	d := deployment("apps", "example-api", 1, "2", "4Gi")
	always := corev1.ContainerRestartPolicyAlways
	d.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "proxy", RestartPolicy: &always, Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")},
	}}}
	with := usage("1", "2Gi")
	proxy := usage("1", "1Gi")[0]
	proxy.ContainerName = "proxy"
	run := func(m []metricsapi.ContainerMetrics) *Report {
		c := fake.NewClientBuilder().WithObjects(d.DeepCopy()).Build()
		r, err := Run(t.Context(), c, testSource(map[string][]metricsapi.ContainerMetrics{"example-api": m}), testPrices(), Options{Now: func() time.Time { return testNow }})
		require.NoError(t, err)
		require.Len(t, r.Workloads, 1)
		return r
	}
	plain, r := run(with), run(append(with, proxy))
	assert.Equal(t, plain.Totals.Savings, r.Totals.Savings)
	w := r.Workloads[0]
	require.Len(t, w.Containers, 2)
	assert.Equal(t, "4", w.Containers[1].Current.Requests.CPU.String())
	assert.Contains(t, w.Notes, "Container proxy is an init container (sidecar), so its recommendation is not counted as a saving or an increase.")
}

func TestReport_Within(t *testing.T) {
	price := 1.0
	workload := func(namespace, now, better string, level autoscalingv1alpha1.ConfidenceLevel) Workload {
		requests := func(cpu string) autoscalingv1alpha1.ResourceRequirements {
			return autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse(cpu))}}
		}
		w := Workload{
			Namespace: namespace, Name: "web", Replicas: 2, Signals: []autoscalingv1alpha1.ContainerSignals{},
			Containers: []autoscalingv1alpha1.ContainerRecommendation{{Name: "app", Current: requests(now), Recommended: requests(better)}},
			Confidence: &autoscalingv1alpha1.AnalysisConfidence{Level: level},
		}
		w.Savings = w.savings(pricing.Prices{CPUPricePerCoreHour: &price, MemPricePerGiBHour: &price}, false)
		return w
	}
	all := &Report{
		Cluster: "east", Pricing: pricing.Prices{CPUPricePerCoreHour: &price, MemPricePerGiBHour: &price}, Warnings: []string{"about all"}, GPU: &GPUReport{},
		Workloads: []Workload{workload("shop", "2", "1", "high"), workload("shop", "3", "1", "low"), workload("other", "9", "1", "high")},
		Skipped:   []Skipped{{Namespace: "other", Reason: SkippedFailed}, {Namespace: "shop", Reason: "NoMetrics"}},
	}
	all.sum()
	require.True(t, all.Partial)
	assert.InDelta(t, 18, all.Totals.CPUCores, 1e-9)

	part := all.Within(func(namespace string) bool { return namespace == "shop" })
	assert.Len(t, part.Workloads, 2)
	assert.Len(t, part.Skipped, 1)
	assert.Nil(t, part.GPU)
	assert.Empty(t, part.Warnings)
	assert.False(t, part.Partial)
	assert.Equal(t, 3, part.Totals.Workloads)
	assert.Equal(t, 2, part.Totals.Analyzed)
	assert.InDelta(t, 2, part.Totals.CPUCores, 1e-9)
	assert.InDelta(t, 4, part.Totals.LowConfidence.CPUCores, 1e-9)
	assert.InDelta(t, 2, part.Totals.Cost.ReclaimablePerHour, 1e-9)
	assert.Len(t, all.Workloads, 3)
	assert.InDelta(t, 18, all.Totals.CPUCores, 1e-9)

	none := all.Within(func(string) bool { return false })
	assert.Equal(t, []Workload{}, none.Workloads)
	assert.Zero(t, none.Totals.Workloads)
}
