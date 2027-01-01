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
package collect

import (
	"maps"
	"regexp"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/kargo"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const fieldRepository = "repoURL"

// maxMessage limits the message of a promotion, which can have the output of a tool.
const maxMessage = 1000

// actor finds who did something, in the messages of Kargo itself.
var actor = regexp.MustCompile(`(Promotion terminated by) [^\n]+|(operation was initiated by) "(?:[^"\\]|\\.)*"`)

// Kargo returns the collectors for the stages and promotions of Kargo. They need
// permissions that the others don't, so All doesn't have them.
func Kargo() []*Collector {
	of := func(kind, resource string, reduce func(*unstructured.Unstructured) reduced) *Collector {
		o := targetkind.Object{Group: kargo.Group, Kind: kind, Resource: resource, Versions: []string{"v1alpha1"}}
		return newCollector(o, agentlink.CapabilityKargo, reduce)
	}
	return []*Collector{of(kargo.KindStage, "stages", stage), of(kargo.KindPromotion, "promotions", promotion)}
}

// stage keeps what is in a Stage, and what its steps change. Steps, variables, health
// checks and metadata can have anything in them, and stay in the cluster.
func stage(obj *unstructured.Unstructured) reduced {
	at := func(path ...string) any {
		v, _, _ := unstructured.NestedFieldNoCopy(obj.Object, path...)
		return v
	}
	found := kargo.Steps{
		Project: obj.GetNamespace(), Stage: obj.GetName(),
		Vars:  []any{at(fieldSpec, "vars"), at(fieldSpec, "promotionTemplate", fieldSpec, "vars")},
		Steps: at(fieldSpec, "promotionTemplate", fieldSpec, "steps"),
	}.Read()
	found.Applied(obj.GetAnnotations()[kargo.AnnotationArgoCD])
	shard, _ := at(fieldSpec, "shard").(string)
	found.Shard = shard != ""

	out := map[string]any{"findings": plain(found)}
	copyFields(out, obj.Object, "status.health.status", "status.currentPromotion.name", "status.lastPromotion.name")
	if history, _ := at(fieldStatus, "freightHistory").([]any); len(history) > 0 {
		current, _ := history[0].(map[string]any)
		items, _ := current["items"].(map[string]any)
		list := make([]any, 0, len(items))
		// Sorted, so that the same freight has the same hash.
		for _, origin := range slices.Sorted(maps.Keys(items)) {
			if f := freight(items[origin]); f != nil {
				list = append(list, f)
			}
		}
		_ = unstructured.SetNestedSlice(out, list, fieldStatus, "freight")
	}
	return reduced{content: out, bare: true}
}

// promotion keeps how far a Promotion is. It leaves out who created it, the outputs of
// its steps, and which of them ran, which changes all the time.
func promotion(obj *unstructured.Unstructured) reduced {
	at := func(path ...string) any {
		v, _, _ := unstructured.NestedFieldNoCopy(obj.Object, path...)
		return v
	}
	name, _ := at(fieldSpec, "stage").(string)
	steps, _ := at(fieldSpec, "steps").([]any)
	found := kargo.Steps{
		Project: obj.GetNamespace(), Stage: name, Vars: []any{at(fieldSpec, "vars")}, Steps: at(fieldSpec, "steps"),
	}.Read()
	found.Shard = obj.GetLabels()[kargo.LabelShard] != ""
	out := map[string]any{"findings": plain(found)}
	copyFields(out, obj.Object, "spec.stage", "spec.freight", "spec.target", "status.phase", "status.startedAt", "status.finishedAt")
	if message, _ := at(fieldStatus, "message").(string); message != "" {
		clean, _ := redact.Log(actor.ReplaceAllString(message, "$1$2 somebody"))
		_ = unstructured.SetNestedField(out, shorten(clean), fieldStatus, "message")
	}
	if f := freight(at(fieldStatus, "freight")); f != nil {
		_ = unstructured.SetNestedSlice(out, []any{f}, fieldStatus, "freight")
	}
	current, _ := at(fieldStatus, "currentStep").(int64)
	if at(fieldStatus, "phase") == "Running" && current >= 0 && current < int64(len(steps)) {
		if step, _ := steps[current].(map[string]any); step["uses"] == "git-wait-for-pr" {
			out["waitsFor"] = kargo.WaitsForPullRequest
		}
	}
	return reduced{content: out, bare: true}
}

// plain returns the findings as JSON has them.
func plain(f kargo.Findings) map[string]any {
	out, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&f)
	if err != nil {
		return nil // There is nothing in them that can't be converted.
	}
	return out
}

func shorten(s string) string {
	if r := []rune(s); len(r) > maxMessage {
		return string(r[:maxMessage]) + "…"
	}
	return s
}

// freight leaves out who wrote a commit and what they said about it, and the
// annotations of images.
func freight(v any) map[string]any {
	f, _ := v.(map[string]any)
	if f == nil {
		return nil
	}
	out := map[string]any{}
	copyFields(out, f, "name")
	for list, fields := range map[string][]string{
		"images": {fieldRepository, "tag", "digest"}, "commits": {fieldRepository, "id", "tag", "branch"}, "charts": {fieldRepository, "name", "version"},
	} {
		items, _ := f[list].([]any)
		var kept []any
		for _, item := range items {
			item, _ := item.(map[string]any)
			k := map[string]any{}
			copyFields(k, item, fields...)
			if address, _ := k[fieldRepository].(string); address != "" {
				k[fieldRepository] = redact.RepoURL(address)
			}
			kept = append(kept, k)
		}
		if kept != nil {
			out[list] = kept
		}
	}
	return out
}
