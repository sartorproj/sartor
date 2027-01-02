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
	"context"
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
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/store"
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
		if strings.HasSuffix(r.URL.Path, "/query_range") {
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)
			return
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

// newTestService returns a service that reads from c.
func newTestService(c client.Client) *Service {
	return New(Options{Store: store.Kubernetes{Client: c}, Cluster: c})
}

func TestDiscovery_Report(t *testing.T) {
	var down atomic.Bool
	backend := usageBackend(t, &down, nil)
	atelier := atelierFor(backend.URL)
	atelier.Name = "default"
	atelier.Spec.Pricing = &autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "eu-west-1"}
	atelier.Spec.SafetyRails = &autoscalingv1alpha1.SafetyRailsConfig{MinCPU: ptr.To(resource.MustParse("1500m"))}
	s := newTestService(readOnlyClient(t, atelier, discoveryDeployment("apps", "example-api"), discoveryDeployment("other", "example-web")))

	_, err := s.DiscoveryReport()
	require.ErrorIs(t, err, ErrDiscoveryOff)

	s.discovery = &discovery{opts: DiscoveryOptions{Interval: time.Hour, Namespaces: []string{"apps"}}}
	_, err = s.DiscoveryReport()
	require.ErrorContains(t, err, "not finished yet")

	require.NoError(t, s.discover(context.Background()))
	report, err := s.DiscoveryReport()
	require.NoError(t, err)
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
	require.Error(t, s.discover(context.Background()))
	stale, err := s.DiscoveryReport()
	require.NoError(t, err, "a failed scan keeps the last report")
	assert.Equal(t, report.Totals, stale.Totals)
	require.Len(t, stale.Warnings, 1)
	assert.Contains(t, stale.Warnings[0], "out of date")

	down.Store(false)
	require.NoError(t, s.discover(context.Background()))
	report, err = s.DiscoveryReport()
	require.NoError(t, err)
	assert.Empty(t, report.Warnings)
}

func TestDiscovery_ScanFails(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	s := newTestService(readOnlyClient(t, atelierFor(usageBackend(t, &down, nil).URL)))
	s.discovery = &discovery{opts: DiscoveryOptions{Interval: time.Hour}}
	require.Error(t, s.discover(context.Background()))
	_, err := s.DiscoveryReport()
	require.ErrorContains(t, err, "metrics source of the Atelier")

	s = newTestService(readOnlyClient(t))
	s.discovery = &discovery{opts: DiscoveryOptions{Interval: time.Hour}}
	require.Error(t, s.discover(context.Background()))
	_, err = s.DiscoveryReport()
	require.ErrorContains(t, err, "there is no Atelier")
}

func TestDiscovery_NoPricing(t *testing.T) {
	var down atomic.Bool
	atelier := atelierFor(usageBackend(t, &down, nil).URL)
	report, err := newTestService(readOnlyClient(t, atelier, discoveryDeployment("apps", "example-api"))).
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
	s := newTestService(readOnlyClient(t, atelier, discoveryDeployment("apps", "example-api")))

	_, err := s.scanCluster(context.Background(), DiscoveryOptions{})
	require.ErrorContains(t, err, "--auto-discover-cluster")

	report, err := s.scanCluster(context.Background(), DiscoveryOptions{Cluster: "east"})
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
	s := newTestService(newFakeClient())
	s.openCostPrices.wait = time.Millisecond
	p := discoveryPrices(atelier, s.discoveryOpenCost(context.Background(), atelier))
	assert.True(t, p.Priced())
	assert.Equal(t, "opencost", p.Source)
	assert.Empty(t, p.Note)
}

func TestStartDiscovery(t *testing.T) {
	var down atomic.Bool
	s := newTestService(readOnlyClient(t, atelierFor(usageBackend(t, &down, nil).URL), discoveryDeployment("apps", "example-api")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartDiscovery(ctx, DiscoveryOptions{Interval: 50 * time.Millisecond})
	generated := func() time.Time {
		report, err := s.discovery.last()
		if err != nil {
			return time.Time{}
		}
		return report.GeneratedAt
	}
	require.Eventually(t, func() bool { return !generated().IsZero() }, 10*time.Second, 10*time.Millisecond)
	first := generated()
	require.Eventually(t, func() bool { return generated().After(first) }, 10*time.Second, 50*time.Millisecond, "the scan repeats")
}

// TestStartDiscovery_AtelierLater is a new installation, where the Atelier comes last.
func TestStartDiscovery_AtelierLater(t *testing.T) {
	var down atomic.Bool
	atelier := atelierFor(usageBackend(t, &down, nil).URL)
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
	var noCRD atomic.Bool
	noCRD.Store(true)
	var services atomic.Int32
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(discoveryDeployment("apps", "example-api")).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			switch list.(type) {
			case *autoscalingv1alpha1.AtelierList:
				if noCRD.Load() {
					return &meta.NoKindMatchError{GroupKind: autoscalingv1alpha1.GroupVersion.WithKind("Atelier").GroupKind()}
				}
			case *corev1.ServiceList:
				services.Add(1)
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	s := newTestService(c)
	s.discovery = &discovery{opts: DiscoveryOptions{Interval: time.Hour}}
	s.startDiscovery(t.Context(), 10*time.Millisecond)
	failed := func() bool {
		_, err := s.DiscoveryReport()
		return err != nil && strings.Contains(err.Error(), "there is no Atelier")
	}
	require.Eventually(t, failed, 10*time.Second, time.Millisecond)
	noCRD.Store(false)
	time.Sleep(100 * time.Millisecond)
	assert.True(t, failed())
	assert.Zero(t, services.Load(), "it only looks for the Atelier meanwhile")
	require.NoError(t, c.Create(t.Context(), atelier))
	require.Eventually(t, func() bool { report, err := s.DiscoveryReport(); return err == nil && len(report.Workloads) == 1 },
		10*time.Second, 10*time.Millisecond)
}

// TestDiscovery_ClickHouse checks a scan with a cluster attribute and a
// credentials Secret, which is only readable from the controller namespace.
func TestDiscovery_ClickHouse(t *testing.T) {
	var queries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, r.ParseMultipartForm(1<<20))
		user, _, _ := r.BasicAuth()
		assert.Equal(t, "reader", user)
		query := r.FormValue("query")
		if r.FormValue("param_workload") != "example-api" {
			return // The connection check.
		}
		queries.Add(1)
		assert.Equal(t, "east", r.FormValue("param_cluster"))
		if strings.Contains(query, "cpu_p95") {
			_, _ = fmt.Fprint(w, `{"container":"app","cpu_p95":0.1,"cpu_p99":0.1,"mem_p95":100000000,"mem_p99":100000000,"oldest_sample":1}`)
		}
	}))
	defer srv.Close()
	atelier := clickHouseAtelier(autoscalingv1alpha1.ClickHouseConfig{
		URL: srv.URL, ClusterAttribute: "k8s.cluster.name", SecretRef: &corev1.SecretReference{Name: "creds"},
	})
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "sartor"}, Data: map[string][]byte{"username": []byte("reader")}}
	s := newTestService(readOnlyClient(t, atelier, secret, discoveryDeployment("apps", "example-api")))
	s.ControllerNamespace = "sartor"

	_, err := s.scanCluster(t.Context(), DiscoveryOptions{})
	require.ErrorContains(t, err, "--auto-discover-cluster: a target cluster is required when the Atelier sets metricsSource.clickhouse.clusterAttribute")
	assert.Zero(t, queries.Load())

	report, err := s.scanCluster(t.Context(), DiscoveryOptions{Cluster: "east"})
	require.NoError(t, err)
	assert.Equal(t, "east", report.Cluster)
	assert.Equal(t, "Atelier default", report.MetricsSource)
	require.Len(t, report.Workloads, 1, report.Skipped)
	assert.Equal(t, autoscalingv1alpha1.ProvisioningOver, report.Workloads[0].Provisioning)
	assert.Positive(t, report.Workloads[0].CPUCores)
	assert.Positive(t, queries.Load())
}
