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

package prometheus

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

// promString renders s as a PromQL/MetricsQL double-quoted string literal.
func promString(s string) string {
	return strconv.Quote(s)
}

// podSelector restricts cAdvisor container series to the pods of a workload.
type podSelector struct {
	namespace string
	workload  Workload
	podRegex  string
	// clusterLabel, when set, is matched against workload.Cluster on every series.
	clusterLabel string
	// ownerJoin selects pods through kube-state-metrics ownership series
	// instead of the pod-name regex.
	ownerJoin bool
	// ownedWithin, when set, also selects pods whose ownership was last reported
	// that long ago.
	ownedWithin time.Duration
}

func newPodSelector(namespace string, w Workload, clusterLabel string) (podSelector, error) {
	if err := ValidateQueryTarget(namespace, w, ""); err != nil {
		return podSelector{}, err
	}
	if err := ValidateCluster(clusterLabel, w.Cluster); err != nil {
		return podSelector{}, err
	}
	re, err := PodNameRegex(w)
	if err != nil {
		return podSelector{}, err
	}
	return podSelector{namespace: namespace, workload: w, podRegex: re, clusterLabel: clusterLabel}, nil
}

// scopeMatchers returns the cluster (if configured) and namespace matchers.
func (s podSelector) scopeMatchers() string {
	ns := "namespace=" + promString(s.namespace)
	if s.clusterLabel == "" {
		return ns
	}
	return s.clusterLabel + "=" + promString(s.workload.Cluster) + ", " + ns
}

// matchers returns the label matchers for a cAdvisor series, followed by extra.
func (s podSelector) matchers(extra ...string) string {
	podMatch := s.podRegex
	if s.ownerJoin {
		// The join is authoritative; the prefix only narrows the series scanned.
		podMatch = anyOf(s.workload.Names()) + "-.+"
		if s.workload.Others != "" {
			podMatch = "(" + anyOf(s.workload.Names()) + ")-.+"
		}
	}
	parts := append([]string{
		s.scopeMatchers(),
		"pod=~" + promString(podMatch),
	}, extra...)
	return strings.Join(parts, ", ")
}

// scope wraps a per-pod expression so only the workload's pods remain.
func (s podSelector) scope(expr string) string {
	if !s.ownerJoin {
		return expr
	}
	return fmt.Sprintf("(%s) * on (namespace, pod) group_left() (%s)", expr, s.ownedPods())
}

// ownedPods returns an expression with one series (value 1) per pod owned by
// the workload, labelled with namespace and pod.
func (s podSelector) ownedPods() string {
	scope := s.scopeMatchers()
	through := func(kind, label, owner string) string {
		return fmt.Sprintf(
			`max by (namespace, pod) (`+
				`label_replace(%s, "%s", "$1", "owner_name", "(.+)")`+
				` * on (namespace, %s) group_left() `+
				`max by (namespace, %s) (%s)`+
				`)`,
			s.owners("kube_pod_owner", scope+`, owner_kind="`+kind+`"`), label, label, label, s.owners(owner, scope+", "+s.ownerMatchers()))
	}
	switch {
	case s.workload.OwnsReplicaSets():
		return through("ReplicaSet", "replicaset", "kube_replicaset_owner")
	case s.workload.Pods == metrics.PodsByJob:
		return through("Job", "job_name", "kube_job_owner")
	}
	return fmt.Sprintf(`max by (namespace, pod) (%s)`, s.owners("kube_pod_owner", scope+", "+s.ownerMatchers()))
}

// owners selects ownership series.
func (s podSelector) owners(metric, matchers string) string {
	if s.ownedWithin == 0 {
		return fmt.Sprintf(`%s{%s}`, metric, matchers)
	}
	return fmt.Sprintf(`last_over_time(%s{%s}[%s])`, metric, matchers, formatDuration(s.ownedWithin))
}

// sampledQuery returns how many pods have samples in the GapThreshold before a
// step, for metrics.UsageSeries.MarkLongGaps.
func (s podSelector) sampledQuery(container, resourceType string, step time.Duration) string {
	metric := "container_cpu_usage_seconds_total"
	if resourceType == ResourceTypeMemory {
		metric = "container_memory_working_set_bytes"
	}
	threshold := metrics.GapThreshold(step)
	// A pod can be deleted since its last sample.
	s.ownedWithin = threshold
	samples := fmt.Sprintf(`last_over_time(%s{%s}[%s])`, metric, s.matchers("container="+promString(container)), formatDuration(threshold))
	return "count(" + s.scope(samples) + ")"
}

// ownerMatchers selects the ownership series of the objects of the workload.
func (s podSelector) ownerMatchers() string {
	name := "=" + promString(s.workload.Name)
	if s.workload.Others != "" {
		name = "=~" + promString(anyOf(s.workload.Names()))
	}
	return "owner_kind=" + promString(s.workload.Kind) + ", owner_name" + name
}

// activePods returns an expression with one series (value 1) per pending or
// running pod of the workload.
func (s podSelector) activePods() string {
	return s.scope(fmt.Sprintf(`max by (namespace, pod) (kube_pod_status_phase{%s} == 1)`, s.matchers(`phase=~"Pending|Running"`)))
}

// ownerProbeQuery returns an instant query that is non-empty when
// kube-state-metrics ownership series exist for the workload.
func (s podSelector) ownerProbeQuery() string {
	metric := "kube_pod_owner"
	switch {
	case s.workload.OwnsReplicaSets():
		metric = "kube_replicaset_owner"
	case s.workload.Pods == metrics.PodsByJob:
		metric = "kube_job_owner"
	}
	return fmt.Sprintf(`count(%s{%s, %s})`, metric, s.scopeMatchers(), s.ownerMatchers())
}
