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
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

const (
	// probeTimeout bounds the check of one metrics service.
	probeTimeout = 10 * time.Second
	// maxProbes bounds how many services are checked.
	maxProbes = 20
)

// Service is a Kubernetes Service that may serve the Prometheus API.
type Service struct {
	Namespace string
	Name      string
	Port      int32
	// Path is the prefix of the Prometheus API.
	Path string

	rank int
}

// String names the service in reports.
func (s Service) String() string { return fmt.Sprintf("%s/%s:%d", s.Namespace, s.Name, s.Port) }

// ProxyURL is the address of the service in the service proxy of the
// Kubernetes API at apiServer.
func (s Service) ProxyURL(apiServer *url.URL) string {
	return apiServer.JoinPath("api/v1/namespaces", s.Namespace, "services", fmt.Sprintf("%s:%d", s.Name, s.Port), "proxy", s.Path).String()
}

// ClusterURL is the address of the service inside the cluster.
func (s Service) ClusterURL() string {
	return fmt.Sprintf("http://%s.%s.svc:%d%s", s.Name, s.Namespace, s.Port, s.Path)
}

// serviceKind recognizes the services of one metrics backend.
type serviceKind struct {
	match func(name string, labels map[string]string) bool
	ports []int32
	path  string
}

const (
	labelName      = "app.kubernetes.io/name"
	labelComponent = "app.kubernetes.io/component"

	appPrometheus = "prometheus"
	appVMSelect   = "vmselect"
)

// serviceKinds lists the known backends in order of preference: a Prometheus
// in the cluster only has this cluster's series, the others may hold several
// clusters.
var serviceKinds = []serviceKind{
	{ // prometheus and kube-prometheus-stack charts, kube-prometheus, plain manifests
		match: func(name string, l map[string]string) bool {
			server := l["component"] == "server" || l[labelComponent] == "server"
			return l[labelName] == appPrometheus && (l[labelComponent] == "" || l[labelComponent] == appPrometheus || server) ||
				l["app"] == appPrometheus && (l["component"] == "" || server) ||
				l["app"] == "kube-prometheus-stack-prometheus" ||
				l["operated-prometheus"] == "true" ||
				name == appPrometheus || name == "prometheus-server" || name == "prometheus-k8s" || name == "prometheus-operated"
		},
		ports: []int32{9090, 80},
	},
	{ // VictoriaMetrics single node: chart and operator
		match: func(name string, l map[string]string) bool {
			return l[labelName] == "victoria-metrics-single" || l[labelName] == "vmsingle" || name == "vmsingle" || name == "victoria-metrics"
		},
		ports: []int32{8428, 8429},
	},
	{ // VictoriaMetrics cluster: chart and operator
		match: func(name string, l map[string]string) bool {
			return l[labelName] == appVMSelect || l["app"] == appVMSelect || l[labelComponent] == appVMSelect || name == appVMSelect
		},
		ports: []int32{8481},
		path:  "/select/0/prometheus",
	},
	{ // Thanos Query
		match: func(name string, l map[string]string) bool {
			return l[labelName] == "thanos-query" || l[labelName] == "thanos" && l[labelComponent] == "query" || name == "thanos-query"
		},
		ports: []int32{9090, 10902},
	},
}

// newService returns the metrics service svc is, if any.
func newService(svc *corev1.Service) (Service, bool) {
	if svc.Spec.Type == corev1.ServiceTypeExternalName {
		return Service{}, false
	}
	for rank, kind := range serviceKinds {
		if !kind.match(svc.Name, svc.Labels) {
			continue
		}
		for _, port := range kind.ports {
			if slices.ContainsFunc(svc.Spec.Ports, func(p corev1.ServicePort) bool { return p.Port == port }) {
				return Service{Namespace: svc.Namespace, Name: svc.Name, Port: port, Path: kind.path, rank: rank}, true
			}
		}
	}
	return Service{}, false
}

// commonNamespaces are searched when Services cannot be listed in the whole
// cluster.
var commonNamespaces = []string{"monitoring", "prometheus", "observability", "victoria-metrics", "metrics", "kube-system", "default"}

// FindServices lists the services that look like a metrics backend, the
// preferred ones first. Without permission to list the Services of the whole
// cluster it looks in namespaces and in a few common ones.
func FindServices(ctx context.Context, reader client.Reader, namespaces []string) ([]Service, error) {
	out, err := listServices(ctx, reader, "")
	if apierrors.IsForbidden(err) {
		listed := false
		for _, ns := range slices.Compact(slices.Sorted(slices.Values(slices.Concat(namespaces, commonNamespaces)))) {
			if found, nsErr := listServices(ctx, reader, ns); nsErr == nil {
				listed = true
				out = append(out, found...)
			}
		}
		if listed {
			err = nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("list Services: %w", err)
	}
	slices.SortFunc(out, func(a, b Service) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		return strings.Compare(a.String(), b.String())
	})
	return out, nil
}

func listServices(ctx context.Context, reader client.Reader, namespace string) ([]Service, error) {
	var out []Service
	next := ""
	for {
		list := &corev1.ServiceList{}
		if err := reader.List(ctx, list, client.InNamespace(namespace), client.Limit(listPageSize), client.Continue(next)); err != nil {
			return nil, err
		}
		for i := range list.Items {
			if s, ok := newService(&list.Items[i]); ok {
				out = append(out, s)
			}
		}
		if next = list.Continue; next == "" {
			return out, nil
		}
	}
}

// ErrNoMetricsService means no usable metrics backend was found.
var ErrNoMetricsService = errors.New("no Prometheus or VictoriaMetrics with container metrics was found in the cluster")

// FindSource returns the preferred metrics service that answers queries and
// has container metrics. connect creates the client of a service. The error
// wraps ErrNoMetricsService and says what was tried.
func FindSource(
	ctx context.Context, reader client.Reader, namespaces []string, connect func(Service) (*prometheus.Client, error),
) (*prometheus.Client, Service, error) {
	services, err := FindServices(ctx, reader, namespaces)
	if err != nil {
		return nil, Service{}, err
	}
	services = services[:min(len(services), maxProbes)]
	clients := make([]*prometheus.Client, len(services))
	errs := make([]error, len(services))
	var wg sync.WaitGroup
	for i, svc := range services {
		wg.Go(func() { clients[i], errs[i] = probe(ctx, svc, connect) })
	}
	wg.Wait()
	for i, svc := range services {
		if errs[i] == nil {
			return clients[i], svc, nil
		}
	}
	if len(services) == 0 {
		return nil, Service{}, ErrNoMetricsService
	}
	tried := make([]string, 0, len(services))
	for i, svc := range services {
		tried = append(tried, fmt.Sprintf("%s: %v", svc, errs[i]))
	}
	return nil, Service{}, fmt.Errorf("%w; tried %s", ErrNoMetricsService, strings.Join(tried, "; "))
}

func probe(ctx context.Context, svc Service, connect func(Service) (*prometheus.Client, error)) (*prometheus.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	c, err := connect(svc)
	if err != nil {
		return nil, err
	}
	ok, err := c.HasContainerMetrics(ctx)
	if err != nil {
		return nil, proxyError(err)
	}
	if !ok {
		return nil, errors.New("it has no container metrics (container_memory_working_set_bytes)")
	}
	return c, nil
}

// proxyError explains an error of a query sent through the service proxy of the
// Kubernetes API, which answers instead of the backend when the permission or
// the endpoints are missing.
func proxyError(err error) error {
	var apiErr *promv1.Error
	if !errors.As(err, &apiErr) {
		return err
	}
	if apiErr.Type == promv1.ErrClient && strings.HasSuffix(apiErr.Msg, ": 403") {
		return fmt.Errorf(`%w (reading it through the Kubernetes API needs the permission "get" on "services/proxy")`, err)
	}
	var status metav1.Status
	if json.Unmarshal([]byte(apiErr.Detail), &status) == nil && status.Kind == "Status" && status.Message != "" {
		return errors.New(status.Message)
	}
	return err
}
