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

package workload

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
)

var web = &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "blue", Name: "web"}}

// TestRead_Unread has lists that fail. What isn't known must not count as what isn't there.
func TestRead_Unread(t *testing.T) {
	down := errors.New("etcd is down")
	wl := metricsapi.Workload{Kind: "Deployment", Name: "web"}
	for kind, what := range map[string]string{
		"HorizontalPodAutoscalerList": "HorizontalPodAutoscalers", "VerticalPodAutoscalerList": "VerticalPodAutoscalers",
		"ScaledObjectList": "ScaledObjects", "LimitRangeList": "LimitRanges", "ResourceQuotaList": "ResourceQuotas",
	} {
		t.Run(kind, func(t *testing.T) {
			read := func(err error) error {
				scheme := autoscalerScheme(t, true)
				c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(web).WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if gvk, _ := c.GroupVersionKindFor(list); gvk.Kind == kind {
							return err
						}
						return c.List(ctx, list, opts...)
					},
				}).Build()
				_, got := Reader{Reader: c}.Read(t.Context(), nil, "blue", wl, logr.Discard())
				return got
			}
			require.ErrorIs(t, read(down), down)
			require.EqualError(t, read(down), "the "+what+" of the namespace can't be listed: etcd is down")

			err := read(apierrors.NewForbidden(schema.GroupResource{Resource: "things"}, "", errors.New("no role")))
			require.ErrorIs(t, err, ErrForbidden)
			assert.Contains(t, err.Error(), "missing permission to list the "+what+" of the namespace: ")

			require.NoError(t, read(apierrors.NewNotFound(schema.GroupResource{Resource: "things"}, "")), "the cluster doesn't have the kind")
		})
	}
}

// TestRead_UnreadReplicas: with an autoscaler they can decide about the request.
func TestRead_UnreadReplicas(t *testing.T) {
	wl := metricsapi.Workload{Kind: "Deployment", Name: "web"}
	read := func(err error, objects ...client.Object) error {
		src := &metricstest.Source{GetReplicasFunc: func(context.Context, string, metricsapi.Workload) (*int32, error) { return nil, err }}
		c := fake.NewClientBuilder().WithScheme(autoscalerScheme(t, true)).WithObjects(append(objects, web)...).Build()
		_, got := Reader{Reader: c}.Read(t.Context(), src, "blue", wl, logr.Discard())
		return got
	}
	down, scaled := errors.New("503"), hpa("blue", "scales", "web", nil, resourceMetric(corev1.ResourceCPU, autoscalingv2.UtilizationMetricType))
	require.NoError(t, read(down))
	require.EqualError(t, read(down, scaled), "the replicas for the HorizontalPodAutoscaler scales can't be read: 503")
	require.NoError(t, read(metricsapi.ErrNotSupported, scaled))
}

// TestReadTarget_Unread is TestRead_Unread for a workload of another kind.
func TestReadTarget_Unread(t *testing.T) {
	down := errors.New("etcd is down")
	for _, kind := range []string{"HorizontalPodAutoscalerList", "LimitRangeList"} {
		t.Run(kind, func(t *testing.T) {
			r := operatorReader(t, "", interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if gvk, _ := c.GroupVersionKindFor(list); gvk.Kind == kind {
					return down
				}
				return c.List(ctx, list, opts...)
			}})
			_, err := r.ReadTarget(t.Context(), nil, resolve(t, r, identity("argoproj.io", "Rollout", "shop", "")), logr.Discard())
			require.ErrorIs(t, err, down)
		})
	}
}
