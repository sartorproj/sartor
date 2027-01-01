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
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Edit is one value that is different in two versions of a YAML file.
type Edit struct {
	// Object is what the document describes, or nil for one that isn't a manifest.
	Object *EditedObject `json:"object,omitempty"`
	// Document is the number of the document in the file, from 1. It is only set when Object
	// doesn't say which one it is.
	Document int `json:"document,omitempty"`
	// Field is where the value is, such as spec.template.spec.containers[name=app].resources.limits.cpu.
	Field string `json:"field"`
	// From and To are nil where there is no value.
	From *string `json:"from,omitempty"`
	To   *string `json:"to,omitempty"`

	// Outer and Inner describe what the value is for. Inner is the resource in a List or in a
	// patch of a Kustomization, and nil elsewhere.
	Outer *Subject `json:"-"`
	Inner *Subject `json:"-"`
}

// EditedObject names a manifest.
type EditedObject struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// Subject is a resource that a value is for. Name is empty when the file doesn't say it.
type Subject struct {
	EditedObject
	// Scales is the workload that an autoscaler names.
	Scales *EditedObject
	// Into is the namespace that a HelmRelease, a Kustomization or an Application puts its
	// resources in.
	Into string
	// Selected means that the target of a patch says what it is for. Then a field can be a regular
	// expression, and an empty one stands for everything.
	Selected bool
	// Placed are the namespaces of other manifests in the file with the same kind and name. It is
	// only set when Namespace is empty.
	Placed []string
}

func (c *comparison) subjectOf(n *yaml.Node) *Subject {
	s := &Subject{EditedObject: EditedObject{Kind: scalarAt(n, "kind"), Name: scalarAt(n, "metadata", "name"), Namespace: scalarAt(n, "metadata", "namespace")}}
	if s.Kind == "" {
		return nil
	}
	if s.Namespace == "" {
		s.Placed = c.placed[s.EditedObject]
	}
	for _, ref := range []string{"targetRef", "scaleTargetRef"} {
		if name := scalarAt(n, "spec", ref, "name"); name != "" {
			s.Scales = &EditedObject{Kind: cmp.Or(scalarAt(n, "spec", ref, "kind"), "Deployment"), Name: name}
		}
	}
	switch s.Kind {
	case "HelmRelease", kindKustomization:
		s.Into = scalarAt(n, "spec", "targetNamespace")
	case "Application":
		s.Into = scalarAt(n, "spec", "destination", "namespace")
	}
	return s
}

// selected returns what the target of a patch selects. The patch itself can have any name then.
func selected(target *yaml.Node) *Subject {
	field := func(key string) string {
		pattern := scalarAt(target, key)
		if text := strings.ReplaceAll(pattern, `\`, ""); regexp.QuoteMeta(text) == pattern {
			return text
		}
		return pattern
	}
	return &Subject{EditedObject: EditedObject{Kind: field("kind"), Name: field("name"), Namespace: field("namespace")}, Selected: true}
}

// placedIn returns the namespaces of the manifests in docs, by their kind and name.
func placedIn(docs []*yaml.Node) map[EditedObject][]string {
	out := map[EditedObject][]string{}
	add := func(n *yaml.Node) {
		if o := objectOf(n); o != nil && o.Namespace != "" {
			key := EditedObject{Kind: o.Kind, Name: o.Name}
			out[key] = append(out[key], o.Namespace)
		}
	}
	for _, d := range docs {
		add(d)
		if root := followed(d); root != nil && root.Kind == yaml.MappingNode && isList(scalarAt(root, "kind")) {
			if list := followed(findKey(root, "items")); list != nil && list.Kind == yaml.SequenceNode {
				for _, item := range list.Content {
					add(item)
				}
			}
		}
	}
	return out
}

func isList(kind string) bool { return strings.HasSuffix(kind, "List") }

const (
	maxCompared      = 1_000_000
	maxComparedDepth = 200
	maxComparedValue = 200
)

// Compare returns every value that is different in after, also where only an anchor or the YAML
// in a text has it. Comments and formatting don't count. It returns an error when it can't show
// a difference.
func Compare(before, after []byte) ([]Edit, error) {
	c, err := compared(before, after)
	if err != nil {
		return nil, err
	}
	return c.edits, nil
}

// OverLimit returns the first resource, such as memory, of which something in after requests more than
// its limit, and didn't in before. It looks at the same places as Compare, and has the same errors.
func OverLimit(before, after []byte) (string, error) {
	c, err := compared(before, after)
	if err != nil {
		return "", err
	}
	return c.overLimit, nil
}

func compared(before, after []byte) (*comparison, error) {
	var docs [2][]*yaml.Node
	for i, content := range [][]byte{before, after} {
		f, err := parseYAMLFile(content)
		if err != nil {
			return nil, err
		}
		docs[i] = f.docs
	}
	c := &comparison{placed: placedIn(docs[1])}
	all, clear := pairDocuments(docs[0], docs[1])
	for _, d := range all {
		doc := cmpNode(d.after, d.before)
		c.object, c.document, c.outer = objectOf(doc), 0, c.subjectOf(doc)
		c.kind = scalarAt(doc, "kind")
		if !clear {
			c.document = d.number
		}
		if err := c.compare("", d.before, d.after, 0); err != nil {
			return nil, err
		}
	}
	return c, nil
}

type comparison struct {
	object   *EditedObject
	document int
	// kind is that of the document, also when it has no name.
	kind         string
	outer, inner *Subject
	placed       map[EditedObject][]string
	edits        []Edit
	overLimit    string
	seen         int
}

type documentPair struct {
	number        int
	before, after *yaml.Node
}

func cmpNode(a, b *yaml.Node) *yaml.Node {
	if a != nil {
		return a
	}
	return b
}

// pairDocuments pairs the documents that describe the same object. When that isn't clear, it
// pairs them by their place and returns false. A single document is always clear.
func pairDocuments(before, after []*yaml.Node) (all []documentPair, clear bool) {
	index := func(docs []*yaml.Node) map[EditedObject]*yaml.Node {
		out := map[EditedObject]*yaml.Node{}
		for _, d := range docs {
			o := objectOf(d)
			if o == nil || out[*o] != nil {
				return nil
			}
			out[*o] = d
		}
		return out
	}
	was, is := index(before), index(after)
	if was == nil || is == nil {
		for i := range max(len(before), len(after)) {
			d := documentPair{number: i + 1}
			if i < len(before) {
				d.before = before[i]
			}
			if i < len(after) {
				d.after = after[i]
			}
			all = append(all, d)
		}
		return all, len(all) == 1
	}
	for _, d := range before {
		all = append(all, documentPair{before: d, after: is[*objectOf(d)]})
	}
	for _, d := range after {
		if was[*objectOf(d)] == nil {
			all = append(all, documentPair{after: d})
		}
	}
	return all, true
}

// scalarAt returns the text at a path of keys, or "".
func scalarAt(n *yaml.Node, path ...string) string {
	for _, key := range path {
		if n = followed(n); n == nil || n.Kind != yaml.MappingNode {
			return ""
		}
		i := findKeyIndex(n, key)
		if i < 0 {
			return ""
		}
		n = n.Content[i+1]
	}
	if n = followed(n); n == nil || n.Kind != yaml.ScalarNode || n.ShortTag() == tagNull {
		return ""
	}
	return n.Value
}

func objectOf(n *yaml.Node) *EditedObject {
	o := EditedObject{Kind: scalarAt(n, "kind"), Name: scalarAt(n, "metadata", "name"), Namespace: scalarAt(n, "metadata", "namespace")}
	if o.Kind == "" || o.Name == "" {
		return nil
	}
	return &o
}

// followed returns the node that n stands for, or nil when there is none.
func followed(n *yaml.Node) *yaml.Node {
	for range maxComparedDepth {
		switch {
		case n == nil:
			return nil
		case n.Kind == yaml.AliasNode:
			n = n.Alias
		case n.Kind == yaml.DocumentNode:
			if len(n.Content) == 0 {
				return nil
			}
			n = n.Content[0]
		default:
			return n
		}
	}
	return nil
}

// empty tells whether n has no value of its own.
func empty(n *yaml.Node) bool {
	return n == nil || n.Kind == yaml.ScalarNode && n.ShortTag() == tagNull || n.Kind != yaml.ScalarNode && len(n.Content) == 0
}

func (c *comparison) compare(path string, a, b *yaml.Node, depth int) error {
	if c.seen++; c.seen > maxCompared || depth > maxComparedDepth {
		return errors.New("the file is too large or too deep to tell what changes in it")
	}
	a, b = followed(a), followed(b)
	switch {
	case a == nil && b == nil:
		return nil
	case empty(a) && empty(b), a != nil && a.Kind == yaml.ScalarNode && b != nil && b.Kind == yaml.ScalarNode:
		return c.scalars(path, a, b, depth)
	case empty(a) && b.Kind != yaml.ScalarNode:
		a = nil // Its values say enough.
	case empty(b) && a.Kind != yaml.ScalarNode:
		b = nil
	case a != nil && b != nil && a.Kind != b.Kind:
		if err := c.compare(path, a, nil, depth+1); err != nil {
			return err
		}
		return c.compare(path, nil, b, depth+1)
	}
	switch cmpNode(a, b).Kind {
	case yaml.MappingNode:
		return c.mappings(path, a, b, depth)
	case yaml.SequenceNode:
		return c.sequences(path, a, b, depth)
	}
	return c.scalars(path, a, b, depth)
}

func (c *comparison) mappings(path string, a, b *yaml.Node, depth int) error {
	was, keys, err := c.fields(a, depth)
	if err != nil {
		return err
	}
	is, more, err := c.fields(b, depth)
	if err != nil {
		return err
	}
	for _, key := range more {
		if _, ok := was[key]; !ok {
			keys = append(keys, key)
		}
	}
	edits := len(c.edits)
	for _, key := range keys {
		if err := c.compare(join(path, key), was[key], is[key], depth+1); err != nil {
			return err
		}
	}
	for _, res := range []string{resourceCPU, resourceMemory} {
		if c.overLimit == "" && len(c.edits) > edits && requestsTooMuch(is, res) && !requestsTooMuch(was, res) {
			c.overLimit = res
		}
	}
	return nil
}

// requestsTooMuch tells whether the fields of resources have a request above its limit.
func requestsTooMuch(fields map[string]*yaml.Node, res string) bool {
	request, limit := parseQuantity(readKey(fields["requests"], res)), parseQuantity(readKey(fields["limits"], res))
	return request != nil && limit != nil && request.Cmp(*limit) > 0
}

// fields returns the values of a mapping with those that it merges, and their keys in order.
func (c *comparison) fields(n *yaml.Node, depth int) (map[string]*yaml.Node, []string, error) {
	out, keys, merged := map[string]*yaml.Node{}, []string{}, []*yaml.Node{}
	if n == nil {
		return out, keys, nil
	}
	if c.seen++; c.seen > maxCompared || depth > maxComparedDepth {
		return nil, nil, errors.New("the file is too large or too deep to tell what changes in it")
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, value := followed(n.Content[i]), n.Content[i+1]
		if key == nil || key.Kind != yaml.ScalarNode {
			return nil, nil, fmt.Errorf("line %d: a key that isn't a text can't be compared", n.Content[i].Line)
		}
		if key.ShortTag() == "!!merge" {
			if value = followed(value); value != nil && value.Kind == yaml.SequenceNode {
				merged = append(merged, value.Content...)
			} else {
				merged = append(merged, value)
			}
			continue
		}
		if _, ok := out[key.Value]; ok {
			return nil, nil, fmt.Errorf("line %d: the key %q is there twice", key.Line, key.Value)
		}
		out[key.Value], keys = value, append(keys, key.Value)
	}
	for _, m := range merged {
		if m = followed(m); m == nil || m.Kind != yaml.MappingNode {
			continue
		}
		more, order, err := c.fields(m, depth+1)
		if err != nil {
			return nil, nil, err
		}
		for _, key := range order {
			if _, ok := out[key]; !ok {
				out[key], keys = more[key], append(keys, key)
			}
		}
	}
	return out, keys, nil
}

func (c *comparison) sequences(path string, a, b *yaml.Node, depth int) error {
	was, keys := items(a)
	is, more := items(b)
	if was == nil || is == nil {
		was, keys = numbered(a)
		is, more = numbered(b)
	}
	for _, key := range more {
		if _, ok := was[key]; !ok {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		around := c.inner
		if around == nil {
			c.inner = c.within(path, cmpNode(is[key], was[key]))
		}
		err := c.compare(path+"["+key+"]", was[key], is[key], depth+1)
		if c.inner = around; err != nil {
			return err
		}
	}
	return nil
}

// within returns what an item of a list is for, if it is a resource of a List or a patch with a
// target.
func (c *comparison) within(path string, item *yaml.Node) *Subject {
	switch {
	case path == "items" && isList(c.kind):
		return c.subjectOf(item)
	case c.kind == kindKustomization && (path == "spec.patches" || path == "spec.patchesJson6902"):
		if item = followed(item); item != nil && item.Kind == yaml.MappingNode {
			if target := followed(findKey(item, "target")); target != nil && target.Kind == yaml.MappingNode {
				return selected(target)
			}
		}
	}
	return nil
}

// items returns the items of a list by what identifies them, or nil when that isn't possible.
func items(n *yaml.Node) (map[string]*yaml.Node, []string) {
	out, keys := map[string]*yaml.Node{}, []string{}
	if n == nil {
		return out, keys
	}
	for _, item := range n.Content {
		key := itemKey(item)
		if key == "" || out[key] != nil {
			return nil, nil
		}
		out[key], keys = item, append(keys, key)
	}
	return out, keys
}

func numbered(n *yaml.Node) (map[string]*yaml.Node, []string) {
	out, keys := map[string]*yaml.Node{}, []string{}
	if n == nil {
		return out, keys
	}
	for i, item := range n.Content {
		key := strconv.Itoa(i)
		out[key], keys = item, append(keys, key)
	}
	return out, keys
}

func itemKey(n *yaml.Node) string {
	if o := objectOf(n); o != nil {
		return label(o)
	}
	for _, key := range []string{"name", "containerName"} {
		if v := scalarAt(n, key); v != "" {
			return key + "=" + plain(v)
		}
	}
	if kind := scalarAt(n, "type"); kind != "" { // Metrics of an HPA and triggers of KEDA.
		key := "type=" + plain(kind)
		for _, of := range []string{"resource", "containerResource"} {
			if v := scalarAt(n, of, "name"); v != "" {
				key += ",name=" + plain(v)
			}
		}
		for _, v := range []string{scalarAt(n, "containerResource", "container"), scalarAt(n, "metadata", "containerName")} {
			if v != "" {
				key += ",container=" + plain(v)
			}
		}
		return key
	}
	if v := scalarAt(n, "path"); v != "" && scalarAt(n, "op") != "" { // Operations of a JSON patch.
		return "path=" + plain(v)
	}
	return ""
}

func label(o *EditedObject) string {
	if o.Namespace != "" {
		return plain(o.Kind) + "/" + plain(o.Namespace) + "/" + plain(o.Name)
	}
	return plain(o.Kind) + "/" + plain(o.Name)
}

var (
	plainKey   = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	plainValue = regexp.MustCompile(`^[A-Za-z0-9_./~-]+$`)
)

func plain(v string) string {
	if plainValue.MatchString(v) {
		return v
	}
	return strconv.Quote(v)
}

func join(path, key string) string {
	switch {
	case !plainKey.MatchString(key):
		return path + "[" + strconv.Quote(key) + "]"
	case path == "":
		return key
	}
	return path + "." + key
}

func (c *comparison) scalars(path string, a, b *yaml.Node, depth int) error {
	if a != nil && b != nil && a.Kind == b.Kind && a.Value == b.Value && a.ShortTag() == b.ShortTag() {
		return nil
	}
	docsA, okA := embedded(a)
	docsB, okB := embedded(b)
	if okA && okB {
		return c.texts(path, docsA, docsB, depth)
	}
	from, err := shown(path, a)
	if err != nil {
		return err
	}
	to, err := shown(path, b)
	if err != nil {
		return err
	}
	if from != nil && to != nil && *from == *to { // Such as the number 1 and the text "1".
		for _, v := range []struct {
			n    *yaml.Node
			text *string
		}{{a, from}, {b, to}} {
			if v.n.ShortTag() == tagStr {
				*v.text = strconv.Quote(*v.text)
			}
		}
	}
	c.edits = append(c.edits, Edit{Object: c.object, Document: c.document, Field: path, From: from, To: to, Outer: c.outer, Inner: c.inner})
	return nil
}

// embedded returns the documents in a text that is YAML or JSON itself. It returns none and true
// when there is no text.
func embedded(n *yaml.Node) ([]*yaml.Node, bool) {
	if n == nil {
		return nil, true
	}
	if n.Kind != yaml.ScalarNode || n.ShortTag() != tagStr || !strings.ContainsAny(n.Value, "\n{[") {
		return nil, false
	}
	f, err := parseYAMLFile([]byte(n.Value))
	if err != nil {
		return nil, false
	}
	return f.docs, !slices.ContainsFunc(f.docs, func(d *yaml.Node) bool {
		root := followed(d)
		return root != nil && root.Kind == yaml.ScalarNode && root.ShortTag() != tagNull
	})
}

func (c *comparison) texts(path string, a, b []*yaml.Node, depth int) error {
	all, clear := pairDocuments(a, b)
	for _, d := range all {
		at := path
		if o := objectOf(cmpNode(d.after, d.before)); o != nil && clear {
			at += "[" + label(o) + "]"
		} else if !clear {
			at += "[" + strconv.Itoa(d.number-1) + "]"
		}
		around := c.inner
		if around == nil && c.kind == kindKustomization {
			c.inner = c.subjectOf(cmpNode(d.after, d.before))
			if c.inner != nil {
				c.inner.Placed = nil // The patch can be for one of them.
			}
		}
		err := c.compare(at, d.before, d.after, depth+1)
		if c.inner = around; err != nil {
			return err
		}
	}
	return nil
}

// shown returns the text for a value without values below it.
func shown(path string, n *yaml.Node) (*string, error) {
	var text string
	switch {
	case n == nil:
		return nil, nil
	case n.Kind == yaml.MappingNode:
		text = "{}"
	case n.Kind == yaml.SequenceNode:
		text = "[]"
	case n.ShortTag() == tagNull:
		text = "null"
	case strings.Contains(n.Value, "\n") || len(n.Value) > maxComparedValue:
		field, _, _ := strings.Cut(path, "[") // The rest can name something that not everybody may know.
		return nil, fmt.Errorf("a text in %s changes, and it can't be told which values in it", cmp.Or(field, "the file"))
	default:
		text = n.Value
	}
	return &text, nil
}
