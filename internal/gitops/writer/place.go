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
	"slices"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/targetkind"
)

// placeEditor changes values at places of one document. It refuses a place
// that YAML anchors share with others, because those would change too.
type placeEditor struct {
	file *yamlFile
	root *yaml.Node
	// shared are the nodes that are used in several places of the document.
	shared map[*yaml.Node]bool
	// mayAdd reports whether the item at p[i], which is missing in its list, can
	// be added. Without it, every item can.
	mayAdd func(p targetkind.Place, i int) error
}

// write sets the values of an update in the resources at a place.
func (e *placeEditor) write(resources targetkind.Place, u ResourceUpdate) error {
	return u.each(func(section, key string, q *resource.Quantity) error {
		return e.setLeaf(slices.Concat(resources, targetkind.Place{{Field: section}}), key, q)
	})
}

// each calls f for the values an update has.
func (u ResourceUpdate) each(f func(section, key string, q *resource.Quantity) error) error {
	for _, section := range sections {
		for _, key := range []string{resourceCPU, resourceMemory} {
			if q := pick(u.section(section), key); q != nil {
				if err := f(section, key, q); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (e *placeEditor) setLeaf(parent targetkind.Place, key string, q *resource.Quantity) error {
	node, err := e.ensure(parent)
	if err != nil {
		return err
	}
	if _, err := e.at(slices.Concat(parent, targetkind.Place{{Field: key}})); err != nil {
		return err
	}
	e.file.setScalar(node, key, q.String())
	return nil
}

// at returns the node at a place, or nil when it is not there or null.
func (e *placeEditor) at(p targetkind.Place) (*yaml.Node, error) {
	if len(p) == 0 {
		return nil, nil
	}
	cur := e.root
	for i, s := range p {
		var next *yaml.Node
		if s.Item {
			next = itemAt(cur, s)
		} else {
			next = findKey(cur, s.Field)
			if next == nil && inMergeKey(cur, s.Field, map[*yaml.Node]bool{}) {
				return nil, fmt.Errorf("%s comes from a YAML merge key (<<), so a change would affect other places too. Write it out in the file", p[:i+1])
			}
		}
		if next == nil || next.Kind == yaml.ScalarNode && next.Tag == tagNull {
			return nil, nil
		}
		if next.Kind == yaml.AliasNode {
			return nil, fmt.Errorf("%s is the YAML alias *%s, so a change would affect other places too. Write it out in the file", p[:i+1], next.Value)
		}
		if e.shared[next] {
			return nil, fmt.Errorf("%s is used in other places of the file as *%s, so a change would affect them too. Write it out in the file", p[:i+1], next.Anchor)
		}
		cur = next
	}
	return cur, nil
}

// ensure returns the mapping at a place and creates what is missing.
func (e *placeEditor) ensure(p targetkind.Place) (*yaml.Node, error) {
	cur := e.root
	for i, s := range p {
		// This also refuses what can't be changed.
		next, err := e.at(p[:i+1])
		if err != nil {
			return nil, err
		}
		if next != nil {
			if next.Kind == yaml.ScalarNode && hasVariable(next.Value) {
				return nil, variableError(p[:i+1].String(), next.Value)
			}
			cur = next
			continue
		}
		if !s.Item && cur.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%s is not a mapping, so it can't have %s", placeName(p[:i]), s.Field)
		}
		switch {
		case !s.Item && i+1 < len(p) && p[i+1].Item:
			if err := e.checkAdd(p, i+1); err != nil {
				return nil, err
			}
			cur, err = e.file.ensureSequence(cur, s.Field)
		case !s.Item:
			cur, err = e.file.ensureMapping(cur, s.Field)
		default:
			if err := e.checkAdd(p, i); err != nil {
				return nil, err
			}
			if cur.Kind != yaml.SequenceNode {
				return nil, fmt.Errorf("%s is not a list", placeName(p[:i]))
			}
			item := &yaml.Node{Kind: yaml.MappingNode, Tag: tagMap}
			e.file.markStructural(cur)
			e.file.setScalar(item, nameKey, s.Name)
			cur.Content = append(cur.Content, item)
			cur = item
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p[:i+1], err)
		}
	}
	if cur.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s is not a mapping", placeName(p))
	}
	return cur, nil
}

func (e *placeEditor) checkAdd(p targetkind.Place, i int) error {
	if e.mayAdd == nil {
		return nil
	}
	return e.mayAdd(p, i)
}

func placeName(p targetkind.Place) string {
	if len(p) == 0 {
		return "the document"
	}
	return p.String()
}
