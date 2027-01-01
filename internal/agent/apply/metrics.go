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

package apply

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	podChanges = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sartor_agent_apply_pod_changes_total", Help: "Changes of the resources of running pods.",
	}, []string{"result"})
	undone = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "sartor_agent_apply_undone_total", Help: "Changes of workloads that the agent has undone by itself.",
	}, []string{"reason"})
	policyInstalled = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "sartor_agent_apply_policy_installed", Help: "1 while the admission policy for new pods is there and as it should be.",
	})
)

func init() { metrics.Registry.MustRegister(podChanges, undone, policyInstalled) }
