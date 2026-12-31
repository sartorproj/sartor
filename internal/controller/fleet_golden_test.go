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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	goruntime "runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/store"
)

// TestFleet_Golden analyzes the same workloads on the server, from what an agent
// sends, and gets the same results with as many queries.
func TestFleet_Golden(t *testing.T) {
	for _, source := range []clusters.MetricsSource{clusters.MetricsAgent, clusters.MetricsCentral} {
		for _, s := range goldenScenarios() {
			t.Run(string(source)+"/"+s.name, func(t *testing.T) {
				if s.name == "arima" && goruntime.GOARCH != "amd64" {
					t.Skip("the forecast is pinned to the byte, which fused multiply-add on other architectures changes")
				}
				if s.metricsOnly && source == clusters.MetricsAgent {
					t.Skip("with an agent, the workload isn't read from the metrics")
				}
				t.Parallel()
				var queries atomic.Int32
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.FormValue("query") != "vector(1)" { // That is whether the backend answers at all.
						queries.Add(1)
					}
					s.backend.ServeHTTP(w, r)
				}))
				defer backend.Close()

				atelier, tl := wbAtelier(backend.URL, wbControllerNS), wbTailoring("150m")
				if source == clusters.MetricsAgent {
					atelier.Spec.Prometheus.URL = "http://not-used.invalid"
				}
				tl.Generation = 1
				tl.Status = autoscalingv1alpha1.TailoringStatus{}
				if s.mutate != nil {
					s.mutate(atelier, tl)
				}
				// The central metrics have only one cluster, that of the server.
				name := "server"
				if s.metricsOnly || source == clusters.MetricsAgent {
					name = "shop"
				}
				if s.metricsOnly {
					tl.Spec.Target.Cluster = "server"
				}
				profile := &autoscalingv1alpha1.FitProfile{
					ObjectMeta: metav1.ObjectMeta{Name: "balanced", Namespace: wbAppNS},
					Spec:       autoscalingv1alpha1.FitProfileSpec{Strategy: "percentile", Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 50}`)}},
				}
				if s.fitProfile != nil {
					tl.Spec.FitProfileRef.Name = "golden"
					profile.Name, profile.Spec = "golden", *s.fitProfile
				}

				db := databasetest.New(t)
				cluster := fleettest.NewCluster(t, db, name, append([]client.Object{tl, profile}, s.objects...)...)
				// The check of the metrics would be counted too.
				cluster.Set(t, "metrics_source = $2, metrics_checked_at = now()", string(source))
				agents := fleettest.NewAgents()
				agents.Connect(name, backend.URL)
				kube := fake.NewClientBuilder().WithScheme(wbScheme(t)).WithObjects(atelier).Build()
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					fleet.New(fleet.Options{
						DB: db, Clusters: clusters.NewStore(db), Agents: agents, Kubernetes: kube, Namespace: wbControllerNS,
						Own: store.Kubernetes{Client: kube}, Cluster: "server", Log: logr.Discard(),
						Now: func() time.Time { return goldenNow }, Jitter: func(*autoscalingv1alpha1.Tailoring) float64 { return 0 },
					}).Run(ctx)
				}()
				var got autoscalingv1alpha1.TailoringStatus
				require.Eventually(t, func() bool {
					found := false
					require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error {
						var status []byte
						if err := rows.Scan(&status); err != nil {
							return err
						}
						found = true
						return json.Unmarshal(status, &got)
					}, "SELECT status FROM tailoring_status"))
					return found
				}, 30*time.Second, 20*time.Millisecond)
				cancel()
				<-done

				for i := range got.Conditions {
					got.Conditions[i].LastTransitionTime = metav1.NewTime(goldenNow)
				}
				if s.metricsOnly && got.ObservedTarget != nil {
					require.Equal(t, "server", got.ObservedTarget.Cluster)
					got.ObservedTarget.Cluster = ""
				}
				assertGolden(t, filepath.Join("testdata", "analysis", s.name+".json"), struct {
					Queries int32                               `json:"queries"`
					Status  autoscalingv1alpha1.TailoringStatus `json:"status"`
				}{queries.Load(), got})
			})
		}
	}
}
