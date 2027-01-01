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

package collect

import (
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// reduced is what is sent of an object.
type reduced struct {
	content map[string]any
	// volatile are the parts of content that change all the time without anyone
	// changing the object, and state what they say about it.
	volatile []string
	state    any
	memory   []*agentv1.ContainerMemory
	// bare leaves out labels and owners, for what nothing looks up by them.
	bare bool
}

const (
	fieldSpec     = "spec"
	fieldStatus   = "status"
	fieldTemplate = "template"
)

// annotations are those that analyses and GitOps read. All others stay in the
// cluster: people and tools keep anything in them, also whole manifests.
var annotations = map[string]bool{
	"autoscaling.keda.sh/paused":            true,
	"autoscaling.keda.sh/paused-replicas":   true,
	"autoscaling.keda.sh/paused-scale-in":   true,
	"autoscaling.keda.sh/paused-scale-out":  true,
	"helm.sh/hook":                          true,
	"argocd.argoproj.io/hook":               true,
	"argocd.argoproj.io/sync-options":       true,
	"argocd.argoproj.io/tracking-id":        true,
	"argocd.argoproj.io/instance":           true,
	"kustomize.toolkit.fluxcd.io/force":     true,
	"kustomize.toolkit.fluxcd.io/reconcile": true,
	"kustomize.toolkit.fluxcd.io/ssa":       true,
}

const ownAnnotations = "sartor.sartorproj.io/"

// withMetadata adds the type and the metadata of obj to content.
func withMetadata(obj *unstructured.Unstructured, content map[string]any) map[string]any {
	source, _ := obj.Object["metadata"].(map[string]any)
	metadata := map[string]any{}
	for _, f := range []string{
		"name", "namespace", "uid", "labels", "ownerReferences", "generation", "creationTimestamp", "deletionTimestamp",
	} {
		if v := source[f]; v != nil {
			metadata[f] = v
		}
	}
	kept := map[string]any{}
	for k, v := range obj.GetAnnotations() {
		if annotations[k] || strings.HasPrefix(k, ownAnnotations) {
			kept[k] = v
		}
	}
	if len(kept) > 0 {
		metadata["annotations"] = kept
	}
	content["apiVersion"], content["kind"], content["metadata"] = obj.GetAPIVersion(), obj.GetKind(), metadata
	return content
}

// copyFields adds the values at the paths, which are fields separated by dots.
func copyFields(dst, src map[string]any, paths ...string) {
	for _, p := range paths {
		fields := strings.Split(p, ".")
		v, found, err := unstructured.NestedFieldNoCopy(src, fields...)
		if err != nil || !found || v == nil {
			continue
		}
		_ = unstructured.SetNestedField(dst, runtime.DeepCopyJSONValue(v), fields...)
	}
}

func fields(paths ...string) func(*unstructured.Unstructured) reduced {
	return func(obj *unstructured.Unstructured) reduced {
		out := map[string]any{}
		copyFields(out, obj.Object, paths...)
		return reduced{content: out}
	}
}

// changing is fields with parts that change all the time.
func changing(volatile []string, paths ...string) func(*unstructured.Unstructured) reduced {
	keep := fields(append(slices.Clone(paths), volatile...)...)
	return func(obj *unstructured.Unstructured) reduced {
		r := keep(obj)
		r.volatile = volatile
		return r
	}
}

// variables are the environment variables with memory settings that only an
// operator reads, with their runtimes.
type variables map[string][]runtimecap.Runtime

// workload reduces a Deployment, StatefulSet or DaemonSet.
func (v variables) workload(obj *unstructured.Unstructured) reduced {
	out := map[string]any{}
	copyFields(out, obj.Object, "spec.replicas", "spec.selector",
		"status.observedGeneration", "status.replicas", "status.updatedReplicas", "status.readyReplicas",
		"status.currentRevision", "status.updateRevision",
		"status.desiredNumberScheduled", "status.updatedNumberScheduled", "status.numberReady")
	r := reduced{content: out, volatile: []string{fieldStatus}}
	r.state = rolling(obj.Object)
	spec, _, _ := unstructured.NestedMap(obj.Object, fieldSpec, fieldTemplate, fieldSpec)
	if spec == nil {
		return r
	}
	_ = unstructured.SetNestedMap(out, targetkind.ReducePodSpec(spec), fieldSpec, fieldTemplate, fieldSpec)
	r.memory = v.podMemory(spec, "spec.template.spec", metav1.GetControllerOf(obj) != nil)
	return r
}

// rolling reports whether pods are being replaced, in the way package workload
// does. A change of it is worth sending at once, that of a count is not.
func rolling(obj map[string]any) bool {
	number := func(path ...string) int64 {
		n, _, _ := unstructured.NestedInt64(obj, path...)
		return n
	}
	revision := func(field string) string {
		s, _, _ := unstructured.NestedString(obj, fieldStatus, field)
		return s
	}
	observed, known, _ := unstructured.NestedInt64(obj, fieldStatus, "observedGeneration")
	return known && observed < number("metadata", "generation") ||
		number(fieldStatus, "updatedReplicas") < number(fieldStatus, "replicas") ||
		number(fieldStatus, "updatedNumberScheduled") < number(fieldStatus, "desiredNumberScheduled") ||
		revision("currentRevision") != revision("updateRevision")
}

// podMemory returns the memory settings of the containers of a PodSpec. generated
// is true when an operator made it.
func (v variables) podMemory(spec map[string]any, path string, generated bool) []*agentv1.ContainerMemory {
	var pod corev1.PodSpec
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(spec, &pod); err != nil {
		return nil
	}
	var out []*agentv1.ContainerMemory
	for _, list := range []struct {
		field      string
		containers []corev1.Container
	}{{"containers", pod.Containers}, {"initContainers", pod.InitContainers}} {
		for _, c := range list.containers {
			if m := v.memory(c, path+"."+list.field+"[name="+c.Name+"]", generated); m != nil {
				out = append(out, m)
			}
		}
	}
	return out
}

// memory returns the memory settings of a container, or nil if it has none.
func (v variables) memory(c corev1.Container, path string, generated bool) *agentv1.ContainerMemory {
	found := runtimecap.Detect(c)
	out := &agentv1.ContainerMemory{Path: path, Effective: caps(found.Caps), Warnings: found.WithoutValues}
	if generated {
		for _, e := range c.Env {
			read := make([]*agentv1.MemoryCap, 0, len(v[e.Name]))
			var warnings []string
			for _, r := range v[e.Name] {
				set := runtimecap.Parse(r, e.Value, "env "+e.Name)
				read = append(read, caps(set.Caps)...)
				warnings = append(warnings, set.WithoutValues...)
			}
			out.Variables = append(out.Variables, read...)
			if len(read) == 0 { // Otherwise they are from the wrong runtime.
				out.Warnings = append(out.Warnings, warnings...)
			}
		}
	}
	if len(out.Effective)+len(out.Variables)+len(out.Warnings) == 0 {
		return nil
	}
	return out
}

func caps(list []runtimecap.Cap) []*agentv1.MemoryCap {
	out := make([]*agentv1.MemoryCap, 0, len(list))
	for _, c := range list {
		out = append(out, &agentv1.MemoryCap{Runtime: string(c.Runtime), Setting: c.Setting, Source: c.Source, Bytes: c.Bytes})
	}
	return out
}

// target reduces a resource with a target kind definition.
func (v variables) target(d *targetkind.Definition) func(*unstructured.Unstructured) reduced {
	return func(obj *unstructured.Unstructured) reduced {
		out := d.Reduce(obj)
		copyFields(out, obj.Object, "spec.suspend", "status.replicas", "status.updatedReplicas")
		r := reduced{content: out, volatile: []string{fieldStatus}, state: rolling(obj.Object)}
		views, err := d.View(obj)
		if err != nil {
			return r // Whoever reads the reduced object gets the error too.
		}
		for _, view := range views {
			for _, c := range view.Containers {
				path := strings.TrimSuffix(c.Fields.Resources.String(), ".resources")
				if m := v.memory(c.Container, path, false); m != nil {
					r.memory = append(r.memory, m)
				}
			}
		}
		return r
	}
}

// intermediate reduces an object that an operator creates between its resource
// and the pods.
func (v variables) intermediate(i targetkind.Intermediate) func(*unstructured.Unstructured) reduced {
	return func(obj *unstructured.Unstructured) reduced {
		r := reduced{content: i.Reduce(obj)}
		specs, err := i.PodSpecs(obj)
		if err != nil || len(specs) == 0 {
			return r
		}
		path := i.Pods.String() + "[0].spec.containers"
		for _, c := range specs[0].Containers {
			if m := v.memory(c, path+"[name="+c.Name+"]", true); m != nil {
				r.memory = append(r.memory, m)
			}
		}
		return r
	}
}

// scaledObject leaves out what triggers have in their metadata: addresses,
// queries, and sometimes credentials.
func scaledObject(obj *unstructured.Unstructured) reduced {
	out := map[string]any{}
	copyFields(out, obj.Object, "spec.scaleTargetRef", "spec.pollingInterval", "spec.cooldownPeriod", "spec.initialCooldownPeriod",
		"spec.minReplicaCount", "spec.idleReplicaCount", "spec.maxReplicaCount", "spec.fallback",
		"spec.advanced.restoreToOriginalReplicaCount", "spec.advanced.horizontalPodAutoscalerConfig", "spec.advanced.scalingModifiers",
		"status.hpaName", "status.conditions", "status.pausedReplicaCount", "status.scaleTargetKind")
	triggers, _, _ := unstructured.NestedSlice(obj.Object, fieldSpec, "triggers")
	if triggers != nil {
		list := make([]any, 0, len(triggers))
		for _, t := range triggers {
			t, _ := t.(map[string]any)
			kept := map[string]any{}
			copyFields(kept, t, "type", "name", "metricType", "useCachedMetrics")
			if t["type"] == "cpu" || t["type"] == "memory" {
				copyFields(kept, t, "metadata.type", "metadata.value", "metadata.containerName")
			}
			if t["name"] == agentlink.ForecastTrigger {
				copyFields(kept, t, "metadata.url") // It is Sartor's.
			}
			list = append(list, kept)
		}
		_ = unstructured.SetNestedSlice(out, list, fieldSpec, "triggers")
	}
	return reduced{content: out, volatile: []string{fieldStatus}}
}

// flux keeps what package owner reads of a HelmRelease or Kustomization.
func flux(obj *unstructured.Unstructured) reduced {
	out := map[string]any{}
	copyFields(out, obj.Object, "spec.suspend")
	if config, _, _ := unstructured.NestedMap(obj.Object, fieldSpec, "kubeConfig"); config != nil {
		_ = unstructured.SetNestedMap(out, map[string]any{}, fieldSpec, "kubeConfig")
	}
	if sources, _, _ := unstructured.NestedSlice(obj.Object, fieldSpec, "valuesFrom"); sources != nil {
		list := make([]any, 0, len(sources))
		for _, s := range sources {
			kept := map[string]any{}
			if s, ok := s.(map[string]any); ok {
				copyFields(kept, s, "targetPath")
			}
			list = append(list, kept)
		}
		_ = unstructured.SetNestedSlice(out, list, fieldSpec, "valuesFrom")
	}
	conditions, _, _ := unstructured.NestedSlice(obj.Object, fieldStatus, "conditions")
	for _, c := range conditions {
		if c, ok := c.(map[string]any); ok && c["type"] == "Ready" {
			// The message can have values of the release.
			kept := map[string]any{}
			copyFields(kept, c, "type", "status", "reason")
			_ = unstructured.SetNestedSlice(out, []any{kept}, fieldStatus, "conditions")
		}
	}
	return reduced{content: out}
}

// withoutVolatile returns what a change of is worth sending at once.
func (r reduced) withoutVolatile() map[string]any {
	out := maps.Clone(r.content)
	for _, f := range r.volatile {
		delete(out, f)
	}
	out["state"] = r.state
	return out
}
