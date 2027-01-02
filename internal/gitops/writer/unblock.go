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
	"errors"
	"fmt"
	"slices"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Unblock changes what keeps pods on their node.
type Unblock struct {
	// Group, Kind, Namespace and Name are those of the object in the manifest.
	Group, Kind, Namespace, Name string
	// Elsewhere says that the file isn't next to the one of the workload. A manifest there has to say
	// its namespace, because it can be of somebody else.
	Elsewhere bool
	// Annotation is one of the pods of a workload, which gets Value, or goes when that is empty.
	Annotation, Value string
	// OneAtATime makes a PodDisruptionBudget allow that one pod is away.
	OneAtATime bool
}

const (
	minAvailableKey   = "minAvailable"
	maxUnavailableKey = "maxUnavailable"
	metadataKey       = "metadata"
	annotationsKey    = "annotations"
)

// SetUnblock changes the manifest of one object, and nothing else. The content stays the same when it
// is like that already.
func SetUnblock(content []byte, u Unblock) ([]byte, error) {
	f, doc, err := u.find(content)
	if err != nil {
		return nil, err
	}
	if u.OneAtATime {
		err = f.allowOne(doc)
	} else {
		err = f.annotatePods(doc, u)
	}
	if err != nil {
		return nil, err
	}
	out, err := f.render()
	if err != nil {
		return nil, err
	}
	// Anchors and merge keys can have the old value come back from elsewhere.
	_, doc, err = u.find(out)
	if err != nil {
		return nil, err
	}
	if !u.done(doc) {
		return nil, errors.New("the file sets this in another place too, for example with a YAML anchor")
	}
	return out, nil
}

func (u Unblock) find(content []byte) (*yamlFile, *yaml.Node, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, nil, err
	}
	var found *yaml.Node
	for i := range f.docs {
		doc, err := f.rootMapping(i)
		if err != nil || !documentMatches(doc, ManifestTarget{Kind: u.Kind, Name: u.Name}) || !namespaceMatches(doc, u.Namespace) {
			continue
		}
		if gv, err := schema.ParseGroupVersion(scalarValue(findKey(doc, "apiVersion"))); err != nil || gv.Group != u.Group {
			continue
		}
		if u.Elsewhere && scalarValue(findKey(findKey(doc, metadataKey), "namespace")) == "" {
			return nil, nil, fmt.Errorf("%s %s doesn't say its namespace, and the file isn't next to the one of the workload, so it can be of another namespace", u.Kind, u.Name)
		}
		if found != nil {
			return nil, nil, fmt.Errorf("the file has %s %s more than once", u.Kind, u.Name)
		}
		found = doc
	}
	if found == nil {
		return nil, nil, fmt.Errorf("the file has no %s %s", u.Kind, u.Name)
	}
	return f, found, nil
}

func (u Unblock) done(doc *yaml.Node) bool {
	spec := readKey(doc, "spec")
	if u.OneAtATime {
		return readKey(spec, minAvailableKey) == nil && scalarValue(readKey(spec, maxUnavailableKey)) == "1"
	}
	return scalarValue(readKey(readKey(readKey(readKey(spec, "template"), metadataKey), annotationsKey), u.Annotation)) == u.Value
}

func (f *yamlFile) allowOne(doc *yaml.Node) error {
	spec := findKey(doc, "spec")
	if spec == nil || spec.Kind != yaml.MappingNode {
		return errors.New("the PodDisruptionBudget has no spec in the file")
	}
	for _, key := range []string{minAvailableKey, maxUnavailableKey} {
		if v := scalarValue(findKey(spec, key)); hasVariable(v) {
			return variableError(key, v)
		}
	}
	least := findKeyIndex(spec, minAvailableKey)
	most := findKeyIndex(spec, maxUnavailableKey)
	switch {
	case least >= 0 && most < 0:
		f.renameKey(spec, minAvailableKey, maxUnavailableKey)
	case least >= 0:
		f.removeKey(spec, minAvailableKey)
	}
	if most >= 0 || least >= 0 {
		// A text such as "100%" is replaced too, and 1 without quotes is a number.
		f.setNumber(spec, maxUnavailableKey, "1")
		return nil
	}
	return errors.New("the PodDisruptionBudget has neither minAvailable nor maxUnavailable in the file")
}

// setNumber replaces a value, which can have been a text.
func (f *yamlFile) setNumber(mapping *yaml.Node, key, value string) {
	i := findKeyIndex(mapping, key)
	old := mapping.Content[i+1]
	if old.Kind == yaml.ScalarNode && old.Style == 0 {
		f.setScalar(mapping, key, value)
		return
	}
	n := newNumber(value)
	n.LineComment = old.LineComment
	f.reformat = true
	mapping.Content[i+1] = n
}

func (f *yamlFile) annotatePods(doc *yaml.Node, u Unblock) error {
	template := findKey(findKey(doc, "spec"), "template")
	if template == nil || template.Kind != yaml.MappingNode {
		return fmt.Errorf("the file has no pod template for %s %s", u.Kind, u.Name)
	}
	meta := findKey(template, metadataKey)
	annotations := findKey(meta, annotationsKey)
	old := findKey(annotations, u.Annotation)
	if v := scalarValue(old); hasVariable(v) {
		return variableError(u.Annotation, v)
	}
	if u.Value != "" {
		meta, err := f.ensureMapping(template, metadataKey)
		if err != nil {
			return err
		}
		if annotations, err = f.ensureMapping(meta, annotationsKey); err != nil {
			return err
		}
		if old != nil {
			f.setText(annotations, u.Annotation, u.Value)
			return nil
		}
		f.structural = true
		value := newText(u.Value)
		value.Style = yaml.DoubleQuotedStyle
		annotations.Content = append(annotations.Content, newText(u.Annotation), value)
		return nil
	}
	switch {
	case old == nil:
		return fmt.Errorf("the pod template of %s %s in the file doesn't have the annotation %s, so something else sets it", u.Kind, u.Name, u.Annotation)
	case len(annotations.Content) > 2:
		f.removeKey(annotations, u.Annotation)
	case len(meta.Content) > 2:
		f.removeKey(meta, annotationsKey)
	case slices.Contains(template.Content, meta):
		f.removeKey(template, metadataKey)
	}
	return nil
}
