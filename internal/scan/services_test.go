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
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

func service(ns, name string, labels map[string]string, ports ...int32) *corev1.Service {
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels}}
	for _, p := range ports {
		s.Spec.Ports = append(s.Spec.Ports, corev1.ServicePort{Port: p})
	}
	return s
}

func TestFindServices(t *testing.T) {
	external := service("a", "prometheus", nil, 9090)
	external.Spec.Type = corev1.ServiceTypeExternalName
	c := fake.NewClientBuilder().WithObjects(
		external,
		service("a", "prometheus-alertmanager", map[string]string{"app.kubernetes.io/name": "alertmanager"}, 9093),
		service("a", "prometheus-node-exporter", map[string]string{"app.kubernetes.io/name": "prometheus-node-exporter"}, 9100),
		service("a", "prometheus-server", map[string]string{"app.kubernetes.io/name": "prometheus", "app.kubernetes.io/component": "server"}, 80),
		service("b", "kps-prometheus", map[string]string{"app": "kube-prometheus-stack-prometheus"}, 9090, 8080),
		service("b", "kps-operator", map[string]string{"app": "kube-prometheus-stack-operator"}, 443),
		service("b", "prometheus-operated", map[string]string{"operated-prometheus": "true"}, 9090),
		service("c", "vmsingle-example", map[string]string{"app.kubernetes.io/name": "vmsingle"}, 8429),
		service("c", "vm-server", map[string]string{"app.kubernetes.io/name": "victoria-metrics-single"}, 8428),
		service("c", "vmselect-example", map[string]string{"app.kubernetes.io/name": "vmselect"}, 8481),
		service("d", "thanos-query", nil, 9090),
		service("d", "unrelated", nil, 9090),
	).Build()
	got, err := FindServices(context.Background(), c, nil)
	require.NoError(t, err)
	names := make([]string, 0, len(got))
	for _, s := range got {
		names = append(names, s.String()+s.Path)
	}
	assert.Equal(t, []string{
		"a/prometheus-server:80", "b/kps-prometheus:9090", "b/prometheus-operated:9090",
		"c/vm-server:8428", "c/vmsingle-example:8429", "c/vmselect-example:8481/select/0/prometheus", "d/thanos-query:9090",
	}, names)
}

func TestFindServices_WithoutClusterAccess(t *testing.T) {
	allowed := "monitoring"
	c := fake.NewClientBuilder().WithObjects(service("monitoring", "prometheus", nil, 9090), service("other", "prometheus", nil, 9090)).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
				var o client.ListOptions
				o.ApplyOptions(opts)
				if o.Namespace != allowed {
					return apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "", nil)
				}
				return c.List(ctx, l, opts...)
			},
		}).Build()
	got, err := FindServices(context.Background(), c, nil)
	require.NoError(t, err)
	require.Len(t, got, 1)

	allowed = "other"
	got, err = FindServices(context.Background(), c, []string{"other"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	_, err = FindServices(context.Background(), c, nil)
	assert.True(t, apierrors.IsForbidden(err), "%v", err)
}

func TestService_URLs(t *testing.T) {
	s := Service{Namespace: "monitoring", Name: "vmselect", Port: 8481, Path: "/select/0/prometheus"}
	u, err := url.Parse("https://example.com/k8s/clusters/c-1")
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/k8s/clusters/c-1/api/v1/namespaces/monitoring/services/vmselect:8481/proxy/select/0/prometheus", s.ProxyURL(u))
	assert.Equal(t, "http://vmselect.monitoring.svc:8481/select/0/prometheus", s.ClusterURL())
}

func TestFindSource(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/down"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"forbidden","code":403}`))
		case strings.HasPrefix(r.URL.Path, "/dead"):
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"no endpoints available","code":503}`))
		case strings.HasPrefix(r.URL.Path, "/empty"):
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
		default:
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[0,"3"]}]}}`))
		}
	}))
	defer backend.Close()
	connect := func(s Service) (*prometheus.Client, error) {
		return prometheus.NewClient(prometheus.Config{URL: backend.URL + "/" + s.Namespace, GETOnly: true})
	}
	services := []client.Object{
		service("dead", "prometheus", nil, 9090),
		service("down", "prometheus", nil, 9090),
		service("empty", "prometheus", nil, 9090),
	}

	c := fake.NewClientBuilder().WithObjects(services...).WithObjects(service("good", "vmsingle", nil, 8428)).Build()
	src, svc, err := FindSource(context.Background(), c, nil, connect)
	require.NoError(t, err)
	assert.NotNil(t, src)
	assert.Equal(t, "good/vmsingle:8428", svc.String())

	_, _, err = FindSource(context.Background(), fake.NewClientBuilder().WithObjects(services...).Build(), nil, connect)
	require.ErrorIs(t, err, ErrNoMetricsService)
	assert.ErrorContains(t, err, `needs the permission "get" on "services/proxy"`)
	assert.ErrorContains(t, err, "dead/prometheus:9090: no endpoints available")
	assert.ErrorContains(t, err, "empty/prometheus:9090: it has no container metrics")

	_, _, err = FindSource(context.Background(), fake.NewClientBuilder().Build(), nil, connect)
	assert.ErrorIs(t, err, ErrNoMetricsService)
}

func TestReadOnly(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer server.Close()
	c := &http.Client{Transport: ReadOnly(http.DefaultTransport)}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead} {
		req, err := http.NewRequest(method, server.URL, strings.NewReader("x"))
		require.NoError(t, err)
		_, err = c.Do(req) //nolint:bodyclose // there is no response
		assert.ErrorContains(t, err, "a scan is read-only")
	}
	assert.Zero(t, requests)
	resp, err := c.Get(server.URL)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, 1, requests)
}
