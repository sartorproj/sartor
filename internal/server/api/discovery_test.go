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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/scan"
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

func getDiscoveryReport(t *testing.T, h *Handler) (int, scan.Report, string) {
	t.Helper()
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/discovery/report", nil))
	var resp struct {
		Data  scan.Report
		Error string
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	return rec.Code, resp.Data, resp.Error
}

func TestDiscovery_Report(t *testing.T) {
	var down atomic.Bool
	backend := usageBackend(t, &down, nil)
	atelier := atelierFor(backend.URL)
	atelier.Name = "default"
	atelier.Spec.Pricing = &autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "eu-west-1"}
	atelier.Spec.SafetyRails = &autoscalingv1alpha1.SafetyRailsConfig{MinCPU: ptr.To(resource.MustParse("1500m"))}
	h := NewHandler(readOnlyClient(t, atelier, discoveryDeployment("apps", "example-api"), discoveryDeployment("other", "example-web")))

	status, _, msg := getDiscoveryReport(t, h)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Contains(t, msg, "--auto-discover")

	h.service.discovery = &discovery{opts: DiscoveryOptions{Interval: time.Hour, Namespaces: []string{"apps"}}}
	status, _, msg = getDiscoveryReport(t, h)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Contains(t, msg, "not finished yet")

	require.NoError(t, h.service.discover(context.Background()))
	status, report, _ := getDiscoveryReport(t, h)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "Atelier default", report.MetricsSource)
	assert.Equal(t, "168h", report.Window)
	require.Len(t, report.Workloads, 1, "other is not in the namespaces")
	w := report.Workloads[0]
	assert.Equal(t, "example-api", w.Name)
	assert.Equal(t, autoscalingv1alpha1.ProvisioningOver, w.Provisioning)
	assert.InDelta(t, 1, w.CPUCores, 1e-9, "the safety rail of the Atelier keeps 1500m")
	require.NotNil(t, report.Totals.Cost)
	assert.Positive(t, report.Totals.Cost.NetPerMonth)
	assert.Equal(t, "eu-west-1", report.Pricing.Region)
	assert.Empty(t, report.Warnings)

	down.Store(true)
	require.Error(t, h.service.discover(context.Background()))
	status, stale, _ := getDiscoveryReport(t, h)
	require.Equal(t, http.StatusOK, status, "a failed scan keeps the last report")
	assert.Equal(t, report.Totals, stale.Totals)
	require.Len(t, stale.Warnings, 1)
	assert.Contains(t, stale.Warnings[0], "out of date")

	down.Store(false)
	require.NoError(t, h.service.discover(context.Background()))
	_, report, _ = getDiscoveryReport(t, h)
	assert.Empty(t, report.Warnings)
}

func TestDiscovery_ScanFails(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	h := NewHandler(readOnlyClient(t, atelierFor(usageBackend(t, &down, nil).URL)))
	h.service.discovery = &discovery{opts: DiscoveryOptions{Interval: time.Hour}}
	require.Error(t, h.service.discover(context.Background()))
	status, _, msg := getDiscoveryReport(t, h)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Contains(t, msg, "metrics source of the Atelier")

	h = NewHandler(readOnlyClient(t))
	h.service.discovery = &discovery{opts: DiscoveryOptions{Interval: time.Hour}}
	require.Error(t, h.service.discover(context.Background()))
	status, _, msg = getDiscoveryReport(t, h)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Contains(t, msg, "there is no Atelier")
}

func TestDiscovery_NoPricing(t *testing.T) {
	var down atomic.Bool
	atelier := atelierFor(usageBackend(t, &down, nil).URL)
	report, err := NewHandler(readOnlyClient(t, atelier, discoveryDeployment("apps", "example-api"))).service.
		scanCluster(context.Background(), DiscoveryOptions{})
	require.NoError(t, err)
	assert.Nil(t, report.Totals.Cost, "the server never guesses a provider")
	assert.Contains(t, report.Pricing.Note, "spec.pricing")
}

func TestDiscovery_ClusterLabel(t *testing.T) {
	var down atomic.Bool
	queries := make(chan string, 100)
	atelier := atelierFor(usageBackend(t, &down, queries).URL)
	atelier.Spec.Prometheus.ClusterLabel = "cluster"
	h := NewHandler(readOnlyClient(t, atelier, discoveryDeployment("apps", "example-api")))

	_, err := h.service.scanCluster(context.Background(), DiscoveryOptions{})
	require.ErrorContains(t, err, "--auto-discover-cluster")

	report, err := h.service.scanCluster(context.Background(), DiscoveryOptions{Cluster: "east"})
	require.NoError(t, err)
	assert.Equal(t, "east", report.Cluster)
	assert.Len(t, report.Workloads, 1)
	close(queries)
	seen := 0
	for q := range queries {
		// The lookup of clusters with GPUs is for all of them.
		if strings.Contains(q, "container_") && !strings.Contains(q, "DCGM_FI") {
			seen++
			assert.Contains(t, q, `cluster="east"`)
		}
	}
	assert.Positive(t, seen)
}

// TestDiscovery_WaitsForOpenCost checks that a scan does not give up on
// OpenCost as early as a request does.
func TestDiscovery_WaitsForOpenCost(t *testing.T) {
	openCost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write([]byte(`{"code":200,"data":[{"example-cluster":{"cpuCost":3,"cpuCoreHours":100,"ramCost":2,"ramByteHours":1073741824000}}]}`))
	}))
	defer openCost.Close()
	atelier := atelierFor("http://prometheus.example:9090")
	atelier.Spec.OpenCost = &autoscalingv1alpha1.OpenCostConfig{Enabled: true, URL: openCost.URL}
	atelier.Spec.Pricing = &autoscalingv1alpha1.PricingConfig{Source: "opencost"}
	h := NewHandler(newFakeClient())
	h.service.openCostPrices.wait = time.Millisecond
	p := discoveryPrices(atelier, h.service.discoveryOpenCost(context.Background(), atelier))
	assert.True(t, p.Priced())
	assert.Equal(t, "opencost", p.Source)
	assert.Empty(t, p.Note)
}

func TestStartDiscovery(t *testing.T) {
	var down atomic.Bool
	h := NewHandler(readOnlyClient(t, atelierFor(usageBackend(t, &down, nil).URL), discoveryDeployment("apps", "example-api")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.StartDiscovery(ctx, DiscoveryOptions{Interval: 50 * time.Millisecond})
	generated := func() time.Time {
		report, err := h.service.discovery.last()
		if err != nil {
			return time.Time{}
		}
		return report.GeneratedAt
	}
	require.Eventually(t, func() bool { return !generated().IsZero() }, 10*time.Second, 10*time.Millisecond)
	first := generated()
	require.Eventually(t, func() bool { return generated().After(first) }, 10*time.Second, 50*time.Millisecond, "the scan repeats")
}
