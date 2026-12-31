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

package forecast

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	// ServiceName and Port are where KEDA finds the forecasts. They end up in Git, so
	// they can't change.
	ServiceName = "sartor-forecast"
	Port        = 8082
)

// Address returns the default address for an agent in this namespace.
func Address(namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc:%d", ServiceName, namespace, Port)
}

var (
	stored = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sartor_agent_forecasts", Help: "The forecasts that the agent has for KEDA.",
	})
	answers = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sartor_agent_forecast_answers_total", Help: "Answers to KEDA. All but Forecast leave the decision to its other triggers.",
	}, []string{"reason"})
)

func init() { metrics.Registry.MustRegister(stored, answers) }

// Handler answers KEDA. An error would keep the autoscaler from removing pods, so there
// is always an answer, also without a forecast.
func (s *Store) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/{namespace}/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := types.NamespacedName{Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
		a := s.Answer(name)
		s.read(name)
		answers.WithLabelValues(string(a.Reason)).Inc()
		w.Header().Set("Content-Type", "application/json")
		// Otherwise KEDA stays with one pod of the agent, and the one that is connected
		// to the server never hears of it.
		w.Header().Set("Connection", "close")
		_ = json.NewEncoder(w).Encode(a)
	})
	return mux
}

// Server serves the forecasts at an address.
type Server struct {
	Store   *Store
	Address string
}

// NeedLeaderElection implements manager.LeaderElectionRunnable. Every pod answers.
func (Server) NeedLeaderElection() bool { return false }

// Start serves until ctx is done.
func (s Server) Start(ctx context.Context) error {
	// Until the stored forecasts are there, no answer is better than a wrong one: KEDA
	// asks again, and doesn't change anything because of a few errors.
	select {
	case <-s.Store.loaded:
	case <-ctx.Done():
		return nil
	}
	l, err := new(net.ListenConfig).Listen(ctx, "tcp", s.Address)
	if err != nil {
		return fmt.Errorf("the address for forecasts: %w", err)
	}
	server := &http.Server{
		Handler: s.Store.Handler(), ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(l) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(stopping); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}
