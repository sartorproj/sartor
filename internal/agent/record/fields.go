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

package record

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unique"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

// maxFields is how many fields a change names. Its message says how many others there are.
const maxFields = 50

// field is a value in an object. Of most, only a hash is kept, with a key that is
// different in every process.
type field struct {
	path unique.Handle[string]
	// value is the zero handle for one that is never sent.
	value unique.Handle[string]
	hash  uint64
}

var withheld unique.Handle[string]

type hasher struct{ mac hash.Hash }

func newHasher() hasher {
	key := make([]byte, sha256.Size)
	_, _ = rand.Read(key) // It never fails.
	return hasher{hmac.New(sha256.New, key)}
}

func (h hasher) sum(data []byte) uint64 {
	h.mac.Reset()
	_, _ = h.mac.Write(data)
	return binary.BigEndian.Uint64(h.mac.Sum(nil))
}

func (h hasher) sumOf(v any) uint64 {
	data, _ := json.Marshal(v) // Objects are from JSON.
	return h.sum(data)
}

// flattener lists the fields of an object of a kind.
type flattener struct {
	hasher
	kind string
	out  []field
}

// fieldsOf returns the fields of v, sorted by their path.
func (h hasher) fieldsOf(kind, path string, v any) []field {
	f := flattener{hasher: h, kind: kind}
	f.add(path, []string{path}, v)
	slices.SortFunc(f.out, byPath)
	return slices.Clip(f.out)
}

func byPath(a, b field) int { return cmp.Compare(a.path.Value(), b.path.Value()) }

// add adds v, which is at path. names is path without what tells the items of a list apart.
func (f *flattener) add(path string, names []string, v any) {
	switch v := v.(type) {
	case nil:
		return
	case map[string]any:
		if len(v) == 0 {
			break
		}
		for key, item := range v {
			f.add(path+step(key), append(slices.Clip(names), key), item)
		}
		return
	case []any:
		items := itemKeys(v)
		if items == nil {
			break
		}
		for i, item := range v {
			at := path + "[" + items[i] + "]"
			if names[len(names)-1] == "env" {
				// Only the name of a variable is ever sent.
				f.leaf(at, withheld, item)
				continue
			}
			item := item.(map[string]any)
			for key, value := range item {
				if key == "name" && strings.HasPrefix(items[i], "name=") {
					continue
				}
				f.add(at+step(key), append(slices.Clip(names), key), value)
			}
		}
		return
	}
	f.leaf(path, f.sendable(names, v), v)
}

func (f *flattener) leaf(path string, value unique.Handle[string], v any) {
	f.out = append(f.out, field{path: unique.Make(path), value: value, hash: f.sumOf(v)})
}

// step is what a key adds to a path.
func step(key string) string {
	if strings.ContainsAny(key, "./[] ") {
		return "[" + key + "]"
	}
	return "." + key
}

// itemKeys returns what tells the items of a list apart, or nil if they aren't objects.
func itemKeys(list []any) []string {
	if len(list) == 0 {
		return nil
	}
	keys, seen := make([]string, len(list)), map[string]bool{}
	for i, item := range list {
		o, ok := item.(map[string]any)
		if !ok {
			return nil
		}
		name, _ := o["name"].(string)
		if keys[i] = "name=" + name; name == "" {
			keys[i] = metricKey(o)
		}
		if keys[i] == "" || seen[keys[i]] {
			for i := range keys {
				keys[i] = strconv.Itoa(i)
			}
			// The rest has to be objects too.
			for _, item := range list[i:] {
				if _, ok := item.(map[string]any); !ok {
					return nil
				}
			}
			return keys
		}
		seen[keys[i]] = true
	}
	return keys
}

// metricKey returns what a metric of a HorizontalPodAutoscaler is about.
func metricKey(o map[string]any) string {
	if _, ok := o["type"].(string); !ok {
		return ""
	}
	for _, source := range []string{"resource", "containerResource"} {
		if r, ok := o[source].(map[string]any); ok {
			name, _ := r["name"].(string)
			container, _ := r["container"].(string)
			return strings.TrimSuffix(source+"="+name+"/"+container, "/")
		}
	}
	return ""
}

var (
	numberRE = regexp.MustCompile(`^-?[0-9]{1,18}(\.[0-9]{1,9})?(%|[numkMGTPE]|[KMGTPE]i|[eE]-?[0-9]{1,2})?$`)
	wordRE   = regexp.MustCompile(`^[A-Za-z]{1,40}$`)
	imageRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,400}(@sha256:[0-9a-f]{64})?$`)
)

// freeForm are fields whose keys people choose, so a name in there means nothing.
var freeForm = map[string]bool{
	"annotations": true, "labels": true, "matchLabels": true, "nodeSelector": true, "config": true, "parameters": true, "data": true,
	"attributes": true, "options": true, "volumeAttributes": true, "binaryData": true,
}

var numbers = map[string]bool{
	"replicas": true, "minReplicas": true, "maxReplicas": true, "minReplicaCount": true, "maxReplicaCount": true, "idleReplicaCount": true,
}

var probes = map[string]bool{"livenessProbe": true, "readinessProbe": true, "startupProbe": true}

var probeNumbers = map[string]bool{
	"initialDelaySeconds": true, "timeoutSeconds": true, "periodSeconds": true, "successThreshold": true, "failureThreshold": true,
}

var triggerNumbers = map[string]bool{
	"threshold": true, "activationThreshold": true, "value": true, "activationValue": true, "desiredReplicas": true,
}

// sendable returns the value of a field that may be sent, or the zero handle. Everything
// that isn't listed here is withheld, also when a listed field has something else in it
// than is expected.
func (f *flattener) sendable(names []string, v any) unique.Handle[string] {
	n := len(names)
	// Of a ConfigMap nothing is sent but the names of its keys.
	if n < 2 || f.kind == kindConfigMap || slices.ContainsFunc(names[:n-1], func(name string) bool { return freeForm[name] }) {
		return withheld
	}
	last, parent := names[n-1], names[n-2]
	var allowed *regexp.Regexp
	switch {
	case last == "image" || last == "imageName":
		allowed = imageRE
	case numbers[last], probes[parent] && probeNumbers[last],
		n > 2 && names[n-3] == "resources" && (parent == "requests" || parent == "limits"):
		allowed = numberRE
	case slices.Contains(names, "strategy") || slices.Contains(names, "updateStrategy"):
		switch last {
		case "type":
			allowed = wordRE
		case "maxSurge", "maxUnavailable", "partition":
			allowed = numberRE
		}
	case f.kind == kindHPA && names[1] == "metrics" && parent == "target":
		if allowed = numberRE; last == "type" {
			allowed = wordRE
		}
	case f.kind == kindScaledObject && n == 4 && names[1] == "triggers" && parent == "metadata" && triggerNumbers[last]:
		allowed = numberRE
	}
	if allowed == nil {
		return withheld
	}
	text, ok := v.(string)
	if !ok {
		switch v := v.(type) {
		case int64:
			text = strconv.FormatInt(v, 10)
		case float64:
			text = strconv.FormatFloat(v, 'f', -1, 64)
		}
	}
	if !allowed.MatchString(text) {
		return withheld
	}
	return unique.Make(text)
}

// diff returns what is different in two sorted lists.
func diff(before, after []field) []*agentv1.FieldChange {
	var out []*agentv1.FieldChange
	add := func(b, a *field) {
		c := &agentv1.FieldChange{Path: cmp.Or(a, b).path.Value()}
		if b != nil && b.value == withheld || a != nil && a.value == withheld {
			c.ValueWithheld = true
		} else {
			c.Before, c.After = valueOf(b), valueOf(a)
		}
		out = append(out, c)
	}
	for len(before) > 0 || len(after) > 0 {
		order := 0
		switch {
		case len(before) == 0:
			order = 1
		case len(after) == 0:
			order = -1
		default:
			order = byPath(before[0], after[0])
		}
		switch {
		case order < 0:
			add(&before[0], nil)
			before = before[1:]
		case order > 0:
			add(nil, &after[0])
			after = after[1:]
		default:
			if before[0].hash != after[0].hash {
				add(&before[0], &after[0])
			}
			before, after = before[1:], after[1:]
		}
	}
	return out
}

func valueOf(f *field) *string {
	if f == nil {
		return nil
	}
	v := f.value.Value()
	return &v
}

// limitFields returns the first fields, and says how many there are besides.
func limitFields(fields []*agentv1.FieldChange) ([]*agentv1.FieldChange, string) {
	if len(fields) <= maxFields {
		return fields, ""
	}
	return fields[:maxFields], otherFields(len(fields) - maxFields)
}

func otherFields(n int) string { return fmt.Sprintf("%d other fields changed too", n) }
