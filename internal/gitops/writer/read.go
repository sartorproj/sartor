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
	"strings"

	"gopkg.in/yaml.v3"
)

// ReadContainers returns the requests and limits of the workload's containers
// in a manifest or a Kustomize patch, by container name.
func ReadContainers(content []byte, target ManifestTarget) (map[string]ResourceUpdate, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	containers, err := findTargetContainers(f, target)
	if err != nil {
		return nil, err
	}
	out := map[string]ResourceUpdate{}
	for _, c := range containers.Content {
		if name := scalarValue(findKey(c, "name")); name != "" {
			out[name] = readResources(name, findKey(c, resourcesKey))
		}
	}
	return out, nil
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
	for part := range strings.SplitSeq(valuePath, ".") {
		node = findKey(node, part)
	}
	return readResources("", node), nil
}

func readResources(name string, resources *yaml.Node) ResourceUpdate {
	read := func(section string) *ResourceValues {
		values := findKey(resources, section)
		return &ResourceValues{CPU: parseQuantity(findKey(values, resourceCPU)), Memory: parseQuantity(findKey(values, resourceMemory))}
	}
	return ResourceUpdate{ContainerName: name, Requests: read("requests"), Limits: read("limits")}
}
