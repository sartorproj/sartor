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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lines returns edits as "object#document field: from -> to".
func lines(edits []Edit) []string {
	out := make([]string, 0, len(edits))
	value := func(v *string) string {
		if v == nil {
			return "-"
		}
		return *v
	}
	for _, e := range edits {
		where := ""
		if e.Object != nil {
			where = label(e.Object) + " "
		}
		if e.Document != 0 {
			where += "#" + string(rune('0'+e.Document)) + " "
		}
		out = append(out, where+e.Field+": "+value(e.From)+" -> "+value(e.To))
	}
	return out
}

func TestCompare(t *testing.T) {
	const workload = "kind: Deployment\nmetadata: {name: web, namespace: shop}\n"
	for name, tt := range map[string]struct {
		before, after string
		want          []string
	}{
		"nothing":                 {"a: 1\nb: x\n", "a: 1\nb: x\n", []string{}},
		"comments and formatting": {"# one\na: {b: 1}\n", "a:\n  b: 1 # two\n", []string{}},
		"a value":                 {"a: {b: 100m}\n", "a: {b: 200m}\n", []string{"a.b: 100m -> 200m"}},
		"a new one, a former one": {"a: {b: 1}\n", "a: {c: 2}\n", []string{"a.b: 1 -> -", "a.c: - -> 2"}},
		"values below a new key":  {"a:\n", "a: {requests: {cpu: 1, memory: 2Gi}}\n", []string{"a.requests.cpu: - -> 1", "a.requests.memory: - -> 2Gi"}},
		"an empty mapping":        {"a: 1\n", "a: 1\nb: {}\n", []string{"b: - -> {}"}},
		"a mapping for a value":   {"a: 5\n", "a: {b: 1}\n", []string{"a: 5 -> -", "a.b: - -> 1"}},
		"a number and a text":     {"a: 1\n", "a: \"1\"\n", []string{`a: 1 -> "1"`}},
		"other characters":        {"a: {b.c/d: 1}\n", "a: {b.c/d: 2}\n", []string{`a["b.c/d"]: 1 -> 2`}},
		"items by name": {
			"l: [{name: a, v: 1}, {name: b, v: 1}]\n", "l: [{name: new, v: 3}, {name: b, v: 2}, {name: a, v: 1}]\n",
			[]string{"l[name=b].v: 1 -> 2", "l[name=new].name: - -> new", "l[name=new].v: - -> 3"},
		},
		"items without a name":  {"l: [{v: 1}, {v: 1}]\n", "l: [{v: 1}, {v: 2}]\n", []string{"l[1].v: 1 -> 2"}},
		"the same name twice":   {"l: [{name: a, v: 1}, {name: a, v: 1}]\n", "l: [{name: a, v: 1}, {name: a, v: 2}]\n", []string{"l[1].v: 1 -> 2"}},
		"a metric":              {"m: [{type: Resource, resource: {name: cpu, v: 1}}]\n", "m: [{type: Resource, resource: {name: cpu, v: 2}}]\n", []string{"m[type=Resource,name=cpu].resource.v: 1 -> 2"}},
		"a trigger":             {"t: [{type: cpu, metadata: {containerName: a, value: \"70\"}}]\n", "t: [{type: cpu, metadata: {containerName: a, value: \"90\"}}]\n", []string{"t[type=cpu,container=a].metadata.value: 70 -> 90"}},
		"a manifest":            {workload + "spec: 1\n", workload + "spec: 2\n", []string{"Deployment/shop/web spec: 1 -> 2"}},
		"manifests by name":     {"kind: A\nmetadata: {name: x}\nv: 1\n---\nkind: A\nmetadata: {name: y}\nv: 1\n", "kind: A\nmetadata: {name: y}\nv: 2\n---\nkind: A\nmetadata: {name: x}\nv: 1\n", []string{"A/y v: 1 -> 2"}},
		"the same object twice": {workload + "v: 1\n---\n" + workload + "v: 1\n", workload + "v: 1\n---\n" + workload + "v: 2\n", []string{"Deployment/shop/web #2 v: 1 -> 2"}},
		"documents of values":   {"v: 1\n---\nv: 1\n", "v: 1\n---\nv: 2\n", []string{"#2 v: 1 -> 2"}},
		"an anchor that others use": {
			"base: &r {cpu: 1}\nweb: *r\nworker: {<<: *r, memory: 2}\nown: {<<: *r, cpu: 9}\n",
			"base: &r {cpu: 3}\nweb: *r\nworker: {<<: *r, memory: 2}\nown: {<<: *r, cpu: 9}\n",
			[]string{"base.cpu: 1 -> 3", "web.cpu: 1 -> 3", "worker.cpu: 1 -> 3"},
		},
		"values in a text": {
			"data:\n  values.yaml: |\n    # x\n    a: {b: 1}\n", "data:\n  values.yaml: |\n    a: {b: 2}\n", []string{`data["values.yaml"].a.b: 1 -> 2`},
		},
		"a patch in a text": {
			"patches:\n- patch: |\n    kind: Deployment\n    metadata: {name: web}\n    v: 1\n", "patches:\n- patch: |\n    kind: Deployment\n    metadata: {name: web}\n    v: 2\n",
			[]string{"patches[0].patch[Deployment/web].v: 1 -> 2"},
		},
		"a JSON patch": {
			"patch: '[{\"op\": \"replace\", \"path\": \"/a/b\", \"value\": \"1\"}]'\n", "patch: '[{\"op\": \"replace\", \"path\": \"/a/b\", \"value\": \"2\"}]'\n",
			[]string{"patch[path=/a/b].value: 1 -> 2"},
		},
		"a value for a mapping":  {"a: {b: 1}\n", "a: 5\n", []string{"a.b: 1 -> -", "a: - -> 5"}},
		"a list for a value":     {"a: 5\n", "a: [x]\n", []string{"a: 5 -> -", "a[0]: - -> x"}},
		"a former list":          {"a: 1\nl: [{name: b, v: 1}]\n", "a: 1\n", []string{"l[name=b].name: b -> -", "l[name=b].v: 1 -> -"}},
		"an empty list":          {"a: 1\n", "a: []\n", []string{"a: 1 -> -", "a: - -> []"}},
		"nothing for a value":    {"a: 1\n", "a: null\n", []string{"a: 1 -> null"}},
		"a new manifest":         {workload + "v: 1\n", workload + "v: 1\n---\nkind: A\nmetadata: {name: x}\n", []string{"A/x kind: - -> A", "A/x metadata.name: - -> x"}},
		"a former manifest":      {workload + "v: 1\n---\nkind: A\nmetadata: {name: x}\n", workload + "v: 1\n", []string{"A/x kind: A -> -", "A/x metadata.name: x -> -"}},
		"a container's metric":   {"m: [{type: ContainerResource, containerResource: {name: cpu, container: a, v: 1}}]\n", "m: [{type: ContainerResource, containerResource: {name: cpu, container: a, v: 2}}]\n", []string{"m[type=ContainerResource,name=cpu,container=a].containerResource.v: 1 -> 2"}},
		"a name with characters": {"l: [{name: 'a b', v: 1}]\n", "l: [{name: 'a b', v: 2}]\n", []string{`l[name="a b"].v: 1 -> 2`}},
		"several that are merged": {
			"a: &a {x: 1}\nb: &b {x: 5, y: 1}\nc: {<<: [*a, *b]}\n", "a: &a {x: 2}\nb: &b {x: 5, y: 3}\nc: {<<: [*a, *b]}\n",
			[]string{"a.x: 1 -> 2", "b.y: 1 -> 3", "c.x: 1 -> 2", "c.y: 1 -> 3"},
		},
		"several documents in a text": {
			"p: |\n  a: 1\n  ---\n  a: 1\n", "p: |\n  a: 1\n  ---\n  a: 2\n", []string{"p[1].a: 1 -> 2"},
		},
		"an object in a list":      {"items: [{kind: A, metadata: {name: x}, v: 1}]\n", "items: [{kind: A, metadata: {name: x}, v: 2}]\n", []string{"items[A/x].v: 1 -> 2"}},
		"nothing that is merged":   {"a: {<<: , b: 1}\n", "a: {<<: , b: 2}\n", []string{"a.b: 1 -> 2"}},
		"a list item without name": {"l: [{name: , v: 1}]\n", "l: [{name: , v: 2}]\n", []string{"l[0].v: 1 -> 2"}},
		"a new text":               {"a: 1\n", "a: 1\nt: |\n  b: 2\n  c: 3\n", []string{"t.b: - -> 2", "t.c: - -> 3"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Compare([]byte(tt.before), []byte(tt.after))
			require.NoError(t, err)
			assert.Equal(t, tt.want, lines(got))
		})
	}
}

// TestCompare_Refuses has differences that can't be shown.
func TestCompare_Refuses(t *testing.T) {
	bomb := "a0: &a0 {x: 1}\n"
	for i := 1; i < 12; i++ {
		n, p := string(rune('a'+i)), string(rune('a'+i-1))
		if i == 1 {
			p = "a0"
		}
		bomb += n + ": &" + n + " {k: *" + p + ", l: *" + p + ", m: *" + p + ", n: *" + p + ", o: *" + p + ", p: *" + p + "}\n"
	}
	for name, tt := range map[string][2]string{
		"a text that isn't YAML": {"t: |\n  password one\n  more\n", "t: |\n  password two\n  more\n"},
		"a long value":           {"t: a\n", "t: " + strings.Repeat("a", 201) + "\n"},
		"a key twice":            {"a: 1\na: 2\n", "a: 1\na: 3\n"},
		"too much":               {bomb, strings.Replace(bomb, "x: 1", "x: 2", 1)},
		"a former text":          {"t: |\n  password one\n  more\n", "a: 1\n"},
		"in a list":              {"l: [{t: \"password one\\nmore\"}]\n", "l: [{t: \"password two\\nmore\"}]\n"},
		"in a text":              {"t: |\n  a: \"password one\\nmore\"\n", "t: |\n  a: \"password two\\nmore\"\n"},
		"a list for a long text": {"t: |\n  password one\n  more\n", "t: [a]\n"},
		"a new key twice":        {"a: 1\n", "a: {b: 1, b: 2}\n"},
		"a merged key twice":     {"a: &a {b: 1, b: 2}\nc: {<<: *a}\n", "a: 1\n"},
		"a key that is a list":   {"? [a]\n: 1\n", "? [a]\n: 2\n"},
		"not YAML before":        {"a: [", "a: 1\n"},
		"not YAML after":         {"a: 1\n", "a: ["},
		"itself":                 {"a: &a {b: *a, c: 1}\n", "a: &a {b: *a, c: 2}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Compare([]byte(tt[0]), []byte(tt[1]))
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "password")
		})
	}
}
