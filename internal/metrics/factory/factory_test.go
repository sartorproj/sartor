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

package factory

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/secretref"
)

const controllerNS = "sartor-system"

type request struct {
	path, query, auth, promQL string
}

// backend answers every query with one sample of value 1 and records it.
func backend(t *testing.T) (url string, requests *[]request) {
	t.Helper()
	requests = &[]request{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests = append(*requests, request{r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.PostFormValue("query")})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"container":"app"},"value":[1,"1"]}]}}`))
	}))
	t.Cleanup(server.Close)
	return server.URL, requests
}

func atelier(mutate func(*autoscalingv1alpha1.PrometheusConfig)) *autoscalingv1alpha1.Atelier {
	a := &autoscalingv1alpha1.Atelier{}
	mutate(&a.Spec.Prometheus)
	return a
}

func secret(namespace string, data map[string]string) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: namespace}, Data: map[string][]byte{}}
	for k, v := range data {
		s.Data[k] = []byte(v)
	}
	return s
}

func reader(objs ...client.Object) client.Reader {
	return fake.NewClientBuilder().WithObjects(objs...).Build()
}

func TestNew_Connection(t *testing.T) {
	tests := []struct {
		name      string
		suffix    string // appended to the backend URL
		secret    map[string]string
		wantPath  string
		wantQuery string
		wantAuth  string
	}{
		{name: "no secret", wantPath: "/api/v1/query"},
		{name: "basic auth", secret: map[string]string{"username": "user", "password": "pass"}, wantPath: "/api/v1/query", wantAuth: "Basic dXNlcjpwYXNz"},
		{name: "bearer token", secret: map[string]string{"token": "tkn"}, wantPath: "/api/v1/query", wantAuth: "Bearer tkn"},
		{
			name: "basic auth wins over a token", secret: map[string]string{"username": "user", "password": "pass", "token": "tkn"},
			wantPath: "/api/v1/query", wantAuth: "Basic dXNlcjpwYXNz",
		},
		{name: "secret without known keys", secret: map[string]string{"other": "x"}, wantPath: "/api/v1/query"},
		{
			name: "URL with path and query", suffix: "/select/0/prometheus?extra_label=env=test", secret: map[string]string{"token": "tkn"},
			wantPath: "/select/0/prometheus/api/v1/query", wantQuery: "extra_label=env%3Dtest", wantAuth: "Bearer tkn",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, requests := backend(t)
			a := atelier(func(p *autoscalingv1alpha1.PrometheusConfig) {
				p.URL = url + tt.suffix
				if tt.secret != nil {
					p.SecretRef = &corev1.SecretReference{Name: "creds"}
				}
			})
			src, err := New(context.Background(), reader(secret(controllerNS, tt.secret)), a, controllerNS, Options{})
			require.NoError(t, err)
			assert.Empty(t, *requests, "New must not contact the backend")

			require.NoError(t, src.CheckConnection(context.Background()))
			assert.Equal(t, []request{{tt.wantPath, tt.wantQuery, tt.wantAuth, "vector(1)"}}, *requests)
		})
	}
}

func TestNew_InsecureSkipVerify(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"1"]}]}}`))
	}))
	defer server.Close()

	for _, skip := range []bool{true, false} {
		a := atelier(func(p *autoscalingv1alpha1.PrometheusConfig) { p.URL, p.InsecureSkipVerify = server.URL, skip })
		src, err := New(context.Background(), reader(), a, controllerNS, Options{})
		require.NoError(t, err)
		err = src.CheckConnection(context.Background())
		if skip {
			assert.NoError(t, err)
		} else {
			assert.ErrorContains(t, err, "certificate")
		}
	}
}

func TestNew_ClusterLabelAndOwnerJoinOnly(t *testing.T) {
	workload := metrics.Workload{Kind: metrics.KindStatefulSet, Name: "example-db", Cluster: "example"}
	for _, ownerJoinOnly := range []bool{false, true} {
		url, requests := backend(t)
		a := atelier(func(p *autoscalingv1alpha1.PrometheusConfig) { p.URL, p.ClusterLabel = url, "cluster" })
		src, err := New(context.Background(), reader(), a, controllerNS, Options{OwnerJoinOnly: ownerJoinOnly})
		require.NoError(t, err)
		_, err = src.GetContainerMetrics(context.Background(), "apps", workload, time.Hour)
		require.NoError(t, err)

		want := 5 // the ownership probe and 4 usage queries
		if ownerJoinOnly {
			want = 4
		}
		require.Len(t, *requests, want)
		for _, r := range *requests {
			assert.Contains(t, r.promQL, `cluster="example", namespace="apps"`)
		}
	}
}

func TestNew_SecretNamespace(t *testing.T) {
	const otherNS = "monitoring"
	tests := []struct {
		name         string
		controllerNS string
		refNS        string
		opts         Options
		wantAuth     string
		wantErr      func(error) bool
	}{
		{name: "empty means the controller namespace", controllerNS: controllerNS, wantAuth: "Bearer own"},
		{name: "controller namespace", controllerNS: controllerNS, refNS: controllerNS, wantAuth: "Bearer own"},
		{name: "other namespace is refused", controllerNS: controllerNS, refNS: otherNS, wantErr: secretref.IsNamespaceError},
		{name: "unknown controller namespace is refused", refNS: controllerNS, wantErr: secretref.IsNamespaceError},
		{name: "any namespace allowed", refNS: otherNS, opts: Options{AllowAnySecretNamespace: true}, wantAuth: "Bearer other"},
		{
			name: "any namespace allowed: empty is not defaulted", controllerNS: controllerNS,
			opts: Options{AllowAnySecretNamespace: true}, wantErr: apierrors.IsNotFound,
		},
		{name: "missing Secret", controllerNS: "empty", refNS: "empty", wantErr: apierrors.IsNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, requests := backend(t)
			a := atelier(func(p *autoscalingv1alpha1.PrometheusConfig) {
				p.URL = url
				p.SecretRef = &corev1.SecretReference{Name: "creds", Namespace: tt.refNS}
			})
			c := reader(secret(controllerNS, map[string]string{"token": "own"}), secret(otherNS, map[string]string{"token": "other"}))
			src, err := New(context.Background(), c, a, tt.controllerNS, tt.opts)
			if tt.wantErr != nil {
				require.Error(t, err)
				assert.True(t, tt.wantErr(err), "unexpected error %v", err)
				assert.True(t, IsCredentialsError(err))
				assert.Nil(t, src)
				return
			}
			require.NoError(t, err)
			require.NoError(t, src.CheckConnection(context.Background()))
			assert.Equal(t, tt.wantAuth, (*requests)[0].auth)
		})
	}
}

func TestNew_InvalidURL(t *testing.T) {
	a := atelier(func(p *autoscalingv1alpha1.PrometheusConfig) { p.URL = "http://[::1" })
	src, err := New(context.Background(), reader(), a, controllerNS, Options{})
	require.ErrorContains(t, err, "invalid Prometheus URL")
	assert.False(t, IsCredentialsError(err))
	assert.True(t, src == nil, "a failure must be a nil interface")
}
