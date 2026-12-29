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
	"regexp"
	"strconv"
	"strings"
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
		podMatch = regexp.QuoteMeta(s.workload.Name) + "-.+"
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
	name := promString(s.workload.Name)
	if s.workload.Kind == KindDeployment {
		return fmt.Sprintf(
			`max by (namespace, pod) (`+
				`label_replace(kube_pod_owner{%s, owner_kind="ReplicaSet"}, "replicaset", "$1", "owner_name", "(.+)")`+
				` * on (namespace, replicaset) group_left() `+
				`max by (namespace, replicaset) (kube_replicaset_owner{%s, owner_kind="Deployment", owner_name=%s})`+
				`)`,
			scope, scope, name)
	}
	return fmt.Sprintf(`max by (namespace, pod) (kube_pod_owner{%s, owner_kind=%s, owner_name=%s})`,
		scope, promString(s.workload.Kind), name)
}

// ownerProbeQuery returns an instant query that is non-empty when
// kube-state-metrics ownership series exist for the workload.
func (s podSelector) ownerProbeQuery() string {
	scope := s.scopeMatchers()
	name := promString(s.workload.Name)
	if s.workload.Kind == KindDeployment {
		return fmt.Sprintf(`count(kube_replicaset_owner{%s, owner_kind="Deployment", owner_name=%s})`, scope, name)
	}
	return fmt.Sprintf(`count(kube_pod_owner{%s, owner_kind=%s, owner_name=%s})`,
		scope, promString(s.workload.Kind), name)
}
