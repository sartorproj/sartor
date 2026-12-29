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

package targetkind

import (
	"embed"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/json"
	"sigs.k8s.io/yaml"
)

//go:embed presets/*.yaml
var presetFiles embed.FS

// Presets returns the built-in definitions, sorted by name. The result is
// shared and must not be modified.
var Presets = sync.OnceValue(func() []Set {
	files, err := presetFiles.ReadDir("presets")
	if err != nil {
		panic(err)
	}
	sets := make([]Set, 0, len(files))
	for _, f := range files {
		data, err := presetFiles.ReadFile(path.Join("presets", f.Name()))
		if err != nil {
			panic(err)
		}
		var s Set
		if err := unmarshal(data, &s); err != nil {
			panic(fmt.Errorf("preset %s: %w", f.Name(), err))
		}
		if err := s.validate(); err != nil {
			panic(fmt.Errorf("preset %s: %w", f.Name(), err))
		}
		sets = append(sets, s)
	}
	return sets
})

// Config is the user's part of the definitions. The zero value enables every
// preset.
type Config struct {
	// Presets switches presets off by name.
	Presets map[string]PresetConfig `json:"presets,omitempty"`
	// Definitions add target kinds. One for the kind of a preset replaces the
	// preset's definition of that kind; the preset's other kinds stay.
	Definitions []Set `json:"definitions,omitempty"`
}

// PresetConfig configures a preset.
type PresetConfig struct {
	// Enabled defaults to true.
	Enabled *bool `json:"enabled,omitempty"`
}

// Load returns the registry for the configuration in a file, or that with every
// preset when there is none.
func Load(file string) (*Registry, error) {
	if file == "" {
		return New(Config{})
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("target kinds: %w", err)
	}
	c, err := ParseConfig(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	r, err := New(c)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return r, nil
}

// ConfigFlag and ConfigFlagUsage describe the flag with the file for Load, which
// every binary has.
const (
	ConfigFlag      = "target-kinds-config"
	ConfigFlagUsage = "YAML `file` that turns off presets of target kinds or adds definitions; see docs/target-kinds.md. " +
		"It is read once at start. Without it, every preset is on."
)

// ParseConfig reads a configuration in YAML or JSON. Unknown fields are errors.
func ParseConfig(data []byte) (Config, error) {
	var c Config
	if err := unmarshal(data, &c); err != nil {
		return Config{}, fmt.Errorf("target kinds: %w", err)
	}
	return c, nil
}

// unmarshal is strict like the Kubernetes API: field names are case-sensitive.
func unmarshal(data []byte, into any) error {
	data, err := yaml.YAMLToJSONStrict(data)
	if err != nil {
		return err
	}
	strict, err := json.UnmarshalStrict(data, into)
	return errors.Join(append(strict, err)...)
}

// Definition is a target kind and where it was defined.
type Definition struct {
	Kind
	// Set is the name of the preset or of the user's definition.
	Set string
	// Preset is true for a built-in definition.
	Preset bool
}

// Registry holds the target kinds that are in use. It is safe for concurrent use.
type Registry struct {
	definitions map[schema.GroupKind]*Definition
	// between are the kinds that are only read to follow owners.
	between map[schema.GroupKind]Object
	// intermediates are the entries of between that come from a Set, and
	// podLists the fields with their pods.
	intermediates map[schema.GroupKind]*Definition
	podLists      map[schema.GroupKind]Path
	disabled      []*Definition
}

// New returns the registry for the presets and the user's configuration.
func New(c Config) (*Registry, error) {
	r := &Registry{
		definitions: map[schema.GroupKind]*Definition{},
		between: map[schema.GroupKind]Object{
			{Group: groupApps, Kind: kindReplicaSet}: {Group: groupApps, Kind: kindReplicaSet, Resource: "replicasets", Versions: []string{"v1"}},
			{Group: groupBatch, Kind: kindJob}:       {Group: groupBatch, Kind: kindJob, Resource: "jobs", Versions: []string{"v1"}},
		},
		intermediates: map[schema.GroupKind]*Definition{},
		podLists:      map[schema.GroupKind]Path{},
	}
	for kind, resource := range map[string]string{kindDeployment: "deployments", kindStatefulSet: "statefulsets", kindDaemonSet: "daemonsets"} {
		o := Object{Group: groupApps, Kind: kind, Resource: resource, Versions: []string{"v1"}}
		r.between[o.GroupKind()] = o
	}

	var errs []error
	names := make([]string, 0, len(Presets()))
	for i := range Presets() {
		s := &Presets()[i]
		names = append(names, s.Name)
		if enabled := c.Presets[s.Name].Enabled; enabled != nil && !*enabled {
			for _, k := range s.Kinds {
				r.disabled = append(r.disabled, &Definition{Kind: k, Set: s.Name, Preset: true})
			}
			continue
		}
		r.add(s, true)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Presets)) {
		if !slices.Contains(names, name) {
			errs = append(errs, fmt.Errorf("presets.%s: there is no such preset; the presets are %s", name, strings.Join(names, ", ")))
		}
	}

	definedBy := map[schema.GroupKind]int{}
	for i := range c.Definitions {
		s := &c.Definitions[i]
		field := fmt.Sprintf("definitions[%d]", i)
		if err := s.validate(); err != nil {
			errs = appendAt(errs, field, err)
			continue
		}
		for _, k := range s.Kinds {
			if first, ok := definedBy[k.GroupKind()]; ok {
				errs = append(errs, fmt.Errorf("%s: %s is already defined in definitions[%d]", field, k.GroupKind(), first))
			}
			definedBy[k.GroupKind()] = i
		}
		r.add(s, false)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("target kinds: %w", err)
	}
	return r, nil
}

func (r *Registry) add(s *Set, preset bool) {
	for _, o := range s.Intermediates {
		r.between[o.GroupKind()] = o.Object
		r.intermediates[o.GroupKind()] = &Definition{Kind: Kind{Object: o.Object}, Set: s.Name, Preset: preset}
		r.podLists[o.GroupKind()] = o.Pods
	}
	for _, k := range s.Kinds {
		r.definitions[k.GroupKind()] = &Definition{Kind: k, Set: s.Name, Preset: preset}
	}
}

// Lookup returns the definition of a kind, or nil when it has none or its
// preset is disabled.
func (r *Registry) Lookup(gk schema.GroupKind) *Definition { return r.definitions[gk] }

// LookupKind returns the definitions of all API groups for a kind, sorted by
// group.
func (r *Registry) LookupKind(kind string) []*Definition {
	return slices.DeleteFunc(r.Definitions(), func(d *Definition) bool { return d.Kind.Kind != kind })
}

// Definitions returns the definitions in use, sorted by group and kind.
func (r *Registry) Definitions() []*Definition { return sorted(maps.Values(r.definitions)) }

// Disabled returns the disabled preset that defines a kind, or "".
func (r *Registry) Disabled(gk schema.GroupKind) string {
	for _, d := range r.disabled {
		if d.GroupKind() == gk && r.Lookup(gk) == nil {
			return d.Set
		}
	}
	return ""
}

// Intermediate returns the intermediate kind with the name, which PodSource
// refers to.
func (r *Registry) Intermediate(kind string) (Intermediate, bool) {
	for gk, d := range r.intermediates {
		if gk.Kind == kind {
			return Intermediate{Object: d.Object, Pods: r.podLists[gk]}, true
		}
	}
	return Intermediate{}, false
}

// PodSpecs returns the specs of the pods that an object of the kind creates; nil
// when the definition doesn't say where they are.
func (i Intermediate) PodSpecs(obj *unstructured.Unstructured) ([]corev1.PodSpec, error) {
	pods, err := i.Pods.list(obj.Object, nil)
	if err != nil {
		return nil, err
	}
	out := make([]corev1.PodSpec, 0, len(pods))
	for _, p := range pods {
		var pod corev1.PodTemplateSpec
		m, ok := p.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: %w: want a list of pods", i.Pods, errWrongType)
		}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(map[string]any{"spec": m["spec"]}, &pod); err != nil {
			return nil, fmt.Errorf("%s: %w", i.Pods, err)
		}
		out = append(out, pod.Spec)
	}
	return out, nil
}

func sorted(seq func(func(*Definition) bool)) []*Definition {
	return slices.SortedFunc(seq, func(a, b *Definition) int {
		return strings.Compare(a.GroupKind().String(), b.GroupKind().String())
	})
}
