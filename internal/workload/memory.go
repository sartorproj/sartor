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

package workload

import (
	"context"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// MemoryReader is a client.Reader whose objects lack the environment, the command
// and the arguments of containers, but which knows what these say about memory.
type MemoryReader interface {
	Memory(ctx context.Context, gk schema.GroupKind, key client.ObjectKey) (Memory, error)
}

// Memory has the settings of the containers of an object by their place in it,
// such as spec.template.spec.containers[name=app].
type Memory map[string]ContainerMemory

// ContainerMemory is what a container sets for the memory of its runtime.
type ContainerMemory struct {
	// Set is what runtimecap.Detect found.
	Set runtimecap.Result
	// Variables are the settings that only an operator reads.
	Variables []runtimecap.Cap
}

// variable returns the setting of a runtime that has this source.
func (m ContainerMemory) variable(runtime, source string) []runtimecap.Cap {
	i := slices.IndexFunc(m.Variables, func(c runtimecap.Cap) bool { return c.Source == source && string(c.Runtime) == runtime })
	if i < 0 {
		return nil
	}
	return m.Variables[i : i+1]
}

// container returns the settings of a container of the PodSpec at path.
func (m Memory) container(path, name string) ContainerMemory {
	if found, ok := m[path+".containers[name="+name+"]"]; ok {
		return found
	}
	return m[path+".initContainers[name="+name+"]"]
}

// templatePath is where a Deployment, StatefulSet or DaemonSet has its PodSpec.
const templatePath = "spec.template.spec"

// memoryOf returns nil when the objects of the Reader have all settings themselves.
func (r Reader) memoryOf(ctx context.Context, gk schema.GroupKind, namespace, name string) (Memory, error) {
	reader, ok := r.Reader.(MemoryReader)
	if !ok {
		return nil, nil
	}
	return reader.Memory(ctx, gk, types.NamespacedName{Namespace: namespace, Name: name})
}

// workloadMemory returns the settings of a Deployment, StatefulSet or DaemonSet
// by container.
func (r Reader) workloadMemory(ctx context.Context, namespace string, w metricsapi.Workload) (map[string]runtimecap.Result, error) {
	memory, err := r.memoryOf(ctx, schema.GroupKind{Group: appsGroup, Kind: w.Kind}, namespace, w.Name)
	if err != nil || len(memory) == 0 {
		return nil, err
	}
	out := map[string]runtimecap.Result{}
	for path, m := range memory {
		_, name, _ := strings.Cut(path, "[name=")
		out[strings.TrimSuffix(name, "]")] = m.Set
	}
	return out, nil
}

// targetMemory returns what tells the settings of a container: those of the
// workload that an operator generated, else of the one with the pod template,
// else of the resource.
func (r Reader) targetMemory(
	ctx context.Context, t *Target, v *targetkind.ComponentView, generated []generatedWorkload,
) (func(targetkind.ContainerView) ContainerMemory, error) {
	gk, name, path := t.Definition.GroupKind(), t.ID.Name, ""
	switch {
	case len(generated) > 0:
		name = generated[0].name
		if kind, ok := r.TargetKinds.Intermediate(v.CreatedBy); ok {
			gk, path = kind.GroupKind(), kind.Pods.String()+"[0].spec"
		} else {
			gk, path = schema.GroupKind{Group: appsGroup, Kind: v.CreatedBy}, templatePath
		}
	case v.Template != nil:
		gk, name, path = schema.GroupKind{Group: appsGroup, Kind: v.Template.Kind}, v.Template.Name, templatePath
	}
	memory, err := r.memoryOf(ctx, gk, t.ID.Namespace, name)
	return func(c targetkind.ContainerView) ContainerMemory {
		if path == "" {
			return memory[strings.TrimSuffix(c.Fields.Resources.String(), ".resources")]
		}
		return memory.container(path, c.Name)
	}, err
}
