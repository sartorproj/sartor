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

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TargetIdentity names the workload a part of the status is about. It is what
// spec.target selected at that time, without the API version, which does not
// change which workload is meant.
type TargetIdentity struct {
	// Group is the API group of the workload; empty for the core group.
	// +optional
	Group string `json:"group,omitempty"`

	// Kind is the kind of the workload.
	Kind string `json:"kind"`

	// Namespace is the namespace of the workload.
	Namespace string `json:"namespace"`

	// Name is the name of the workload.
	Name string `json:"name"`

	// Component is the part of the workload that is sized, for kinds that run
	// several; empty for the others.
	// +optional
	Component string `json:"component,omitempty"`

	// Cluster is the cluster of the workload; empty when spec.target names none.
	// +optional
	Cluster string `json:"cluster,omitempty"`
}

// String returns the workload as "Kind namespace/name", with the component and
// the cluster when it has them.
func (i TargetIdentity) String() string {
	s := i.Kind + " " + i.Namespace + "/" + i.Name
	if i.Component != "" {
		s += " (" + i.Component + ")"
	}
	if i.Cluster != "" {
		s += " in " + i.Cluster
	}
	return s
}

// defaultTargetGroup is the group of the default of spec.target.apiVersion.
const defaultTargetGroup = "apps"

// TargetIdentity returns the workload spec.target selects.
func (t *Tailoring) TargetIdentity() TargetIdentity {
	target := t.Spec.Target
	group := defaultTargetGroup
	if target.APIVersion != "" {
		group = schema.FromAPIVersionAndKind(target.APIVersion, target.Kind).Group
	}
	return TargetIdentity{
		Group: group, Kind: target.Kind, Namespace: t.TargetNamespace(), Name: target.Name,
		Component: target.Component, Cluster: target.Cluster,
	}
}

// PodSource names the objects that create the pods of a target: what its
// operator generated, or the target itself.
type PodSource struct {
	// Kind is the kind of the objects.
	Kind string `json:"kind"`

	// Names are the names of the objects, all in the target's namespace.
	// +kubebuilder:validation:MinItems=1
	// +listType=atomic
	Names []string `json:"names"`

	// Through is ReplicaSet or Job when objects of that kind are between Kind
	// and the pods, and Itself when Kind is another kind that owns its pods. It
	// is unset for a Deployment, StatefulSet or DaemonSet.
	// +optional
	Through string `json:"through,omitempty"`
}

// TargetChanged reports whether the status describes another workload than the
// one spec.target selects now. It is false when the status does not say which
// workload it describes.
func (t *Tailoring) TargetChanged() bool {
	return t.Status.ObservedTarget != nil && *t.Status.ObservedTarget != t.TargetIdentity()
}
