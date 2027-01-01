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

package drain

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	ended = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sartor_agent_drains_total", Help: "Drains of nodes that ended.",
	}, []string{"result", "reason"})
	evictions = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sartor_agent_drain_evictions_total", Help: "Pods that Kubernetes has evicted for a drain.",
	})
)

func init() { metrics.Registry.MustRegister(ended, evictions) }
