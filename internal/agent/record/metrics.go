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

package record

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

var (
	recorded = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sartor_agent_recorded_changes_total", Help: "The changes in the cluster that were recorded.",
	}, []string{"kind"})
	waiting = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sartor_agent_recorded_changes_waiting", Help: "The recorded changes that the server hasn't confirmed.",
	})
	lost = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "sartor_agent_recorded_changes_dropped_total", Help: "The recorded changes that there was no room for while the server was away.",
	})
)

func init() { metrics.Registry.MustRegister(recorded, waiting, lost) }

func kindName(k agentv1.ChangeKind) string {
	switch k {
	case agentv1.ChangeKind_CHANGE_KIND_ROLLOUT:
		return "rollout"
	case agentv1.ChangeKind_CHANGE_KIND_SPEC:
		return "spec"
	case agentv1.ChangeKind_CHANGE_KIND_CONFIG:
		return "config"
	case agentv1.ChangeKind_CHANGE_KIND_KUBERNETES_EVENT:
		return "kubernetesEvent"
	case agentv1.ChangeKind_CHANGE_KIND_OOM_PATCH:
		return "oomPatch"
	case agentv1.ChangeKind_CHANGE_KIND_NODE:
		return "node"
	}
	return "other"
}
