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
	"maps"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	groupApps  = "apps"
	groupBatch = "batch"

	// defaultNamespace is what kustomize takes for a manifest without one.
	defaultNamespace = "default"

	// jsonPatchOpTest is the operation that changes nothing, but makes the patch
	// fail when a value is not the expected one.
	jsonPatchOpTest = "test"
)

// FluxKustomization says how to change spec.patches of a Flux Kustomization.
type FluxKustomization struct {
	// Name and Namespace select the Kustomization. Name can be empty when the
	// file has only one.
	Name, Namespace string
	// OnlyContainer is the name of the workload's container if it has just one,
	// not counting init containers. JSON patches refer to it by index.
	OnlyContainer string
	// SkipMissingContainers skips containers that are in no patch of the
	// workload: they can be injected into the pods.
	SkipMissingContainers bool
	// Live is DefinedOptions.Live.
	Live map[string]ResourceUpdate
}

// UpdateFluxKustomization writes updates to the patches a Flux Kustomization
// applies to the workload. It changes a patch that is only for the workload, and
// adds one at the end when there is none or a later one would win.
func UpdateFluxKustomization(content []byte, flux FluxKustomization, target ManifestTarget, updates []ResourceUpdate) (*FluxResult, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	p, err := findFluxPatches(f, flux, target)
	if err != nil {
		return nil, err
	}
	if late := findKey(findKey(p.doc, "spec"), "patchesJson6902"); mentions(late, resourcesKey) {
		return nil, errors.New("spec.patchesJson6902 of the Kustomization changes resources, and it is applied after spec.patches. Move these patches to spec.patches")
	}
	before := p.read()

	var skipped []string
	var added, written []ResourceUpdate
	for _, u := range updates {
		if _, named := before[u.ContainerName]; flux.SkipMissingContainers && !named {
			skipped = append(skipped, u.ContainerName)
			continue
		}
		if u.Empty() {
			continue
		}
		patch := p.choose(u)
		if patch == nil {
			added = append(added, u)
			continue
		}
		wrote, err := p.change(patch, u)
		if err != nil {
			return nil, fmt.Errorf("spec.patches[%d], container %s: %w", patch.index, u.ContainerName, err)
		}
		written = append(written, wrote)
	}
	if err := p.embed(); err != nil {
		return nil, err
	}
	if len(added) > 0 {
		wrote, err := p.add(added)
		if err != nil {
			return nil, fmt.Errorf("a new patch in spec.patches: %w", err)
		}
		written = append(written, wrote...)
	}
	if err := p.check(before, written); err != nil {
		return nil, err
	}
	return f.fluxResult(p.notes, skipped)
}

// ReadFluxKustomization returns what the patches of a Flux Kustomization set for
// the containers of the workload, by container name.
func ReadFluxKustomization(content []byte, flux FluxKustomization, target ManifestTarget) (map[string]ResourceUpdate, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	p, err := findFluxPatches(f, flux, target)
	if err != nil {
		return nil, err
	}
	return p.read(), nil
}

// fluxPatches are the patches of a Flux Kustomization that can apply to a
// workload, in their order. The last one wins.
type fluxPatches struct {
	placeEditor
	doc    *yaml.Node
	flux   FluxKustomization
	target ManifestTarget
	// podSpec is where the workload has its pod spec, for kinds whose lists
	// kustomize merges by name. It is nil for a custom resource.
	podSpec targetkind.Place
	group   string
	patches []*fluxPatch
	notes   []string
}

// fluxPatch is a strategic merge patch, or the operations of a JSON patch.
type fluxPatch struct {
	index int
	// exact is false when it can apply to other workloads too.
	exact bool
	inner *yamlFile
	doc   *yaml.Node
	ops   []jsonOp
	// changed is set for a patch whose text has to be written.
	changed bool
}

func newFluxPatches(f *yamlFile, flux FluxKustomization, target ManifestTarget, group string) (*fluxPatches, error) {
	doc, err := findFluxObject(f, kindKustomization, groupKustomization, flux.Name, flux.Namespace)
	if err != nil {
		return nil, err
	}
	return &fluxPatches{
		placeEditor: placeEditor{file: f, root: doc, shared: sharedNodes(doc)},
		doc:         doc, flux: flux, target: target, group: group,
	}, nil
}

func findFluxPatches(f *yamlFile, flux FluxKustomization, target ManifestTarget) (*fluxPatches, error) {
	group := groupApps
	if target.Definition != nil {
		group = target.Definition.Group
	}
	p, err := newFluxPatches(f, flux, target, group)
	if err != nil {
		return nil, err
	}
	switch {
	case p.group == groupBatch && target.Kind == "CronJob":
		p.podSpec = fieldPlace("spec", "jobTemplate", "spec", "template", "spec")
	case p.group == groupApps || p.group == groupBatch:
		p.podSpec = fieldPlace("spec", "template", "spec")
	}
	return p, p.load()
}

func (p *fluxPatches) load() error {
	p.patches = nil
	list := resolved(findKey(findKey(p.doc, "spec"), "patches"))
	if list == nil || list.Tag == tagNull {
		return nil
	}
	if list.Kind != yaml.SequenceNode {
		return errors.New("spec.patches of the Kustomization is not a list")
	}
	for i, entry := range list.Content {
		patches, err := p.parse(i, resolved(entry))
		if err != nil {
			return fmt.Errorf("spec.patches[%d]: %w", i, err)
		}
		p.patches = append(p.patches, patches...)
	}
	return nil
}

func resolved(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.AliasNode {
		return n.Alias
	}
	return n
}

// parse returns the patches in an entry that can apply to the workload.
func (p *fluxPatches) parse(index int, entry *yaml.Node) ([]*fluxPatch, error) {
	target := resolved(findKey(entry, "target"))
	exact := true
	if target != nil {
		applies, only, err := p.selects(target)
		if err != nil || !applies {
			return nil, err
		}
		exact = only
	}
	text := resolved(findKey(entry, "patch"))
	if text == nil || text.Kind != yaml.ScalarNode {
		return nil, errors.New("it has no patch")
	}
	inner, err := embeddedYAML(text)
	if err != nil {
		return nil, fmt.Errorf("it can't be read, so it is not known what it changes: %w", err)
	}
	if root := inner.docs[0].Content; len(root) == 1 && root[0].Kind == yaml.SequenceNode {
		if target == nil {
			return nil, errors.New("it is a JSON patch without a target")
		}
		return []*fluxPatch{{index: index, exact: exact, inner: inner, ops: jsonOps(root[0])}}, nil
	}
	var out []*fluxPatch
	for i := range inner.docs {
		doc, err := inner.rootMapping(i)
		if err != nil {
			return nil, err
		}
		if target != nil {
			kind := scalarValue(findKey(doc, "kind"))
			out = append(out, &fluxPatch{index: index, exact: exact && kind == p.target.Kind, inner: inner, doc: doc})
		} else if p.isFor(doc) {
			out = append(out, &fluxPatch{index: index, exact: true, inner: inner, doc: doc})
		}
	}
	return out, nil
}

// isFor reports whether a patch without a target names the workload.
func (p *fluxPatches) isFor(doc *yaml.Node) bool {
	gv, err := schema.ParseGroupVersion(scalarValue(findKey(doc, "apiVersion")))
	ns := scalarValue(findKey(findKey(doc, "metadata"), "namespace"))
	return err == nil && gv.Group == p.group && documentMatches(doc, ManifestTarget{Kind: p.target.Kind, Name: p.target.Name}) &&
		(p.targetNamespace() != "" || slices.Contains([]string{"", defaultNamespace, p.target.Namespace}, ns))
}

// targetNamespace is the namespace that the Kustomization gives all resources.
// It does so after the patches, so they see the one of the manifest.
func (p *fluxPatches) targetNamespace() string {
	return scalarValue(findKey(findKey(p.doc, "spec"), "targetNamespace"))
}

// selects reports whether a target can select the workload, and whether it
// selects only that one. The fields of a target are regular expressions.
func (p *fluxPatches) selects(target *yaml.Node) (applies, exact bool, err error) {
	exact = scalarValue(findKey(target, "labelSelector")) == "" && scalarValue(findKey(target, "annotationSelector")) == ""
	namespaces := []string{p.target.Namespace, defaultNamespace}
	for _, f := range []struct {
		field  string
		values []string
		// single is true for the fields that tell workloads apart.
		single bool
	}{
		{"group", []string{p.group}, false},
		{"kind", []string{p.target.Kind}, true},
		{nameKey, []string{p.target.Name}, true},
		{"namespace", namespaces, false},
	} {
		pattern := scalarValue(findKey(target, f.field))
		if f.single && pattern != f.values[0] && pattern != regexp.QuoteMeta(f.values[0]) {
			exact = false
		}
		if pattern == "" || f.field == "namespace" && p.targetNamespace() != "" {
			continue
		}
		re, err := regexp.Compile("^(?:" + pattern + ")$")
		if err != nil {
			return false, false, fmt.Errorf("target.%s %q is not a regular expression: %w", f.field, pattern, err)
		}
		if !slices.ContainsFunc(f.values, re.MatchString) {
			return false, false, nil
		}
	}
	return true, exact, nil
}

// choose returns the patch to change for a container, or nil when it needs a
// new one.
func (p *fluxPatches) choose(u ResourceUpdate) *fluxPatch {
	for _, patch := range slices.Backward(p.patches) {
		if p.touches(patch, u) {
			if patch.exact && p.editable(patch, u) {
				return patch
			}
			return nil
		}
	}
	for _, patch := range slices.Backward(p.patches) {
		if patch.exact && patch.doc != nil && p.hasContainers(patch, u) {
			return patch
		}
	}
	return nil
}

func (p *fluxPatches) touches(patch *fluxPatch, u ResourceUpdate) bool {
	switch {
	case patch.doc == nil && p.podSpec == nil:
		return mentions(patch.inner.docs[0], resourcesKey)
	case patch.doc == nil:
		return p.jsonFor(patch, u).touches
	case p.podSpec == nil:
		return !p.definedValues(patch)[u.ContainerName].Empty()
	}
	// The key alone counts, because null removes the resources.
	item, err := valueAt(patch.doc, p.container(u))
	_, ok := item[resourcesKey]
	return err == nil && ok
}

func (p *fluxPatches) editable(patch *fluxPatch, u ResourceUpdate) bool {
	if patch.doc != nil {
		return true
	}
	if p.podSpec == nil {
		return false
	}
	c := p.jsonFor(patch, u)
	return c.certain && u.each(func(section, key string, _ *resource.Quantity) error {
		if op, _ := c.valueOp(section, key); op == nil {
			return errors.New("no operation")
		}
		return nil
	}) == nil
}

// hasContainers reports whether a container can be added to a patch, or for a
// custom resource, whether the patch has a place for its resources.
func (p *fluxPatches) hasContainers(patch *fluxPatch, u ResourceUpdate) bool {
	if p.podSpec == nil {
		_, ok := p.definedValues(patch)[u.ContainerName]
		return ok
	}
	return nodeAt(patch.doc, slices.Concat(p.podSpec, fieldPlace(containersKey))) != nil
}

// definedTarget is the target as the patch of a custom resource names it.
func (p *fluxPatches) definedTarget(patch *fluxPatch) ManifestTarget {
	t := p.target
	t.Name, t.Namespace = scalarValue(findKey(findKey(patch.doc, "metadata"), nameKey)), ""
	return t
}

func (p *fluxPatches) definedValues(patch *fluxPatch) map[string]ResourceUpdate {
	r, err := findDefined(patch.inner, p.definedTarget(patch), true)
	if err != nil {
		return nil
	}
	return r.read()
}

func (p *fluxPatches) container(u ResourceUpdate) targetkind.Place {
	list := containersKey
	if u.Init {
		list = initContainersKey
	}
	return slices.Concat(p.podSpec, fieldPlace(list), targetkind.Place{{Item: true, Name: u.ContainerName}})
}

// checkText refuses a patch whose text other places of the file use too.
func (p *fluxPatches) checkText(patch *fluxPatch) error {
	_, err := p.at(slices.Concat(fieldPlace("spec", "patches"), targetkind.Place{{Item: true, Index: patch.index}}, fieldPlace("patch")))
	return err
}

// change writes an update to a patch and returns what it wrote.
func (p *fluxPatches) change(patch *fluxPatch, u ResourceUpdate) (ResourceUpdate, error) {
	if err := p.checkText(patch); err != nil {
		return u, err
	}
	patch.changed = true
	switch {
	case patch.doc == nil:
		return u, p.changeJSON(patch, u)
	case p.podSpec == nil:
		wrote, err := p.changeDefined(patch, []ResourceUpdate{u})
		if err != nil {
			return u, err
		}
		return wrote[0], nil
	}
	e := placeEditor{file: patch.inner, root: patch.doc, shared: sharedNodes(patch.doc)}
	return u, e.write(slices.Concat(p.container(u), fieldPlace(resourcesKey)), u)
}

func (p *fluxPatches) changeDefined(patch *fluxPatch, updates []ResourceUpdate) ([]ResourceUpdate, error) {
	res, err := updateDefined(patch.inner, p.definedTarget(patch), updates, DefinedOptions{Patch: true, Live: p.flux.Live})
	if err != nil {
		return nil, err
	}
	p.notes = append(p.notes, res.Notes...)
	// The live values it adds are not in the updates.
	after := p.definedValues(patch)
	out := make([]ResourceUpdate, len(updates))
	for i, u := range updates {
		out[i] = merged(after[u.ContainerName], u)
		out[i].ContainerName = u.ContainerName
	}
	return out, nil
}

// embed writes the changed patches back to the file.
func (p *fluxPatches) embed() error {
	list := resolved(findKey(findKey(p.doc, "spec"), "patches"))
	done := map[int]bool{}
	for _, patch := range p.patches {
		if !patch.changed || done[patch.index] {
			continue
		}
		done[patch.index] = true
		entry := list.Content[patch.index]
		i := findKeyIndex(entry, "patch")
		if err := p.file.embed(entry.Content[i], entry.Content[i+1], patch.inner); err != nil {
			return fmt.Errorf("spec.patches[%d]: %w", patch.index, err)
		}
	}
	return nil
}

// add appends a patch that is only for the workload.
func (p *fluxPatches) add(updates []ResourceUpdate) ([]ResourceUpdate, error) {
	version := "v1"
	if d := p.target.Definition; d != nil {
		version = d.Versions[0]
	}
	inner, err := parseYAMLFile(fmt.Appendf(nil, "apiVersion: %s\nkind: %s\nmetadata:\n  name: %s\n",
		schema.GroupVersion{Group: p.group, Version: version}, p.target.Kind, p.target.Name))
	if err != nil {
		return nil, err
	}
	patch := &fluxPatch{inner: inner, exact: true}
	if patch.doc, err = inner.rootMapping(0); err != nil {
		return nil, err
	}
	written := updates
	if p.podSpec == nil {
		if written, err = p.changeDefined(patch, updates); err != nil {
			return nil, err
		}
	} else {
		e := placeEditor{file: inner, root: patch.doc}
		for _, u := range updates {
			if err := e.write(slices.Concat(p.container(u), fieldPlace(resourcesKey)), u); err != nil {
				return nil, err
			}
		}
	}
	text, err := inner.render()
	if err != nil {
		return nil, err
	}

	spec, err := p.ensure(fieldPlace("spec"))
	if err != nil {
		return nil, err
	}
	if _, err := p.at(fieldPlace("spec", "patches")); err != nil {
		return nil, err
	}
	list, err := p.file.ensureSequence(spec, "patches")
	if err != nil {
		return nil, err
	}
	target := &yaml.Node{Kind: yaml.MappingNode, Tag: tagMap}
	set := func(key, value string) {
		target.Content = append(target.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: tagStr, Value: key},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: tagStr, Value: value})
	}
	if p.podSpec == nil {
		set("group", regexp.QuoteMeta(p.group))
	}
	set("kind", p.target.Kind)
	set(nameKey, regexp.QuoteMeta(p.target.Name))
	note := fmt.Sprintf("No patch in `spec.patches` was only for %s `%s` and applied last, so a new one was added at the end.", p.target.Kind, p.target.Name)
	switch ns := p.target.Namespace; {
	case p.targetNamespace() != "" || ns == "":
	case ns == defaultNamespace:
		set("namespace", ns)
	default:
		set("namespace", ns+"|"+defaultNamespace)
		note += fmt.Sprintf(" Its target has the namespace `%s|default`, because kustomize takes `default` for a manifest that names no namespace.", ns)
	}
	p.notes = append(p.notes, note)
	p.file.markStructural(list)
	list.Content = append(list.Content, &yaml.Node{Kind: yaml.MappingNode, Tag: tagMap, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: tagStr, Value: "patch"},
		{Kind: yaml.ScalarNode, Tag: tagStr, Value: string(text), Style: yaml.LiteralStyle},
		{Kind: yaml.ScalarNode, Tag: tagStr, Value: "target"}, target,
	}})
	return written, nil
}

// read returns what the patches set, by container name.
func (p *fluxPatches) read() map[string]ResourceUpdate {
	out := map[string]ResourceUpdate{}
	set := func(values map[string]ResourceUpdate) {
		for name, v := range values {
			v = merged(out[name], v)
			v.ContainerName = name
			out[name] = v
		}
	}
	for _, patch := range p.patches {
		switch {
		case patch.doc == nil:
			if p.podSpec != nil {
				set(p.jsonValues(patch))
			}
		case p.podSpec == nil:
			set(p.definedValues(patch))
		default:
			set(readPodSpec(nodeAt(patch.doc, p.podSpec)))
		}
	}
	return out
}

// check reads the changed patches again: the containers must get the written
// values, and all others what they had.
func (p *fluxPatches) check(before map[string]ResourceUpdate, written []ResourceUpdate) error {
	if err := p.load(); err != nil {
		return err
	}
	want := maps.Clone(before)
	for _, w := range written {
		want[w.ContainerName] = merged(want[w.ContainerName], w)
	}
	after := p.read()
	names := maps.Clone(want)
	maps.Copy(names, after)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if !sameValues(after[name], want[name]) {
			return fmt.Errorf("the change would not leave container %s with the intended values: spec.patches sets them in another place too", name)
		}
	}
	return nil
}

// jsonOp is an operation of a JSON patch.
type jsonOp struct {
	node *yaml.Node
	op   string
	path []string
}

func jsonOps(list *yaml.Node) []jsonOp {
	out := make([]jsonOp, 0, len(list.Content))
	unescape := strings.NewReplacer("~1", "/", "~0", "~")
	for _, n := range list.Content {
		op := jsonOp{node: n, op: scalarValue(findKey(n, "op"))}
		for part := range strings.SplitSeq(strings.TrimPrefix(scalarValue(findKey(n, "path")), "/"), "/") {
			op.path = append(op.path, unescape.Replace(part))
		}
		out = append(out, op)
	}
	return out
}

func (o jsonOp) value() *yaml.Node { return findKey(o.node, valueKey) }

// sets reports whether the operation writes its value to its path.
func (o jsonOp) sets() bool { return (o.op == "add" || o.op == jsonPatchOpReplace) && o.value() != nil }

// jsonContainer is what a JSON patch does with a container.
type jsonContainer struct {
	// touches is true if it can change the resources. certain means that it is
	// known to be the container, which the patch only knows by its index.
	touches, certain bool
	// ops change the resources, and their path starts below them.
	ops []jsonOp
}

// jsonFor returns the operations for the resources of a container.
func (p *fluxPatches) jsonFor(patch *fluxPatch, u ResourceUpdate) jsonContainer {
	list := make([]string, 0, len(p.podSpec)+1)
	for _, s := range p.podSpec {
		list = append(list, s.Field)
	}
	list = append(list, containersKey)
	names := map[string]string{}
	if u.Init {
		list[len(list)-1] = initContainersKey
	} else if p.flux.OnlyContainer != "" {
		names["0"] = p.flux.OnlyContainer
	}

	out := jsonContainer{certain: true}
	for _, op := range patch.ops {
		below, inList := cutPath(op.path, list)
		if !inList {
			// The operation can still replace something the list is in.
			if _, above := cutPath(list, op.path); above && op.op != jsonPatchOpTest {
				out.touches, out.certain = true, false
			}
			continue
		}
		if op.op == jsonPatchOpTest {
			if len(below) == 2 && below[1] == nameKey {
				names[below[0]] = scalarValue(op.value())
			}
			continue
		}
		if len(below) < 2 {
			// The indexes behind it are not those of the manifest any more.
			appends := len(below) == 1 && below[0] == "-"
			if !appends || scalarValue(findKey(op.value(), nameKey)) == u.ContainerName {
				out.touches, out.certain = true, false
			}
			continue
		}
		name, known := names[below[0]]
		if below[1] != resourcesKey || known && name != u.ContainerName {
			continue
		}
		out.touches = true
		out.certain = out.certain && known
		op.path = below[2:]
		out.ops = append(out.ops, op)
	}
	return out
}

// cutPath returns what is left of a path below parent.
func cutPath(path, parent []string) ([]string, bool) {
	if len(path) < len(parent) || !slices.Equal(path[:len(parent)], parent) {
		return nil, false
	}
	return path[len(parent):], true
}

// valueOp returns the last operation that decides a value, and where its own
// value has it. It is nil if there is none, or if that one removes the value.
func (c jsonContainer) valueOp(section, key string) (*jsonOp, []string) {
	for i := range slices.Backward(c.ops) {
		if rest, ok := cutPath([]string{section, key}, c.ops[i].path); ok {
			if !c.ops[i].sets() {
				return nil, nil
			}
			return &c.ops[i], rest
		}
	}
	return nil, nil
}

func (p *fluxPatches) changeJSON(patch *fluxPatch, u ResourceUpdate) error {
	c := p.jsonFor(patch, u)
	return u.each(func(section, key string, q *resource.Quantity) error {
		op, rest := c.valueOp(section, key)
		if op == nil {
			return fmt.Errorf("it has no operation for %s.%s", section, key)
		}
		e := placeEditor{file: patch.inner, root: op.node, shared: sharedNodes(patch.inner.docs[0])}
		at := append([]string{valueKey}, rest...)
		last := len(at) - 1
		return e.setLeaf(fieldPlace(at[:last]...), at[last], q)
	})
}

// jsonValues returns what a JSON patch sets for the containers it is known to
// change.
func (p *fluxPatches) jsonValues(patch *fluxPatch) map[string]ResourceUpdate {
	out := map[string]ResourceUpdate{}
	names := []string{p.flux.OnlyContainer}
	for _, op := range patch.ops {
		if op.op == jsonPatchOpTest && op.path[len(op.path)-1] == nameKey {
			names = append(names, scalarValue(op.value()))
		}
	}
	for _, name := range names {
		for _, init := range []bool{false, true} {
			c := p.jsonFor(patch, ResourceUpdate{ContainerName: name, Init: init})
			if name == "" || !c.touches || !c.certain {
				continue
			}
			read := func(section, key string) *resource.Quantity {
				op, rest := c.valueOp(section, key)
				if op == nil {
					return nil
				}
				return parseQuantity(nodeAt(op.value(), fieldPlace(rest...)))
			}
			values := func(section string) *ResourceValues {
				return &ResourceValues{CPU: read(section, resourceCPU), Memory: read(section, resourceMemory)}
			}
			out[name] = ResourceUpdate{ContainerName: name, Init: init, Requests: values(sections[0]), Limits: values(sections[1])}
		}
	}
	return out
}
