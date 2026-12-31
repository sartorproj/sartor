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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// controllerStatus reduces a Tailoring to what a controller has left in its status,
// which the server takes over.
func controllerStatus(obj *unstructured.Unstructured) reduced {
	return reduced{content: map[string]any{fieldStatus: leftByController(obj), "mark": ControllerMark(obj)}}
}

// ControllerMark changes when a controller writes the status of a Tailoring, but
// not when the agent does. It is empty when no controller has written it.
func ControllerMark(obj *unstructured.Unstructured) string {
	status := leftByController(obj)
	// The agent removes it.
	delete(status, "lastAnalysis")
	if len(status) == 0 {
		return ""
	}
	data, err := json.Marshal(status)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// leftByController returns the status without what the agent writes. Its values are
// those of obj.
func leftByController(obj *unstructured.Unstructured) map[string]any {
	status, _ := obj.Object[fieldStatus].(map[string]any)
	out := make(map[string]any, len(status))
	for field, value := range status {
		if field != "summary" {
			out[field] = value
		}
	}
	conditions, _ := out["conditions"].([]any)
	conditions = slices.DeleteFunc(slices.Clone(conditions), func(c any) bool {
		fields, _ := c.(map[string]any)
		return fields["type"] == autoscalingv1alpha1.ConditionTypeAgentConnected || fields["type"] == autoscalingv1alpha1.ConditionTypeHistoryImported
	})
	if out["conditions"] = conditions; len(conditions) == 0 {
		delete(out, "conditions")
	}
	return out
}
