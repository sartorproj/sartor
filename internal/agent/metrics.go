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

package agent

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	connected = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sartor_agent_connected", Help: "1 while the agent is connected to the server.",
	})
	lastSent = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sartor_agent_last_acknowledged_timestamp_seconds", Help: "When the server last confirmed what the agent sent.",
	})
	sentObjects = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sartor_agent_objects", Help: "The objects that the server has from this agent.",
	})
	sentBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sartor_agent_sent_bytes_total", Help: "The size of the objects that were sent, before compression.",
	})
	snapshots = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sartor_agent_snapshots_total", Help: "How often all objects were sent.",
	})
	refusals = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sartor_agent_refusals_total", Help: "How often the server refused the agent.",
	}, []string{"reason"})
	queries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sartor_agent_queries_total", Help: "Queries for metrics and logs from the server.",
	}, []string{"result"})
	certificateExpiry = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sartor_agent_certificate_expiry_timestamp_seconds", Help: "When the certificate of the agent expires.",
	})
)

func init() {
	metrics.Registry.MustRegister(connected, lastSent, sentObjects, sentBytes, snapshots, refusals, queries, certificateExpiry)
}
