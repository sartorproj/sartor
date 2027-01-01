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
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	kindHelmRelease   = "HelmRelease"
	kindKustomization = "Kustomization"
	kindConfigMap     = "ConfigMap"
	kindSecret        = "Secret"

	groupHelmRelease   = "helm.toolkit.fluxcd.io"
	groupKustomization = "kustomize.toolkit.fluxcd.io"

	// defaultValuesKey is the key a HelmRelease reads when it names none.
	defaultValuesKey = "values.yaml"
)

// fluxVersions are the API versions of Flux's resources by group. A cluster can
// have dropped the old ones while files in Git still have them.
var fluxVersions = map[string][]string{
	groupHelmRelease:   {"v2", "v2beta2", "v2beta1"},
	groupKustomization: {"v1", "v1beta2"},
}

// ValuePaths are the paths of the containers' resources in Helm values.
type ValuePaths struct {
	// Path is for the only container of the workload.
	Path string
	// Containers has a path for each container; Path is not used then.
	Containers map[string]string
}

func (p ValuePaths) steps(container string) (targetkind.Place, error) {
	path := p.Path
	if len(p.Containers) > 0 {
		var ok bool
		if path, ok = p.Containers[container]; !ok {
			return nil, fmt.Errorf("container %s has no path in spec.writeBack.containers", container)
		}
	}
	if path == "" {
		return nil, fmt.Errorf("container %s has no value path", container)
	}
	return valueSteps(path)
}

// FluxRelease says where a file has the values of a HelmRelease.
type FluxRelease struct {
	// Name and Namespace select the HelmRelease. Name can be empty when the file
	// has only one.
	Name, Namespace string
	// ConfigMap has the values when it is set, and the HelmRelease uses it with
	// valuesFrom. ConfigMapKey is empty for the default.
	ConfigMap, ConfigMapKey string
	Values                  ValuePaths
}

// FluxResult is a changed file of Flux.
type FluxResult struct {
	Content []byte
	// Notes tell reviewers what they can't see in the change.
	Notes []string
	// Skipped lists containers that are not in the file.
	Skipped []string
}

// fluxValues are the values of a HelmRelease in a file.
type fluxValues struct {
	placeEditor
	// base is where the values are below the root.
	base targetkind.Place
	// what names them in messages.
	what string
	// key and text are the entry of the ConfigMap; nil for inline values.
	key, text *yaml.Node
	notes     []string
}

// UpdateHelmRelease writes updates to the values of a Flux HelmRelease: to its
// inline spec.values, or to the ConfigMap it reads. It refuses changes that
// other values of the file would override.
func UpdateHelmRelease(content []byte, release FluxRelease, updates []ResourceUpdate) (*FluxResult, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	paths := make([]targetkind.Place, len(updates))
	for i, u := range updates {
		if paths[i], err = release.Values.steps(u.ContainerName); err != nil {
			return nil, err
		}
	}
	v, err := findFluxValues(f, release)
	if err != nil {
		return nil, err
	}
	var leaves []targetkind.Place
	for i, u := range updates {
		_ = u.each(func(section, key string, _ *resource.Quantity) error {
			leaves = append(leaves, slices.Concat(paths[i], fieldPlace(section, key)))
			return nil
		})
	}
	if err := v.checkOverrides(f, release, paths, leaves); err != nil {
		return nil, err
	}

	for i, u := range updates {
		at := slices.Concat(v.base, paths[i])
		if n, err := v.at(at); err != nil {
			return nil, fmt.Errorf("container %s: %w", u.ContainerName, err)
		} else if n == nil && !u.Empty() {
			v.notes = append(v.notes, fmt.Sprintf("%s had no `%s`, so container `%s` got its values from the chart or from another source. Check that the chart reads this path.",
				v.what, paths[i], u.ContainerName))
		}
		if err := v.write(at, u); err != nil {
			return nil, fmt.Errorf("container %s: %w", u.ContainerName, err)
		}
	}
	if v.text != nil {
		if err := f.embed(v.key, v.text, v.file); err != nil {
			return nil, err
		}
	}
	return f.fluxResult(v.notes, nil)
}

// fluxResult renders a file and says so when that changes its formatting.
func (f *yamlFile) fluxResult(notes, skipped []string) (*FluxResult, error) {
	out, err := f.render()
	if err != nil {
		return nil, err
	}
	if _, ok := f.patchInPlace(); !ok && !slices.Equal(out, f.src) {
		if !f.equivalent(out) {
			return nil, errors.New("the file can't be written without changing other values")
		}
		notes = append(notes, "The values could not be changed in the text of the file, so the whole file was formatted again.")
	}
	return &FluxResult{Content: out, Notes: notes, Skipped: skipped}, nil
}

// ReadHelmRelease returns the requests and limits of a container in the values
// that UpdateHelmRelease changes; they are empty when there are none.
func ReadHelmRelease(content []byte, release FluxRelease, container string) (ResourceUpdate, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return ResourceUpdate{}, err
	}
	steps, err := release.Values.steps(container)
	if err != nil {
		return ResourceUpdate{}, err
	}
	v, err := findFluxValues(f, release)
	if err != nil {
		return ResourceUpdate{}, err
	}
	return readResources(container, valueNodeAt(v.root, slices.Concat(v.base, steps))), nil
}

func nodeAt(n *yaml.Node, p targetkind.Place) *yaml.Node {
	for _, s := range p {
		n = stepInto(n, s)
	}
	return n
}

// valueNodeAt is nodeAt for those who only read.
func valueNodeAt(n *yaml.Node, p targetkind.Place) *yaml.Node {
	for _, s := range p {
		n = readStep(n, s)
	}
	return n
}

func findFluxValues(f *yamlFile, release FluxRelease) (*fluxValues, error) {
	if release.ConfigMap != "" {
		return findConfigMapValues(f, release)
	}
	doc, err := findFluxObject(f, kindHelmRelease, groupHelmRelease, release.Name, release.Namespace)
	if err != nil {
		return nil, err
	}
	return &fluxValues{
		placeEditor: placeEditor{file: f, root: doc, shared: sharedNodes(doc), mayAdd: noNewItems},
		base:        fieldPlace("spec", "values"),
		what:        "`spec.values` of the HelmRelease",
	}, nil
}

func fieldPlace(fields ...string) targetkind.Place {
	out := make(targetkind.Place, len(fields))
	for i, f := range fields {
		out[i].Field = f
	}
	return out
}

// noNewItems refuses list items that are missing in Helm values: Helm replaces
// lists as a whole, and an item with only a name and resources is not enough.
func noNewItems(p targetkind.Place, i int) error {
	return fmt.Errorf("path not found: %s. Items of a list are not added", p[:i+1])
}

func findConfigMapValues(f *yamlFile, release FluxRelease) (*fluxValues, error) {
	key := cmp.Or(release.ConfigMapKey, defaultValuesKey)
	doc, err := findConfigMap(f, release.ConfigMap, release.Namespace)
	if err != nil {
		return nil, err
	}
	name := kindConfigMap + " " + release.ConfigMap
	if v := scalarValue(findKey(doc, "immutable")); v == "true" {
		return nil, fmt.Errorf("%s is immutable, so a change could not be applied", name)
	}
	if findKey(findKey(doc, "binaryData"), key) != nil {
		return nil, fmt.Errorf("%s has %s in binaryData, which is not changed", name, key)
	}
	outer := placeEditor{file: f, root: doc, shared: sharedNodes(doc)}
	text, err := outer.at(fieldPlace("data", key))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	data := findKey(doc, "data")
	if text == nil || text.Kind != yaml.ScalarNode {
		return nil, fmt.Errorf("%s has no text %q in data%s", name, key, listed("; it has ", mappingKeys(data)))
	}
	inner, err := embeddedYAML(text)
	if err != nil {
		return nil, fmt.Errorf("%s, key %s: %w", name, key, err)
	}
	root, err := inner.rootMapping(0)
	if err != nil {
		return nil, fmt.Errorf("%s, key %s: %w", name, key, err)
	}
	return &fluxValues{
		placeEditor: placeEditor{file: inner, root: root, shared: sharedNodes(root), mayAdd: noNewItems},
		what:        fmt.Sprintf("Key `%s` of ConfigMap `%s`", key, release.ConfigMap),
		key:         data.Content[findKeyIndex(data, key)], text: text,
	}, nil
}

func findConfigMap(f *yamlFile, name, namespace string) (*yaml.Node, error) {
	var found *yaml.Node
	secret := false
	for doc := range f.objects() {
		if !documentMatches(doc, ManifestTarget{Name: name}) || !namespaceMatches(doc, namespace) {
			continue
		}
		switch scalarValue(findKey(doc, "kind")) {
		case kindSecret:
			secret = true
		case kindConfigMap:
			if found != nil {
				return nil, fmt.Errorf("the file has several ConfigMaps %q; set spec.writeBack.flux.namespace", name)
			}
			found = doc
		}
	}
	switch {
	case found != nil:
		return found, nil
	case secret:
		return nil, fmt.Errorf("%s is a Secret, and Sartor doesn't change Secrets. Set the resources in spec.values of the HelmRelease or in a ConfigMap", name)
	}
	return nil, fmt.Errorf("ConfigMap %q not found in the file%s", name, listed("; it has ", f.objectNames()))
}

// objects returns the documents of a file that are mappings.
func (f *yamlFile) objects() func(yield func(*yaml.Node) bool) {
	return func(yield func(*yaml.Node) bool) {
		for i := range f.docs {
			if doc, err := f.rootMapping(i); err == nil && !yield(doc) {
				return
			}
		}
	}
}

// objectNames lists what is in the file, for messages.
func (f *yamlFile) objectNames() []string {
	var out []string
	for doc := range f.objects() {
		if kind := scalarValue(findKey(doc, "kind")); kind != "" {
			meta := findKey(doc, "metadata")
			name := kind + " " + scalarValue(findKey(meta, nameKey))
			if ns := scalarValue(findKey(meta, "namespace")); ns != "" {
				name = kind + " " + ns + "/" + scalarValue(findKey(meta, nameKey))
			}
			out = append(out, name)
		}
	}
	return out
}

const maxListed = 10

func listed(prefix string, names []string) string {
	switch {
	case len(names) == 0:
		return ""
	case len(names) > maxListed:
		return prefix + strings.Join(names[:maxListed], ", ") + fmt.Sprintf(" and %d more", len(names)-maxListed)
	}
	return prefix + strings.Join(names, ", ")
}

func mappingKeys(n *yaml.Node) []string {
	var out []string
	if n != nil && n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			out = append(out, n.Content[i].Value)
		}
	}
	return out
}

func namespaceMatches(doc *yaml.Node, namespace string) bool {
	ns := scalarValue(findKey(findKey(doc, "metadata"), "namespace"))
	return ns == "" || namespace == "" || ns == namespace
}

// findFluxObject returns the only document that is the object of Flux.
func findFluxObject(f *yamlFile, kind, group, name, namespace string) (*yaml.Node, error) {
	var found []*yaml.Node
	for doc := range f.objects() {
		gv, err := schema.ParseGroupVersion(scalarValue(findKey(doc, "apiVersion")))
		if err != nil || gv.Group != group || !documentMatches(doc, ManifestTarget{Kind: kind, Name: name}) || !namespaceMatches(doc, namespace) {
			continue
		}
		if !slices.Contains(fluxVersions[group], gv.Version) {
			return nil, fmt.Errorf("%s %q has the version %s, which is not known; known are %s",
				kind, scalarValue(findKey(findKey(doc, "metadata"), nameKey)), gv.Version, strings.Join(fluxVersions[group], ", "))
		}
		found = append(found, doc)
	}
	what := kind + " of " + group
	if name != "" {
		what = fmt.Sprintf("%s %q of %s", kind, name, group)
	}
	switch names := f.objectNames(); {
	case len(found) == 1:
		return found[0], nil
	case len(found) > 1 && name == "":
		return nil, fmt.Errorf("the file has several documents of kind %s, so spec.writeBack.flux.name must name one%s", kind, listed(": ", names))
	case len(found) > 1:
		return nil, fmt.Errorf("the file has several documents for %s, so spec.writeBack.flux.namespace must select one%s", what, listed(": ", names))
	case len(names) == 0:
		return nil, fmt.Errorf("%s not found: the file has no Kubernetes resource. For a values file, use write-back type helm", what)
	case kind == kindKustomization && slices.ContainsFunc(slices.Collect(f.objects()), isKustomizeFile):
		return nil, fmt.Errorf("%s not found: the Kustomization in the file is the configuration of kustomize itself. "+
			"Use write-back type kustomize with the path of a patch file", what)
	default:
		return nil, fmt.Errorf("%s not found in the file%s", what, listed("; it has ", names))
	}
}

func isKustomizeFile(doc *yaml.Node) bool {
	return strings.HasPrefix(scalarValue(findKey(doc, "apiVersion")), "kustomize.config.k8s.io/")
}

// checkOverrides refuses an update that has no effect. Helm merges the plain
// valuesFrom entries in their order, then spec.values, then the valuesFrom
// entries with a targetPath, and the last one wins. leaves are the values that
// change, and paths the sections with them.
func (v *fluxValues) checkOverrides(f *yamlFile, release FluxRelease, paths, leaves []targetkind.Place) error {
	if v.text == nil {
		if err := checkTargetPaths(v.root, paths); err != nil {
			return err
		}
		v.notePostRenderers(v.root)
		return nil
	}
	visible := false
	for doc := range f.objects() {
		if !strings.HasPrefix(scalarValue(findKey(doc, "apiVersion")), groupHelmRelease+"/") ||
			!documentMatches(doc, ManifestTarget{Kind: kindHelmRelease, Name: release.Name}) || !namespaceMatches(doc, release.Namespace) {
			continue
		}
		used, err := v.checkRelease(f, doc, release, paths, leaves)
		if err != nil {
			return err
		}
		visible = visible || used
	}
	if !visible {
		v.notes = append(v.notes, "The HelmRelease that uses this ConfigMap is not in the file. "+
			"Check that neither its `spec.values` nor a later `valuesFrom` entry sets the same values, because those would win.")
	}
	return nil
}

// checkRelease reports whether a HelmRelease reads the ConfigMap, and refuses
// the change when it doesn't use the values.
func (v *fluxValues) checkRelease(f *yamlFile, doc *yaml.Node, release FluxRelease, paths, leaves []targetkind.Place) (bool, error) {
	name := kindHelmRelease + " " + scalarValue(findKey(findKey(doc, "metadata"), nameKey))
	key := cmp.Or(release.ConfigMapKey, defaultValuesKey)
	used := false
	for _, e := range valuesFrom(doc) {
		if !used {
			if e.kind == kindConfigMap && e.name == release.ConfigMap && e.key == key {
				if e.targetPath != "" {
					return false, fmt.Errorf("%s uses key %s of ConfigMap %s as the single value %s, not as values", name, key, release.ConfigMap, e.targetPath)
				}
				used = true
			}
			continue
		}
		if e.targetPath != "" {
			continue // checkTargetPaths looks at all of them.
		}
		later, err := findConfigMapValues(f, FluxRelease{Namespace: release.Namespace, ConfigMap: e.name, ConfigMapKey: e.key})
		if e.kind != kindConfigMap || err != nil {
			v.notes = append(v.notes, fmt.Sprintf("%s reads %s `%s` after this ConfigMap. Check that it doesn't set the same values, because those would win.", name, e.kind, e.name))
			continue
		}
		if err := overriddenBy(later.root, nil, leaves, fmt.Sprintf("ConfigMap %s, which %s reads later", e.name, name)); err != nil {
			return true, err
		}
	}
	if !used {
		return false, nil
	}
	if err := checkTargetPaths(doc, paths); err != nil {
		return true, err
	}
	v.notePostRenderers(doc)
	return true, overriddenBy(doc, fieldPlace("spec", "values"), leaves, "spec.values of "+name)
}

// overriddenBy refuses changes of values that other values set too.
func overriddenBy(root *yaml.Node, base targetkind.Place, leaves []targetkind.Place, by string) error {
	for _, leaf := range leaves {
		if nodeAt(root, slices.Concat(base, leaf)) != nil {
			return fmt.Errorf("a change would have no effect: %s also sets %s and wins", by, leaf)
		}
	}
	return nil
}

type valuesEntry struct{ kind, name, key, targetPath string }

func valuesFrom(release *yaml.Node) []valuesEntry {
	list := findKey(findKey(release, "spec"), "valuesFrom")
	if list == nil {
		return nil
	}
	if list.Kind == yaml.AliasNode {
		list = list.Alias
	}
	out := make([]valuesEntry, 0, len(list.Content))
	for _, e := range list.Content {
		if e.Kind == yaml.AliasNode {
			e = e.Alias
		}
		out = append(out, valuesEntry{
			kind: scalarValue(findKey(e, "kind")), name: scalarValue(findKey(e, nameKey)),
			key: cmp.Or(scalarValue(findKey(e, "valuesKey")), defaultValuesKey), targetPath: scalarValue(findKey(e, "targetPath")),
		})
	}
	return out
}

func checkTargetPaths(release *yaml.Node, paths []targetkind.Place) error {
	for _, e := range valuesFrom(release) {
		for _, p := range paths {
			if e.targetPath != "" && overlaps(p, targetPathSteps(e.targetPath)) {
				return fmt.Errorf("a change of %s would have no effect: valuesFrom sets %s from %s %s with targetPath, which always wins",
					p, e.targetPath, e.kind, e.name)
			}
		}
	}
	return nil
}

// OverridingTargetPath returns the first of the target paths of valuesFrom in a
// HelmRelease that sets something at or above one of the value paths, or below
// it, and "" when none does.
func OverridingTargetPath(values ValuePaths, targetPaths []string) string {
	paths := slices.Collect(maps.Values(values.Containers))
	if len(paths) == 0 {
		paths = []string{values.Path}
	}
	for _, targetPath := range targetPaths {
		for _, path := range paths {
			steps, err := valueSteps(path)
			if err == nil && targetPath != "" && overlaps(steps, targetPathSteps(targetPath)) {
				return targetPath
			}
		}
	}
	return ""
}

// targetPathSteps splits a path in the syntax of helm's --set.
func targetPathSteps(path string) targetkind.Place {
	var out targetkind.Place
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, targetkind.PlaceStep{Field: cur.String()})
			cur.Reset()
		}
	}
	for i := 0; i < len(path); i++ {
		switch c := path[i]; c {
		case '\\':
			if i++; i < len(path) {
				cur.WriteByte(path[i])
			}
		case '.':
			flush()
		case '[':
			flush()
			end := strings.IndexByte(path[i:], ']')
			if end < 0 {
				return out
			}
			index, _ := strconv.Atoi(path[i+1 : i+end])
			out = append(out, targetkind.PlaceStep{Item: true, Index: index})
			i += end
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out
}

// overlaps reports whether one path contains the other. An item by name can be
// any item by index.
func overlaps(a, b targetkind.Place) bool {
	for i := range min(len(a), len(b)) {
		if a[i].Item != b[i].Item || !a[i].Item && a[i].Field != b[i].Field {
			return false
		}
	}
	return true
}

func (v *fluxValues) notePostRenderers(release *yaml.Node) {
	if mentions(findKey(findKey(release, "spec"), "postRenderers"), resourcesKey) {
		v.notes = append(v.notes, "`spec.postRenderers` of the HelmRelease changes `resources` after the chart is rendered. Check that it doesn't replace these values.")
	}
}

// mentions reports whether a text is in a key or value below n.
func mentions(n *yaml.Node, texts ...string) bool {
	if n == nil {
		return false
	}
	if n.Kind == yaml.AliasNode {
		return mentions(n.Alias, texts...)
	}
	if n.Kind == yaml.ScalarNode {
		return slices.ContainsFunc(texts, func(t string) bool { return strings.Contains(n.Value, t) })
	}
	return slices.ContainsFunc(n.Content, func(c *yaml.Node) bool { return mentions(c, texts...) })
}
