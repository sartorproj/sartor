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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"
)

const (
	repositoryRoot = "../.."
	keepsUnknown   = "x-kubernetes-preserve-unknown-fields"
)

var documentSeparator = regexp.MustCompile(`(?m)^---\s*$`)

func splitDocuments(data []byte) []string { return documentSeparator.Split(string(data), -1) }

// release is an entry of hack/crds/sources.json.
type release struct {
	Preset string `json:"preset"`
	Ref    string `json:"ref"`
	Fixed  bool   `json:"fixed"`
	Files  []struct {
		Path string `json:"path"`
	} `json:"files"`
}

// upstreamCRD is a CRD of an operator, as JSON.
type upstreamCRD struct {
	release release
	object  map[string]any
}

// upstreamCRDs returns the CRDs that "make upstream-crds" downloads, by kind.
func upstreamCRDs(t *testing.T) map[schema.GroupKind][]upstreamCRD {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repositoryRoot, "hack/crds/sources.json"))
	require.NoError(t, err)
	var releases []release
	require.NoError(t, json.Unmarshal(data, &releases))
	out := map[schema.GroupKind][]upstreamCRD{}
	for _, r := range releases {
		for _, f := range r.Files {
			file := filepath.Join(repositoryRoot, "bin/crds", r.Preset+"-"+r.Ref, path.Base(f.Path))
			data, err := os.ReadFile(file)
			if errors.Is(err, os.ErrNotExist) && os.Getenv("SARTOR_REQUIRE_UPSTREAM_CRDS") == "" {
				t.Skipf("%s is missing, run make upstream-crds", file)
			}
			require.NoError(t, err)
			for _, doc := range splitDocuments(data) {
				var object map[string]any
				require.NoError(t, yaml.Unmarshal([]byte(doc), &object))
				if object["kind"] != "CustomResourceDefinition" {
					continue
				}
				gk := schema.GroupKind{Group: field[string](object, "spec", "group"), Kind: field[string](object, "spec", "names", "kind")}
				out[gk] = append(out[gk], upstreamCRD{r, object})
			}
		}
	}
	return out
}

func field[T any](m map[string]any, names ...string) T {
	var cur any = m
	for _, p := range names {
		next, _ := cur.(map[string]any)
		cur = next[p]
	}
	v, _ := cur.(T)
	return v
}

// schemas returns the schema of each served version.
func (c upstreamCRD) schemas() map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, v := range field[[]any](c.object, "spec", "versions") {
		if v, ok := v.(map[string]any); ok && v["served"] == true {
			out[field[string](v, "name")] = field[map[string]any](v, "schema", "openAPIV3Schema")
		}
	}
	return out
}

// untyped are the paths of pod templates that the CRDs accept without a schema.
// The part below them is checked with the schema of a PodTemplateSpec.
var untyped = map[string]struct{ path, below string }{
	"Elasticsearch":                {"item.podTemplate", ""},
	"ClickHouseInstallation":       {"item.spec", "spec"},
	"ClickHouseKeeperInstallation": {"item.spec", "spec"},
}

// notYet has the pinned old release that doesn't have a component yet.
var notYet = map[string]string{"extra-metrics": "0.51.0"}

// schemaChecker checks the paths of a definition against the schema of a CRD.
type schemaChecker struct {
	kind              string
	root, podTemplate map[string]any
	// ref is the release the CRD is from.
	ref string
	// visited are the last fields of the paths that were found, with the
	// properties they are in.
	visited []property
}

type property struct {
	path       string
	properties map[string]any
	field      string
}

func (s *schemaChecker) at(p Path, item map[string]any) (map[string]any, error) {
	cur := s.root
	if p.item {
		cur = item
	}
	steps := p.steps
	if u, ok := untyped[s.kind]; ok && p.item {
		prefix := parsePath(u.path).steps
		if len(steps) >= len(prefix) && slices.Equal(steps[:len(prefix)], prefix) {
			node := child(cur, prefix[0].field)
			if node == nil {
				return nil, fmt.Errorf("%s: no field %q", p, prefix[0].field)
			}
			if node[keepsUnknown] != true {
				return nil, fmt.Errorf("%s now has a schema: remove it from untyped", u.path)
			}
			s.visited = append(s.visited, property{p.raw, field[map[string]any](cur, "properties"), prefix[0].field})
			cur, steps = s.podTemplate, steps[len(prefix):]
			if u.below != "" {
				cur = child(cur, u.below)
			}
		}
	}
	for _, step := range steps {
		next := child(cur, step.field)
		if next == nil {
			return nil, fmt.Errorf("%s: no field %q", p, step.field)
		}
		s.visited = append(s.visited, property{p.raw, field[map[string]any](cur, "properties"), step.field})
		cur = next
		if step.name != "" {
			cur = field[map[string]any](cur, "items")
			if child(cur, "name") == nil {
				return nil, fmt.Errorf("%s: %s is not a list of named items", p, step.field)
			}
		}
	}
	return cur, nil
}

func child(s map[string]any, name string) map[string]any {
	return field[map[string]any](s, "properties", name)
}

func (s *schemaChecker) check(k *Kind) error {
	errs := make([]error, 0, len(k.Components))
	for _, c := range k.Components {
		if notYet[c.Name.raw] != s.ref {
			errs = append(errs, s.checkComponent(c))
		}
	}
	return errors.Join(errs...)
}

func (s *schemaChecker) checkComponent(c Component) error {
	var errs []error
	var item map[string]any
	// want checks that the path exists and has the type and the fields.
	want := func(p Path, typ string, fields ...string) map[string]any {
		if p.IsZero() {
			return nil
		}
		node, err := s.at(p, item)
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		if typ != "" && node["type"] != typ {
			errs = append(errs, fmt.Errorf("%s is of type %v, want %s", p, node["type"], typ))
		}
		for _, f := range fields {
			if child(node, f) == nil {
				errs = append(errs, fmt.Errorf("%s has no field %q", p, f))
			}
		}
		return node
	}
	resources := func(p Path) {
		node := want(p, "object", "requests", "limits")
		for _, list := range []string{"requests", "limits"} {
			l := child(node, list)
			if l == nil {
				continue
			}
			if l["additionalProperties"] == nil && l[keepsUnknown] != true && (child(l, "cpu") == nil || child(l, "memory") == nil) {
				errs = append(errs, fmt.Errorf("%s.%s doesn't accept cpu and memory", p, list))
			}
		}
	}
	if list := want(c.ForEach, "array"); list != nil {
		item = field[map[string]any](list, "items")
	}
	for _, t := range []Template{c.Name, c.Pods.Name} {
		for _, part := range t.parts {
			want(part.item, "string")
		}
	}
	want(c.When, "")
	want(c.Replicas, "integer")
	want(c.TemplateRef, "object", "apiVersion", "kind", "name")
	if spec := want(c.PodSpec, "object", "containers", "initContainers"); spec != nil {
		for _, list := range []string{"containers", "initContainers"} {
			if child(field[map[string]any](child(spec, list), "items"), "resources") == nil {
				errs = append(errs, fmt.Errorf("%s.%s has no resources", c.PodSpec, list))
			}
		}
	}
	for _, ct := range c.Containers {
		want(ct.When, "")
		resources(ct.Resources)
		resources(ct.OverriddenBy)
		resources(ct.InheritsFrom)
		for _, m := range ct.MemorySettings {
			if m.Field.IsZero() {
				continue
			}
			// The parameters of PostgreSQL are a map without field names.
			parent := m.Field
			last := parent.steps[len(parent.steps)-1].field
			parent.steps = parent.steps[:len(parent.steps)-1]
			if node := want(parent, "object"); node != nil && node["additionalProperties"] == nil && child(node, last) == nil {
				errs = append(errs, fmt.Errorf("%s: no field %q", m.Field, last))
			}
		}
	}
	return errors.Join(errs...)
}

func podTemplateSchema(t *testing.T, crds map[schema.GroupKind][]upstreamCRD) map[string]any {
	t.Helper()
	rollouts := crds[schema.GroupKind{Group: "argoproj.io", Kind: "Rollout"}]
	require.NotEmpty(t, rollouts)
	podTemplate := field[map[string]any](rollouts[0].schemas()["v1alpha1"], "properties", "spec", "properties", "template")
	require.NotNil(t, child(podTemplate, "spec"))
	return podTemplate
}

func checkNames(o Object, crd map[string]any) error {
	if got := field[string](crd, "spec", "names", "plural"); got != o.Resource {
		return fmt.Errorf("the resource of %s is %q, not %q", o.Kind, got, o.Resource)
	}
	if got := field[string](crd, "spec", "scope"); got != "Namespaced" {
		return fmt.Errorf("%s is %s", o.Kind, got)
	}
	return nil
}

// TestPresets_MatchUpstreamCRDs fails when an operator moves or renames a field
// that a preset uses.
func TestPresets_MatchUpstreamCRDs(t *testing.T) {
	crds := upstreamCRDs(t)
	podTemplate := podTemplateSchema(t, crds)
	for _, s := range Presets() {
		if s.Name == "kubernetes-batch" {
			continue // Built into Kubernetes; TestCluster creates them.
		}
		objects := make([]Object, 0, len(s.Intermediates)+len(s.Kinds))
		for _, i := range s.Intermediates {
			objects = append(objects, i.Object)
		}
		for _, k := range s.Kinds {
			objects = append(objects, k.Object)
		}
		for _, o := range objects {
			t.Run(s.Name+"/"+o.Kind, func(t *testing.T) {
				require.NotEmpty(t, crds[o.GroupKind()], "no upstream CRD of %s", o.GroupKind())
				tested := map[string]bool{}
				for _, crd := range crds[o.GroupKind()] {
					assert.Equal(t, s.Name, crd.release.Preset)
					assert.NoError(t, checkNames(o, crd.object))
					usable := false
					for version, root := range crd.schemas() {
						if !slices.Contains(o.Versions, version) {
							continue
						}
						usable, tested[version] = true, true
						for _, i := range s.Intermediates {
							if i.GroupKind() == o.GroupKind() && !i.Pods.IsZero() {
								_, err := (&schemaChecker{kind: o.Kind, root: root}).at(i.Pods, nil)
								assert.NoError(t, err, "%s %s", crd.release.Ref, version)
							}
						}
						for i := range s.Kinds {
							if s.Kinds[i].GroupKind() == o.GroupKind() {
								checker := &schemaChecker{kind: o.Kind, root: root, podTemplate: podTemplate, ref: crd.release.Ref}
								assert.NoError(t, checker.check(&s.Kinds[i]), "%s %s", crd.release.Ref, version)
							}
						}
					}
					assert.True(t, usable, "%s serves none of %v", crd.release.Ref, o.Versions)
				}
				for _, v := range o.Versions {
					assert.True(t, tested[v], "version %s isn't in any upstream CRD", v)
				}
			})
		}
	}
}

// Removing any field a preset uses from a CRD must be noticed. Otherwise the
// test above proves nothing.
func TestSchemaChecker_NoticesEveryField(t *testing.T) {
	crds := upstreamCRDs(t)
	podTemplate := podTemplateSchema(t, crds)
	removed := 0
	for _, s := range Presets() {
		for i := range s.Kinds {
			k := &s.Kinds[i]
			for _, crd := range crds[k.GroupKind()] {
				for version, root := range crd.schemas() {
					if !slices.Contains(k.Versions, version) {
						continue
					}
					first := &schemaChecker{kind: k.Kind, root: root, podTemplate: podTemplate, ref: crd.release.Ref}
					require.NoError(t, first.check(k))
					for _, p := range first.visited {
						saved := p.properties[p.field]
						delete(p.properties, p.field)
						again := &schemaChecker{kind: k.Kind, root: root, podTemplate: podTemplate, ref: crd.release.Ref}
						assert.Error(t, again.check(k), "%s: %s without %s", k.Kind, p.path, p.field)
						p.properties[p.field] = saved
						removed++
					}
				}
			}
		}
	}
	assert.Greater(t, removed, 100)
}
