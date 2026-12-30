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

package metrics

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// Workload kinds whose pods can be matched.
const (
	KindDeployment  = "Deployment"
	KindStatefulSet = "StatefulSet"
	KindDaemonSet   = "DaemonSet"
)

// PodsBy tells what creates the pods of a workload that is not a Deployment,
// StatefulSet or DaemonSet.
type PodsBy string

const (
	// PodsByReplicaSet workloads own ReplicaSets, like a Deployment does.
	PodsByReplicaSet PodsBy = "ReplicaSet"
	// PodsByJob workloads own Jobs, like a CronJob does.
	PodsByJob PodsBy = "Job"
	// PodsByItself workloads own their pods.
	PodsByItself PodsBy = "Itself"
)

const (
	kindJob     = "Job"
	kindCronJob = "CronJob"
)

// k8sSuffixChars is the alphabet Kubernetes uses for generated name suffixes
// and pod-template-hash values (k8s.io/apimachinery/pkg/util/rand).
const k8sSuffixChars = "[bcdfghjklmnpqrstvwxz2456789]"

// Workload identifies the workload whose pods are queried.
type Workload struct {
	// Kind is Deployment, StatefulSet or DaemonSet, or any other kind with
	// Pods set.
	Kind string
	// Name is the workload name.
	Name string
	// Cluster is matched against the source's cluster label, if one is set.
	Cluster string
	// Pods is empty for a Deployment, StatefulSet or DaemonSet.
	Pods PodsBy
	// Others are the names of more objects of Kind whose pods are queried
	// together with those of Name, separated by commas. A Workload is
	// comparable, which a slice would prevent.
	Others string
}

// WorkloadOf returns the workload made of the objects with the given names,
// at least one, in any order.
func WorkloadOf(kind string, pods PodsBy, cluster string, names ...string) Workload {
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	return Workload{Kind: kind, Name: names[0], Cluster: cluster, Pods: pods, Others: strings.Join(names[1:], ",")}
}

// Names returns the names of all objects of the workload.
func (w Workload) Names() []string {
	if w.Others == "" {
		return []string{w.Name}
	}
	return append([]string{w.Name}, strings.Split(w.Others, ",")...)
}

// OwnsReplicaSets reports whether ReplicaSets create the workload's pods.
func (w Workload) OwnsReplicaSets() bool {
	return w.Kind == KindDeployment && w.Pods == "" || w.Pods == PodsByReplicaSet
}

// RunsToCompletion reports whether the workload's pods are those of Jobs.
func (w Workload) RunsToCompletion() bool { return w.Pods == PodsByJob || w.Kind == kindJob }

// ReportsReplicas reports whether the usual metrics have the desired replica
// count of the workload.
func (w Workload) ReportsReplicas() bool { return w.Pods == "" && w.Others == "" }

// PodNameRegex returns a fully anchored regular expression that matches the
// names of pods created by the workload's controller and nothing else that the
// naming scheme can tell apart:
//
//   - Deployment:  <name>-<pod-template-hash>-<5 chars>
//   - StatefulSet: <name>-<ordinal 0..9999>
//   - DaemonSet:   <name>-<5 chars>
//   - by ReplicaSets, such as an Argo Rollout: like a Deployment
//   - CronJob:     <name>-<scheduled minute>-<5 chars>
//   - Job:         <name>-<5 chars>
//   - by other Jobs, such as a KEDA ScaledJob: <name>-<5 chars>-<5 chars>
//   - by itself:   <name>-<number>, like a StatefulSet
//
// Pods of an indexed Job have the index before the last part.
//
// StatefulSet ordinals are capped at four digits so they can never collide
// with a five-character DaemonSet suffix made of digits.
//
// Names whose generated pod names exceed 63 characters are truncated by the
// API server and will not match; the kube-state-metrics owner join covers them.
func PodNameRegex(w Workload) (string, error) {
	return podNamesRegex(w, w.Names())
}

// podNameSuffix returns the regular expression of what follows the workload
// name in the names of its pods.
func podNameSuffix(w Workload) (string, error) {
	const (
		generated = "-" + k8sSuffixChars + "{5}"
		hash      = "-" + k8sSuffixChars + "{1,10}"
		number    = "-(0|[1-9][0-9]{0,3})"
		index     = "(-[0-9]{1,5})?"
	)
	switch {
	case w.OwnsReplicaSets():
		return hash + generated, nil
	case w.Pods == "" && w.Kind == KindStatefulSet, w.Pods == PodsByItself && w.Kind != kindJob:
		return number, nil
	case w.Pods == "" && w.Kind == KindDaemonSet:
		return generated, nil
	case w.Pods == PodsByItself:
		return index + generated, nil
	case w.Pods == PodsByJob && w.Kind == kindCronJob:
		return "-[0-9]{8,10}" + index + generated, nil
	case w.Pods == PodsByJob:
		return generated + index + generated, nil
	}
	return "", fmt.Errorf("unsupported workload kind %q", w.Kind)
}

// PodNamesRegex returns one regular expression that matches exactly the pod
// names PodNameRegex matches for any of names, all of the same kind.
func PodNamesRegex(kind string, pods PodsBy, names []string) (string, error) {
	return podNamesRegex(Workload{Kind: kind, Pods: pods}, names)
}

func podNamesRegex(w Workload, names []string) (string, error) {
	suffix, err := podNameSuffix(w)
	if err != nil {
		return "", err
	}
	if len(names) == 0 {
		return "", fmt.Errorf("workload name is required")
	}
	quoted := make([]string, len(names))
	for i, name := range names {
		if name == "" {
			return "", fmt.Errorf("workload name is required")
		}
		if long := longJobPodRegex(w, name); long != "" && len(names) == 1 {
			return long, nil
		}
		quoted[i] = regexp.QuoteMeta(name)
	}
	if len(quoted) == 1 {
		return "^" + quoted[0] + suffix + "$", nil
	}
	return "^(" + strings.Join(quoted, "|") + ")" + suffix + "$", nil
}

// longJobPodRegex returns the regular expression of the pods of a workload whose
// name is too long for the pods to have the whole name of their Job, or "".
func longJobPodRegex(w Workload, name string) string {
	job := ""
	left := longestGeneratedPrefix - len(name) - 1
	switch {
	case w.Pods == PodsByJob && w.Kind == kindCronJob && left < len("29976339-"):
		job = fmt.Sprintf("-[0-9]{%d}", max(left, 0))
	case w.Pods == PodsByJob && w.Kind != kindCronJob && left >= 0 && left < 6:
		job = fmt.Sprintf("-%s{%d}", k8sSuffixChars, min(left, 5))
	case (w.Pods == PodsByJob && w.Kind != kindCronJob || w.Kind == kindJob) && left < 0:
	default:
		return ""
	}
	return "^" + regexp.QuoteMeta(name[:min(len(name), longestGeneratedPrefix)]) + job + k8sSuffixChars + "{5}$"
}

// JobNameRegex returns a regular expression of the names of the Jobs of w.
func JobNameRegex(w Workload) string {
	name := regexp.QuoteMeta(w.Name)
	switch {
	case w.Pods != PodsByJob:
		return "^" + name + "$"
	case w.Kind == kindCronJob:
		return "^" + name + "-[0-9]{8,10}$"
	}
	return "^" + regexp.QuoteMeta((w.Name + "-")[:min(len(w.Name)+1, longestGeneratedPrefix)]) + k8sSuffixChars + "{5}$"
}

// ValidateQueryTarget checks that namespace, workload name and (optional)
// container name are valid Kubernetes names, so they cannot carry query text.
func ValidateQueryTarget(namespace string, w Workload, containerName string) error {
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return fmt.Errorf("invalid namespace %q: %s", namespace, strings.Join(errs, "; "))
	}
	for _, name := range w.Names() {
		if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
			return fmt.Errorf("invalid workload name %q: %s", name, strings.Join(errs, "; "))
		}
	}
	if w.Pods != "" && !kindRE.MatchString(w.Kind) {
		return fmt.Errorf("invalid workload kind %q", w.Kind)
	}
	if containerName != "" {
		if errs := validation.IsDNS1123Label(containerName); len(errs) > 0 {
			return fmt.Errorf("invalid container name %q: %s", containerName, strings.Join(errs, "; "))
		}
	}
	return nil
}

var (
	kindRE = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)

	labelNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	// OpenTelemetry attribute names are dotted, for example k8s.cluster.name.
	attributeNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_./-]*$`)
)

// ValidateCluster checks the cluster label name and requires a cluster value
// when a label is configured, so a query can never span clusters.
func ValidateCluster(clusterLabel, cluster string) error {
	return validateCluster("prometheus.clusterLabel", "cluster label", labelNameRE, clusterLabel, cluster)
}

// ValidateClusterAttribute is ValidateCluster for ClickHouse's cluster attribute.
func ValidateClusterAttribute(attribute, cluster string) error {
	return validateCluster("metricsSource.clickhouse.clusterAttribute", "cluster attribute", attributeNameRE, attribute, cluster)
}

func validateCluster(field, what string, nameRE *regexp.Regexp, name, cluster string) error {
	if name == "" {
		if cluster != "" {
			// Without the label the query would mix series of every cluster.
			return fmt.Errorf("target cluster %q is set but the Atelier sets no %s", cluster, field)
		}
		return nil
	}
	if !nameRE.MatchString(name) {
		return fmt.Errorf("invalid %s %q", what, name)
	}
	if cluster == "" {
		return fmt.Errorf("a target cluster is required when the Atelier sets %s (%s)", field, name)
	}
	return nil
}
