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
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// usageBackend answers every query with little usage of a container app, or
// with an error while down is set. queries collects the received queries.
func usageBackend(t *testing.T, down *atomic.Bool, queries chan<- string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		query := r.FormValue("query")
		select {
		case queries <- query:
		default:
		}
		value := "0.1"
		if strings.Contains(query, "memory") {
			value = "100000000"
		}
		if query == "vector(1)" {
			value = "1"
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"container":"app"},"value":[0,%q]}]}}`, value)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// readOnlyClient fails the test on every write.
func readOnlyClient(t *testing.T, objs ...client.Object) client.Client {
	fail := func(verb string) error {
		t.Errorf("discovery must not %s objects", verb)
		return errors.New("read-only")
	}
	scheme := newFakeClient().Scheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return fail("create")
		},
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return fail("delete")
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			return fail("update")
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return fail("patch")
		},
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return fail("update the status of")
		},
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return fail("patch the status of")
		},
	}).Build()
}

func discoveryDeployment(namespace, name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](2),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "app",
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi"),
				}},
			}}}},
		},
	}
}

// mergedChange lowers a request from 2 to 0.5 cores and from 3 to 1 GiB in 4
// replicas, created an hour before it was merged.
func mergedChange(number int, at time.Time) autoscalingv1alpha1.ChangeRecord {
	replicas := int32(4)
	merged := metav1.NewTime(at)
	return autoscalingv1alpha1.ChangeRecord{
		Provider: "github", PRNumber: number, PRUrl: fmt.Sprintf("https://example.com/pull/%d", number),
		State: "merged", CreatedAt: metav1.NewTime(at.Add(-time.Hour)), MergedAt: &merged, Replicas: &replicas,
		Before:  []autoscalingv1alpha1.ContainerResourcesRecord{resourceRecord("app", "2", "3Gi", "")},
		Written: []autoscalingv1alpha1.ContainerResourcesRecord{resourceRecord("app", "500m", "1Gi", "")},
	}
}

func ptrFloat(v float64) *float64 { return &v }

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

func targetKinds(t *testing.T, config string) *targetkind.Registry {
	t.Helper()
	c, err := targetkind.ParseConfig([]byte(config))
	require.NoError(t, err)
	r, err := targetkind.New(c)
	require.NoError(t, err)
	return r
}

// inPhase is mergedChange with the verification in the given phase.
func inPhase(phase autoscalingv1alpha1.VerificationPhase, number int, at time.Time) autoscalingv1alpha1.ChangeRecord {
	c := mergedChange(number, at)
	c.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: phase, Message: string(phase) + "."}
	return c
}

func verifiedChange(number int, at time.Time) autoscalingv1alpha1.ChangeRecord {
	return inPhase(autoscalingv1alpha1.VerificationVerified, number, at)
}

func resourceRecord(container, cpu, memory, cpuLimit string) autoscalingv1alpha1.ContainerResourcesRecord {
	quantity := func(s string) *resource.Quantity {
		if s == "" {
			return nil
		}
		q := resource.MustParse(s)
		return &q
	}
	r := autoscalingv1alpha1.ContainerResourcesRecord{Name: container}
	if cpu != "" || memory != "" {
		r.Requests = &autoscalingv1alpha1.ResourceValues{CPU: quantity(cpu), Memory: quantity(memory)}
	}
	if cpuLimit != "" {
		r.Limits = &autoscalingv1alpha1.ResourceValues{CPU: quantity(cpuLimit)}
	}
	return r
}

func newFakeClient(objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = autoscalingv1alpha1.AddToScheme(scheme)
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&autoscalingv1alpha1.Tailoring{}, &autoscalingv1alpha1.FitProfile{}, &autoscalingv1alpha1.Atelier{}).
		Build()
}

func exampleExplanation() *autoscalingv1alpha1.RecommendationExplanation {
	q := resource.MustParse("100m")
	return &autoscalingv1alpha1.RecommendationExplanation{
		Strategy: "percentile",
		Containers: []autoscalingv1alpha1.ContainerExplanation{{
			Name: "app",
			CPU: autoscalingv1alpha1.ResourceExplanation{
				Request: autoscalingv1alpha1.ValueDerivation{Value: &q, Steps: []autoscalingv1alpha1.CalculationStep{{
					Key: "totalMedian", Label: "Median CPU usage of all pods together", Basis: autoscalingv1alpha1.StepBasisTotal,
					Output: autoscalingv1alpha1.StepValue{Value: "780", Unit: autoscalingv1alpha1.StepUnitMillicores},
				}}},
				Limit: autoscalingv1alpha1.ValueDerivation{Reason: "No cpu usage was measured."},
			},
			Guards: []autoscalingv1alpha1.AppliedGuard{{
				Guard: autoscalingv1alpha1.GuardRuntimeMemoryCap, Resource: "memory", Clamped: true,
				Message: "The memory limit was raised from 256Mi to 512Mi to fit --max-old-space-size=384 (env NODE_OPTIONS).",
			}},
			Warnings: []string{"To lower the memory limit, lower --max-old-space-size=384 together with it."},
		}},
		AutoscalingFit: &autoscalingv1alpha1.AutoscalingFit{Rule: "noChange"},
		Policy: &autoscalingv1alpha1.AppliedPolicy{
			MemoryLimit: autoscalingv1alpha1.MemoryLimitEqualsRequest, CPULimit: autoscalingv1alpha1.CPUNoLimit,
			MemoryRequestPercentile: 95, RuntimeMemoryCap: "enabled", Source: "default",
		},
		LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{Names: []string{"example-limits"}},
	}
}

func mustLookup(t *testing.T, provider, region string) pricing.UnitPrice {
	t.Helper()
	p, err := pricing.Lookup(provider, region)
	require.NoError(t, err)
	return p
}

func builtinPricing(p pricing.UnitPrice) service.SavingsPricing {
	return service.SavingsPricing{
		CPUPricePerCoreHour: &p.CPUPerCoreHour, MemPricePerGiBHour: &p.MemoryPerGiBHour,
		Source: "static", Provider: p.Provider, Region: p.Region, Currency: p.Currency, AsOf: p.AsOf,
	}
}

func clickHouseAtelier(ch autoscalingv1alpha1.ClickHouseConfig) *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: autoscalingv1alpha1.AtelierSpec{MetricsSource: &autoscalingv1alpha1.MetricsSourceConfig{
			Type: autoscalingv1alpha1.MetricsSourceClickHouse, ClickHouse: &ch,
		}},
	}
}
