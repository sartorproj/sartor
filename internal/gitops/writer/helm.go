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

	"github.com/sartorproj/sartor/internal/targetkind"
)

// HelmWriter updates Helm values.yaml files.
type HelmWriter struct{}

// NewHelmWriter creates a new HelmWriter.
func NewHelmWriter() *HelmWriter {
	return &HelmWriter{}
}

// UpdateValues updates the resource requests/limits in a Helm values.yaml file.
// valuePath specifies the path to the resources section (e.g., "resources" or "deployment.resources").
// A path can go through a list by the name of an item: "nodeSets[name=data].resources".
// The section holds one container's values, so more than one update is an error.
func (w *HelmWriter) UpdateValues(content []byte, updates []ResourceUpdate, valuePath string) ([]byte, error) {
	if len(updates) > 1 {
		return nil, fmt.Errorf("path %s holds one container's resources, got updates for %d containers", valuePath, len(updates))
	}
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	doc, err := f.rootMapping(0)
	if err != nil {
		return nil, err
	}

	steps, err := valueSteps(valuePath)
	if err != nil {
		return nil, err
	}
	last := len(steps) - 1
	parentNode := doc
	for i, s := range steps[:last] {
		if parentNode = stepInto(parentNode, s); parentNode == nil || parentNode.Kind != yaml.MappingNode && !steps[i+1].Item {
			return nil, fmt.Errorf("path not found: %s", steps[:i+1])
		}
	}

	resourcesKey := steps[last].Field
	if len(updates) == 0 {
		return f.render()
	}

	resourcesNode, err := f.ensureMapping(parentNode, resourcesKey)
	if err != nil {
		return nil, fmt.Errorf("path %s: %w", valuePath, err)
	}
	if err := updateResources(f, resourcesNode, updates[0]); err != nil {
		return nil, err
	}

	return f.render()
}

// valueSteps splits a path in a values file. Keys are taken as they are, unless
// the path goes through a list.
func valueSteps(valuePath string) (targetkind.Place, error) {
	if !strings.Contains(valuePath, "[") {
		var out targetkind.Place
		for part := range strings.SplitSeq(valuePath, ".") {
			out = append(out, targetkind.PlaceStep{Field: part})
		}
		return out, nil
	}
	out, err := targetkind.ParsePlace(valuePath)
	if err == nil && out[len(out)-1].Item {
		err = fmt.Errorf("invalid path %q: it must end with the key of the resources", valuePath)
	}
	return out, err
}

func stepInto(n *yaml.Node, s targetkind.PlaceStep) *yaml.Node {
	if s.Item {
		return itemAt(n, s)
	}
	return findKey(n, s.Field)
}

// UpdateValuesMultiContainer updates the resources of several containers in a
// Helm values.yaml. containerPathMap maps container names to their value paths,
// which can go through a list like the one of UpdateValues. An update without a
// path is an error, and so is a path whose parent is not in the file.
func (w *HelmWriter) UpdateValuesMultiContainer(content []byte, updates []ResourceUpdate, containerPathMap map[string]string) ([]byte, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	doc, err := f.rootMapping(0)
	if err != nil {
		return nil, err
	}
	editor := placeEditor{file: f, root: doc, shared: sharedNodes(doc), mayAdd: noNewItems}
	values := ValuePaths{Containers: containerPathMap}
	for _, u := range updates {
		steps, err := values.steps(u.ContainerName)
		if err != nil {
			return nil, err
		}
		for i := range steps[:len(steps)-1] {
			if n, err := editor.at(steps[:i+1]); err != nil {
				return nil, fmt.Errorf("container %s: %w", u.ContainerName, err)
			} else if n == nil {
				return nil, fmt.Errorf("container %s: path not found: %s", u.ContainerName, steps[:i+1])
			}
		}
		if err := editor.write(steps, u); err != nil {
			return nil, fmt.Errorf("container %s: %w", u.ContainerName, err)
		}
	}
	return f.render()
}

// DetectHelmStructure analyzes a values.yaml to detect the resources structure.
// Returns a map of detected container names to their value paths.
func (w *HelmWriter) DetectHelmStructure(content []byte) (map[string]string, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	doc, err := f.rootMapping(0)
	if err != nil {
		return nil, err
	}

	result := make(map[string]string)

	// Common patterns in Helm charts
	// 1. Top-level resources: "resources"
	// 2. Per-component: "app.resources", "worker.resources"
	// 3. Containers section: "containers.app.resources"

	w.findResourcePaths(doc, "", result)

	return result, nil
}

// findResourcePaths recursively finds all "resources" keys in the YAML structure.
func (w *HelmWriter) findResourcePaths(node *yaml.Node, currentPath string, result map[string]string) {
	if node.Kind != yaml.MappingNode {
		return
	}

	for i := 0; i < len(node.Content)-1; i += 2 {
		keyNode := node.Content[i]
		valueNode := node.Content[i+1]

		if keyNode.Kind != yaml.ScalarNode {
			continue
		}

		key := keyNode.Value
		var newPath string
		if currentPath == "" {
			newPath = key
		} else {
			newPath = currentPath + "." + key
		}

		// Check if this is a resources key
		if key == resourcesKey && valueNode.Kind == yaml.MappingNode {
			// Determine the container name from the path
			containerName := "main"
			if currentPath != "" {
				parts := strings.Split(currentPath, ".")
				containerName = parts[len(parts)-1]
			}
			result[containerName] = newPath
		}

		// Recurse into mapping nodes
		if valueNode.Kind == yaml.MappingNode {
			w.findResourcePaths(valueNode, newPath, result)
		}
	}
}
