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
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/sartorproj/sartor/internal/targetkind"
)

// DefinedOptions configures UpdateDefined.
type DefinedOptions struct {
	RawOptions
	// Patch means that the file is a Kustomize patch. Kustomize merges the
	// fields of a custom resource but replaces its lists, and the resource can
	// have values that the patch doesn't show.
	Patch bool
	// Live holds the requests and limits the containers run with. They are
	// written too when the file sets none, because the defaults of an operator
	// only apply until the first value is set.
	Live map[string]ResourceUpdate
}

// sections are the parts of a ResourceRequirements that are written.
var sections = []string{"requests", "limits"}

// UpdateDefined writes updates into a resource of a kind with a definition, in
// a manifest or a Kustomize patch, and adjusts the autoscalers in a manifest.
// It edits the fields the definition names, and refuses when the result would
// not be what the updates say, or would change anything else.
func UpdateDefined(content []byte, target ManifestTarget, updates []ResourceUpdate, opts DefinedOptions) (*RawResult, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	r, err := findDefined(f, target, opts.Patch)
	if err != nil {
		return nil, err
	}
	before := r.requests()

	res := &RawResult{}
	var written []ResourceUpdate
	for _, u := range updates {
		c := r.container(u)
		if c == nil {
			if opts.SkipMissingContainers {
				res.Skipped = append(res.Skipped, u.ContainerName)
				continue
			}
			return nil, r.missingContainer(u.ContainerName, opts.Patch)
		}
		w := &definedWrite{file: f, container: c, patch: opts.Patch, live: opts.Live[u.ContainerName]}
		if err := w.apply(u); err != nil {
			return nil, fmt.Errorf("container %s: %w", u.ContainerName, err)
		}
		res.Notes = append(res.Notes, w.notes...)
		written = append(written, w.wrote)
	}
	if err := r.check(target, written); err != nil {
		return nil, err
	}

	if !opts.Patch {
		after, err := findDefined(f, target, false)
		if err != nil {
			return nil, err
		}
		if res.Autoscalers, err = adjustAutoscalers(f, target, before, after.requests(), opts.RawOptions); err != nil {
			return nil, err
		}
	}
	res.Content, err = f.render()
	return res, err
}

// definedResource is a resource with a definition in a file.
type definedResource struct {
	doc *yaml.Node
	// components are all of its components, and component is the one to change.
	components []targetkind.ComponentView
	component  *targetkind.ComponentView
	kind       string
	// template is set when the pod template is in another workload of the file.
	template *yaml.Node
	// shared are the nodes that are used in several places of the document.
	shared map[*yaml.Node]bool
}

// definedContainer is a container and where the file has its values.
type definedContainer struct {
	*definedResource
	targetkind.ContainerView
}

func findDefined(f *yamlFile, target ManifestTarget, patch bool) (*definedResource, error) {
	doc, err := findResource(f, target)
	if err != nil {
		return nil, err
	}
	r := &definedResource{doc: doc, kind: target.Kind, shared: sharedNodes(doc)}
	obj, err := toObject(doc)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", target.Kind, target.Name, err)
	}
	if r.components, err = target.Definition.ViewManifest(obj); err != nil {
		return nil, err
	}
	if r.component, err = pickComponent(r.components, target, patch); err != nil {
		return nil, err
	}
	if ref := r.component.Template; ref != nil {
		r.template, err = findTemplate(f, target, ref)
	}
	return r, err
}

// findResource returns the only document that is the target.
func findResource(f *yamlFile, target ManifestTarget) (*yaml.Node, error) {
	var found *yaml.Node
	var other []string
	for i := range f.docs {
		doc, err := f.rootMapping(i)
		if err != nil || !documentMatches(doc, ManifestTarget{Kind: target.Kind, Name: target.Name}) {
			continue
		}
		// A patch can leave out the version and the namespace.
		if v := scalarValue(findKey(doc, "apiVersion")); v != "" {
			gv, err := schema.ParseGroupVersion(v)
			if err != nil || gv.Group != target.Definition.Group {
				other = append(other, v)
				continue
			}
			if !slices.Contains(target.Definition.Versions, gv.Version) {
				return nil, fmt.Errorf("%s %q has the version %s, but its definition is for %s: the fields can be at other places",
					target.Kind, target.Name, gv.Version, strings.Join(target.Definition.Versions, ", "))
			}
		}
		ns := scalarValue(findKey(findKey(doc, "metadata"), "namespace"))
		if ns != "" && target.Namespace != "" && ns != target.Namespace {
			other = append(other, "namespace "+ns)
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("the file has several documents for %s %q, and it is not clear which one to change", target.Kind, target.Name)
		}
		found = doc
	}
	if found != nil {
		return found, nil
	}
	hint := ""
	if len(other) > 0 {
		hint = fmt.Sprintf(" (only one of %s)", strings.Join(other, ", "))
	}
	return nil, fmt.Errorf("%s %q of %s not found in the file%s", target.Kind, target.Name, target.Definition.Group, hint)
}

func pickComponent(views []targetkind.ComponentView, target ManifestTarget, patch bool) (*targetkind.ComponentView, error) {
	names := make([]string, 0, len(views))
	for _, v := range views {
		names = append(names, v.Name)
	}
	has := "it has none"
	if len(names) > 0 {
		has = "it has " + strings.Join(names, ", ")
	}
	needs := target.Definition.NeedsComponent()
	switch {
	case needs && target.Component == "":
		return nil, fmt.Errorf("a %s can run several components, so the target must name one: %s", target.Kind, has)
	case !needs && target.Component != "":
		return nil, fmt.Errorf("a %s has only one component, so the target must not name one", target.Kind)
	case !needs && len(views) == 1:
		return &views[0], nil
	}
	i := slices.Index(names, target.Component)
	if i >= 0 && needs {
		return &views[i], nil
	}
	where := "the file"
	if patch {
		where = "the patch"
	}
	return nil, fmt.Errorf("%s %s in %s has no component %q: %s", target.Kind, target.Name, where, target.Component, has)
}

// findTemplate returns the pod spec of the workload that has the pod template of
// the target.
func findTemplate(f *yamlFile, target ManifestTarget, ref *targetkind.TemplateRef) (*yaml.Node, error) {
	for i := range f.docs {
		doc, err := f.rootMapping(i)
		if err != nil || !documentMatches(doc, ManifestTarget{Kind: ref.Kind, Name: ref.Name}) {
			continue
		}
		spec := findKey(findKey(findKey(doc, "spec"), "template"), "spec")
		if spec == nil {
			return nil, fmt.Errorf("%s %s, which has the pod template of %s %s, has no spec.template.spec", ref.Kind, ref.Name, target.Kind, target.Name)
		}
		return spec, nil
	}
	return nil, fmt.Errorf("the pod template of %s %s is in %s %s, which is not in the same file", target.Kind, target.Name, ref.Kind, ref.Name)
}

func (r *definedResource) container(u ResourceUpdate) *definedContainer {
	if r.template != nil {
		if c := findPodContainer(r.template, u); c != nil {
			return &definedContainer{definedResource: r}
		}
		return nil
	}
	for _, c := range r.component.Containers {
		if c.Name == u.ContainerName && (c.Init || c.Sidecar) == u.Init {
			return &definedContainer{r, c}
		}
	}
	return nil
}

func (r *definedResource) missingContainer(name string, patch bool) error {
	have := r.read()
	if _, ok := have[name]; ok {
		return fmt.Errorf("container %s is an init container, and those are only changed when spec.writeBack.includeInitContainers is set", name)
	}
	names := slices.Sorted(maps.Keys(have))
	what := "The operator or an admission webhook may add it, so there is no field for its resources."
	if patch {
		what = "Add the field of its resources to the patch, or use raw write-back with the file of the resource."
	}
	return fmt.Errorf("container %s has no place in %s %s; those with one are: %s. %s",
		name, r.kind, scalarValue(findKey(findKey(r.doc, "metadata"), "name")), strings.Join(names, ", "), what)
}

// read returns the values that apply to the containers of the component.
func (r *definedResource) read() map[string]ResourceUpdate {
	if r.template != nil {
		return readPodSpec(r.template)
	}
	out := map[string]ResourceUpdate{}
	for _, c := range r.component.Containers {
		out[c.Name] = updateOf(c.Name, c.Resources)
	}
	return out
}

func (r *definedResource) requests() podRequests {
	if r.template != nil {
		return containerRequests(r.template)
	}
	containers, initContainers := map[string]ResourceUpdate{}, map[string]ResourceUpdate{}
	for _, c := range r.component.Containers {
		if u := updateOf(c.Name, c.Resources); c.Init || c.Sidecar {
			initContainers[c.Name] = u
		} else {
			containers[c.Name] = u
		}
	}
	return newPodRequests(containers, initContainers)
}

func valuesOf(l corev1.ResourceList) *ResourceValues {
	out := &ResourceValues{}
	if q, ok := l[corev1.ResourceCPU]; ok {
		out.CPU = &q
	}
	if q, ok := l[corev1.ResourceMemory]; ok {
		out.Memory = &q
	}
	return out
}

func updateOf(name string, r corev1.ResourceRequirements) ResourceUpdate {
	return ResourceUpdate{ContainerName: name, Requests: valuesOf(r.Requests), Limits: valuesOf(r.Limits)}
}

// check reads the changed document again: the containers must have the written
// values, and all others, also those of other components, what they had.
func (r *definedResource) check(target ManifestTarget, written []ResourceUpdate) error {
	if r.template != nil {
		return nil
	}
	obj, err := toObject(r.doc)
	if err != nil {
		return err
	}
	after, err := target.Definition.ViewManifest(obj)
	if err != nil {
		return err
	}
	if len(after) != len(r.components) {
		return fmt.Errorf("the change would add or remove a component of %s %s", target.Kind, target.Name)
	}
	for i, component := range after {
		for _, c := range component.Containers {
			var want ResourceUpdate
			for _, b := range r.components[i].Containers {
				if b.Name == c.Name {
					want = updateOf(b.Name, b.Resources)
				}
			}
			got, changed := updateOf(c.Name, c.Resources), false
			for _, w := range written {
				if component.Name == r.component.Name && w.ContainerName == c.Name {
					want, changed = merged(want, w), true
				}
			}
			if !sameValues(got, want) {
				return fmt.Errorf("the change would not leave container %s of %s with the intended values: the file sets them in another place too",
					c.Name, component.Name)
			}
			if !changed {
				continue
			}
			for _, res := range []string{resourceCPU, resourceMemory} {
				if q, limit := pick(got.Requests, res), pick(got.Limits, res); q != nil && limit != nil && q.Cmp(*limit) > 0 {
					return fmt.Errorf("container %s would request %s %s, but the file limits it to %s. The file differs from what runs in the cluster",
						c.Name, q.String(), res, limit.String())
				}
			}
		}
	}
	return nil
}

func merged(base, over ResourceUpdate) ResourceUpdate {
	merge := func(b, o *ResourceValues) *ResourceValues {
		out := &ResourceValues{}
		for _, v := range []*ResourceValues{b, o} {
			if v == nil {
				continue
			}
			if v.CPU != nil {
				out.CPU = v.CPU
			}
			if v.Memory != nil {
				out.Memory = v.Memory
			}
		}
		return out
	}
	return ResourceUpdate{ContainerName: base.ContainerName, Requests: merge(base.Requests, over.Requests), Limits: merge(base.Limits, over.Limits)}
}

func sameValues(a, b ResourceUpdate) bool {
	same := func(a, b *resource.Quantity) bool {
		return a == nil && b == nil || a != nil && b != nil && a.Cmp(*b) == 0
	}
	a, b = merged(a, ResourceUpdate{}), merged(b, ResourceUpdate{})
	return same(a.Requests.CPU, b.Requests.CPU) && same(a.Requests.Memory, b.Requests.Memory) &&
		same(a.Limits.CPU, b.Limits.CPU) && same(a.Limits.Memory, b.Limits.Memory)
}

func (u ResourceUpdate) section(name string) *ResourceValues {
	if name == sections[0] {
		return u.Requests
	}
	return u.Limits
}

// Empty reports whether the update has no value.
func (u ResourceUpdate) Empty() bool { return sameValues(u, ResourceUpdate{}) }

// definedWrite changes one container.
type definedWrite struct {
	file      *yamlFile
	container *definedContainer
	patch     bool
	live      ResourceUpdate

	wrote ResourceUpdate
	notes []string
}

func (w *definedWrite) apply(u ResourceUpdate) error {
	w.wrote = merged(ResourceUpdate{ContainerName: u.ContainerName}, u)
	if w.container.template != nil {
		return updatePodContainer(w.file, w.container.template, u)
	}
	if u.Empty() {
		return nil
	}
	fields := w.container.Fields
	own, err := w.at(fields.Resources)
	if err != nil {
		return err
	}
	// Inside a list of a patch everything is there, because the patch replaces
	// the whole list.
	complete := !w.patch
	if !complete {
		complete = w.insideList(fields.Resources)
	}
	if own == nil && complete {
		if err := w.copyInherited(); err != nil {
			return err
		}
	}
	unset := updateOf("", w.container.Resources).Empty()
	if own, err = w.at(fields.Resources); err != nil {
		return err
	}
	if fields.Operator && (unset || !complete && readResources("", own).Empty()) {
		why := "The file sets no resources for it, and a default of the operator would no longer apply"
		if !complete {
			why = "The patch sets no resources for it, and what the resource inherits or gets by default would no longer apply"
		}
		var note string
		if w.wrote, note = KeepLive(u, w.live, why); note != "" {
			w.notes = append(w.notes, note)
		}
	}
	if !complete && len(fields.OverriddenBy) > 0 {
		w.notes = append(w.notes, fmt.Sprintf("Values of container `%s` in `%s` of the resource win over the ones written here. The patch doesn't show whether there are any.",
			u.ContainerName, fields.OverriddenBy))
	}

	for _, name := range sections {
		values := w.wrote.section(name)
		for _, v := range []struct {
			key string
			q   *resource.Quantity
		}{{resourceCPU, values.CPU}, {resourceMemory, values.Memory}} {
			if v.q == nil {
				continue
			}
			if err := w.set(name, v.key, v.q); err != nil {
				return err
			}
		}
	}
	return nil
}

// KeepLive adds the values a container runs with to an update, where that has
// none. The note says which and why; it is empty without any.
func KeepLive(u, live ResourceUpdate, why string) (ResourceUpdate, string) {
	all := merged(live, u)
	var kept []string
	for _, name := range sections {
		for _, res := range []string{resourceCPU, resourceMemory} {
			if q := pick(all.section(name), res); q != nil && pick(u.section(name), res) == nil {
				kept = append(kept, fmt.Sprintf("%s.%s: %s", name, res, q.String()))
			}
		}
	}
	all.ContainerName, all.Init = u.ContainerName, u.Init
	if len(kept) == 0 {
		return all, ""
	}
	return all, fmt.Sprintf("Container `%s` keeps `%s`, which it runs with now. %s.", u.ContainerName, strings.Join(kept, "`, `"), why)
}

// set writes one value to the place where it applies.
func (w *definedWrite) set(section, key string, q *resource.Quantity) error {
	fields := w.container.Fields
	place := fields.Resources
	if len(fields.OverriddenBy) > 0 {
		at := slices.Concat(fields.OverriddenBy, targetkind.Place{{Field: section}, {Field: key}})
		if v, err := w.at(at); err != nil {
			return err
		} else if v != nil {
			place = fields.OverriddenBy
		}
	}
	parent := slices.Concat(place, targetkind.Place{{Field: section}})
	node, err := w.ensure(parent)
	if err != nil {
		return err
	}
	if _, err := w.at(slices.Concat(parent, targetkind.Place{{Field: key}})); err != nil {
		return err
	}
	w.file.setScalar(node, key, q.String())
	return nil
}

// copyInherited makes the inherited resources, if any, the container's own,
// because the operator uses either the one or the other.
func (w *definedWrite) copyInherited() error {
	fields := w.container.Fields
	inherited, err := valueAt(w.container.doc, fields.InheritsFrom)
	if err != nil || inherited == nil {
		return err
	}
	var from yaml.Node
	if err := from.Encode(inherited); err != nil {
		return err
	}
	last := len(fields.Resources) - 1
	parent, err := w.ensure(fields.Resources[:last])
	if err != nil {
		return err
	}
	to, err := w.file.ensureMapping(parent, fields.Resources[last].Field)
	if err != nil {
		return err
	}
	to.Content = from.Content
	w.notes = append(w.notes, fmt.Sprintf("Container `%s` used the resources in `%s`. They are copied to `%s`, because the operator uses only one of the two.",
		w.container.Name, fields.InheritsFrom, fields.Resources))
	return nil
}

// insideList reports whether the place is in an item the file has.
func (w *definedWrite) insideList(p targetkind.Place) bool {
	for i, s := range p {
		if s.Item {
			n, err := w.at(p[:i+1])
			return err == nil && n != nil
		}
	}
	return false
}

// at returns the node at a place, or nil when it is not there or null.
func (w *definedWrite) at(p targetkind.Place) (*yaml.Node, error) {
	if len(p) == 0 {
		return nil, nil
	}
	cur := w.container.doc
	for i, s := range p {
		var next *yaml.Node
		if s.Item {
			next = itemAt(cur, s)
		} else {
			next = findKey(cur, s.Field)
			if next == nil && inMergeKey(cur, s.Field, 0) {
				return nil, fmt.Errorf("%s comes from a YAML merge key (<<), so a change would affect other places too. Write it out in the file", p[:i+1])
			}
		}
		if next == nil || next.Kind == yaml.ScalarNode && next.Tag == tagNull {
			return nil, nil
		}
		if next.Kind == yaml.AliasNode {
			return nil, fmt.Errorf("%s is the YAML alias *%s, so a change would affect other places too. Write it out in the file", p[:i+1], next.Value)
		}
		if w.container.shared[next] {
			return nil, fmt.Errorf("%s is used in other places of the file as *%s, so a change would affect them too. Write it out in the file", p[:i+1], next.Anchor)
		}
		cur = next
	}
	return cur, nil
}

// ensure returns the mapping at a place and creates what is missing.
func (w *definedWrite) ensure(p targetkind.Place) (*yaml.Node, error) {
	cur := w.container.doc
	for i, s := range p {
		// This also refuses what can't be changed.
		next, err := w.at(p[:i+1])
		if err != nil {
			return nil, err
		}
		if next != nil {
			cur = next
			continue
		}
		switch {
		case !s.Item && i+1 < len(p) && p[i+1].Item:
			if err := w.mayAdd(p, i+1); err != nil {
				return nil, err
			}
			cur, err = w.file.ensureSequence(cur, s.Field)
		case !s.Item:
			cur, err = w.file.ensureMapping(cur, s.Field)
		default:
			if err := w.mayAdd(p, i); err != nil {
				return nil, err
			}
			item := &yaml.Node{Kind: yaml.MappingNode, Tag: tagMap}
			w.file.markStructural(cur)
			w.file.setScalar(item, "name", s.Name)
			cur.Content = append(cur.Content, item)
			cur = item
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p[:i+1], err)
		}
	}
	return cur, nil
}

// mayAdd reports whether the item at p[i], which is missing, can be added.
func (w *definedWrite) mayAdd(p targetkind.Place, i int) error {
	list := p[:i].String()
	if w.patch && !w.insideList(p[:i]) {
		return fmt.Errorf("the patch has no entry for it in %s. Kustomize replaces the lists of a custom resource, so adding one would remove the others. "+
			"Add the whole list to the patch, or use raw write-back with the file of the resource", list)
	}
	if !w.container.Fields.AddToList {
		return fmt.Errorf("%s has no entry for it, and one with only a name and resources would not be valid. Add the container there, with its image", list)
	}
	return nil
}

func itemAt(list *yaml.Node, s targetkind.PlaceStep) *yaml.Node {
	if list == nil || list.Kind != yaml.SequenceNode {
		return nil
	}
	if s.Name == "" {
		if s.Index < len(list.Content) {
			return list.Content[s.Index]
		}
		return nil
	}
	for _, c := range list.Content {
		item := c
		if c.Kind == yaml.AliasNode {
			item = c.Alias
		}
		if scalarValue(findKey(item, "name")) == s.Name {
			return c
		}
	}
	return nil
}

const mergeKey = "<<"

// maxAliasDepth bounds the walk through merged mappings, which can refer to
// each other.
const maxAliasDepth = 10

// inMergeKey reports whether a mapping gets key from a merge key.
func inMergeKey(mapping *yaml.Node, key string, depth int) bool {
	merged := findKey(mapping, mergeKey)
	if merged == nil || depth > maxAliasDepth {
		return merged != nil
	}
	sources := []*yaml.Node{merged}
	if merged.Kind == yaml.SequenceNode {
		sources = merged.Content
	}
	for _, s := range sources {
		if s.Kind == yaml.AliasNode {
			s = s.Alias
		}
		if findKey(s, key) != nil || inMergeKey(s, key, depth+1) {
			return true
		}
	}
	return false
}

// sharedNodes returns the nodes of a document that are used in more than one
// place through a YAML anchor.
func sharedNodes(doc *yaml.Node) map[*yaml.Node]bool {
	out := map[*yaml.Node]bool{}
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.AliasNode {
			out[n.Alias] = true
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(doc)
	return out
}

// valueAt returns the object at a place, also when it comes from an alias, or
// nil.
func valueAt(doc *yaml.Node, p targetkind.Place) (map[string]any, error) {
	var cur any
	if len(p) == 0 {
		return nil, nil
	}
	if err := doc.Decode(&cur); err != nil {
		return nil, err
	}
	for _, s := range p {
		object, _ := cur.(map[string]any)
		list, _ := cur.([]any)
		cur = object[s.Field]
		for i, item := range list {
			if m, _ := item.(map[string]any); s.Name == "" && i == s.Index || s.Name != "" && m["name"] == s.Name {
				cur = item
				break
			}
		}
	}
	out, _ := cur.(map[string]any)
	return out, nil
}

// yaml11Bools are plain scalars that are booleans for Kubernetes tools, which
// read YAML 1.1, but text for yaml.v3.
var yaml11Bools = map[string]bool{
	"yes": true, "Yes": true, "YES": true, "on": true, "On": true, "ON": true,
	"no": false, "No": false, "NO": false, "off": false, "Off": false, "OFF": false,
}

// toObject reads a document like the Kubernetes API does.
func toObject(doc *yaml.Node) (*unstructured.Unstructured, error) {
	c := copyNode(doc)
	var fix func(n *yaml.Node)
	fix = func(n *yaml.Node) {
		if b, ok := yaml11Bools[n.Value]; ok && n.Kind == yaml.ScalarNode && n.Style == 0 && n.Tag == tagStr {
			n.Tag, n.Value = "!!bool", strconv.FormatBool(b)
		}
		for _, child := range n.Content {
			fix(child)
		}
	}
	fix(c)
	var value map[string]any
	if err := c.Decode(&value); err != nil {
		return nil, fmt.Errorf("can't read the document: %w", err)
	}
	// Reading it as an object needs the version, which a patch can lack.
	if value["apiVersion"] == nil {
		value["apiVersion"] = "v1"
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("can't read the document: %w", err)
	}
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(data); err != nil {
		return nil, fmt.Errorf("can't read the document: %w", err)
	}
	return obj, nil
}
