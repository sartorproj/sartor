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

package writer

import (
	"fmt"
	"maps"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/targetkind"
)

// ReadContainers returns the requests and limits of the workload's containers
// and init containers in a manifest or a Kustomize patch, by container name.
func ReadContainers(content []byte, target ManifestTarget) (map[string]ResourceUpdate, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	if target.Definition != nil {
		r, err := findDefined(f, target, false)
		if err != nil {
			return nil, err
		}
		return r.read(), nil
	}
	spec, err := findTargetPodSpec(f, target)
	if err != nil {
		return nil, err
	}
	return readPodSpec(spec), nil
}

func readPodSpec(spec *yaml.Node) map[string]ResourceUpdate {
	out := readContainers(readKey(spec, containersKey))
	maps.Copy(out, readContainers(readKey(spec, initContainersKey)))
	return out
}

func readContainers(list *yaml.Node) map[string]ResourceUpdate {
	out := map[string]ResourceUpdate{}
	if list = followed(list); list == nil {
		return out
	}
	for _, c := range list.Content {
		if name := scalarValue(readKey(c, "name")); name != "" {
			out[name] = readResources(name, readKey(c, resourcesKey))
		}
	}
	return out
}

// readKey is findKey for those who only read: it follows aliases and merge keys.
func readKey(mapping *yaml.Node, key string) *yaml.Node {
	return mergedValue(mapping, key, map[*yaml.Node]bool{})
}

// mergedValue looks at every mapping once: they can merge each other, and the same one many times.
func mergedValue(mapping *yaml.Node, key string, seen map[*yaml.Node]bool) *yaml.Node {
	mapping = followed(mapping)
	if mapping == nil || seen[mapping] {
		return nil
	}
	seen[mapping] = true
	if v := followed(findKey(mapping, key)); v != nil {
		return v
	}
	merged := followed(findKey(mapping, mergeKey))
	if merged == nil {
		return nil
	}
	sources := []*yaml.Node{merged}
	if merged.Kind == yaml.SequenceNode {
		sources = merged.Content
	}
	// The first one that has the key counts.
	for _, s := range sources {
		if v := mergedValue(s, key, seen); v != nil {
			return v
		}
	}
	return nil
}

// ReadHelmValues returns the requests and limits at valuePath of a Helm values
// file; they are empty when the path does not exist.
func ReadHelmValues(content []byte, valuePath string) (ResourceUpdate, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return ResourceUpdate{}, err
	}
	node, err := f.rootMapping(0)
	if err != nil {
		return ResourceUpdate{}, fmt.Errorf("failed to read the values: %w", err)
	}
	steps, err := valueSteps(valuePath)
	if err != nil {
		return ResourceUpdate{}, err
	}
	for _, s := range steps {
		node = readStep(node, s)
	}
	return readResources("", node), nil
}

// readStep is stepInto for those who only read.
func readStep(n *yaml.Node, s targetkind.PlaceStep) *yaml.Node {
	if s.Item {
		return followed(itemAt(followed(n), s))
	}
	return readKey(n, s.Field)
}

func readResources(name string, resources *yaml.Node) ResourceUpdate {
	out := ResourceUpdate{ContainerName: name}
	read := func(section string) *ResourceValues {
		quantity := func(res string) *resource.Quantity {
			n := readKey(readKey(resources, section), res)
			q := parseQuantity(n)
			if q == nil && n != nil && n.Tag != tagNull && (n.Kind != yaml.ScalarNode || n.Value != "") {
				if out.Unreadable == nil {
					out.Unreadable = map[string]error{}
				}
				out.Unreadable[section+"."+res] = unreadable(section+"."+res, n)
			}
			return q
		}
		return &ResourceValues{CPU: quantity(resourceCPU), Memory: quantity(resourceMemory)}
	}
	out.Requests, out.Limits = read("requests"), read("limits")
	return out
}

func unreadable(field string, n *yaml.Node) error {
	if hasVariable(n.Value) {
		return variableError(field[strings.Index(field, ".")+1:], n.Value)
	}
	return fmt.Errorf("the value of %s is %q, which isn't a quantity", field, n.Value)
}
