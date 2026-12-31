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

package store

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// clusterAnnotation carries the cluster that a Tailoring is in. It is only in
// memory: whatever an object has there is overwritten.
const clusterAnnotation = "sartor.sartorproj.io/cluster"

// InCluster returns t with the name of the cluster it is in, also in the
// workloads that it names no cluster for. It changes nothing that t refers to.
func InCluster(t autoscalingv1alpha1.Tailoring, cluster string) autoscalingv1alpha1.Tailoring {
	t.Annotations = maps.Clone(t.Annotations)
	if t.Annotations == nil {
		t.Annotations = map[string]string{}
	}
	t.Annotations[clusterAnnotation] = cluster
	return RenameCluster(t, func(name string) string { return cmp.Or(name, cluster) })
}

// RenameCluster returns t with the clusters of its workloads renamed, as metrics
// can have other names for them. It changes nothing that t refers to.
func RenameCluster(t autoscalingv1alpha1.Tailoring, name func(string) string) autoscalingv1alpha1.Tailoring {
	t.Spec.Target.Cluster = name(t.Spec.Target.Cluster)
	renamed := func(i *autoscalingv1alpha1.TargetIdentity) *autoscalingv1alpha1.TargetIdentity {
		if i == nil {
			return nil
		}
		out := *i
		out.Cluster = name(i.Cluster)
		return &out
	}
	t.Status.ObservedTarget = renamed(t.Status.ObservedTarget)
	t.Status.Changes = slices.Clone(t.Status.Changes)
	for i := range t.Status.Changes {
		t.Status.Changes[i].Target = renamed(t.Status.Changes[i].Target)
	}
	return t
}

// PolicyUID starts the UID of what WithoutTailoring is true for. Those of
// Kubernetes never look like that.
const PolicyUID = "policy/"

// WithoutTailoring tells whether t was made by the server for a workload that a
// policy applies to and that has no Tailoring. Nobody else knows its name.
func WithoutTailoring(t *autoscalingv1alpha1.Tailoring) bool {
	return strings.HasPrefix(string(t.UID), PolicyUID)
}

// ClusterOf returns the cluster that InCluster was called with, or "".
func ClusterOf(t *autoscalingv1alpha1.Tailoring) string { return t.Annotations[clusterAnnotation] }
