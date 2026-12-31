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
	"slices"
	"strconv"

	"gopkg.in/yaml.v3"
)

const (
	triggerMetricsAPI = "metrics-api"

	fallbackKey         = "fallback"
	failureThresholdKey = "failureThreshold"
	replicasKey         = "replicas"
	urlKey              = "url"

	// fallbackFailures is how many reads in a row have to fail before KEDA uses the
	// fallback.
	fallbackFailures = 3
)

// TriggerState is what a file says about a trigger of a ScaledObject that reads a
// number of pods from a URL.
type TriggerState struct {
	Found bool
	URL   string
	// Only is true when all other triggers are for cpu or memory.
	Only bool
	// HasFallback is true when the file has a fallback, and Fallback is its number of
	// pods if it is one that SetTrigger writes.
	HasFallback bool
	Fallback    *int32
}

// TriggerChange is what to change in a file. The zero value removes the trigger.
type TriggerChange struct {
	URL string
	// Fallback adds a fallback with this number of pods, or changes it.
	Fallback *int32
	// RemoveFallback removes the fallback.
	RemoveFallback bool
}

// ReadTrigger looks for the trigger with a name in a file. An error is a
// *TargetsError.
func ReadTrigger(content []byte, place AutoscalerPlace, name string) (TriggerState, error) {
	t, err := findTrigger(content, place, name)
	if err != nil {
		return TriggerState{}, notEditable(err)
	}
	return t.state, nil
}

// SetTrigger adds, changes or removes the trigger with a name, and nothing else. New
// ones go to the end of the list, because KEDA numbers its metrics by the order. An
// error is a *TargetsError.
func SetTrigger(content []byte, place AutoscalerPlace, name string, change TriggerChange) (*FluxResult, error) {
	res, err := setTrigger(content, place, name, change)
	return res, notEditable(err)
}

// foundTrigger is a trigger and where it is in the file.
type foundTrigger struct {
	*targetList
	state TriggerState
	// list has the triggers, and index is that of the one looked for, or -1.
	list  *yaml.Node
	index int
	// spec is that of the ScaledObject, or nil for Helm values.
	spec, fallback *yaml.Node
}

func findTrigger(content []byte, place AutoscalerPlace, name string) (*foundTrigger, error) {
	l, err := findTargetList(content, place)
	if err != nil {
		return nil, err
	}
	t := &foundTrigger{targetList: l, index: -1, state: TriggerState{Only: true}}
	if t.list, err = l.placeEditor.at(l.at); err != nil {
		return nil, err
	}
	for i, n := range t.list.Content {
		if scalarValue(findKey(n, nameKey)) != name {
			if typ := scalarValue(findKey(n, "type")); typ != resourceCPU && typ != resourceMemory {
				t.state.Only = false
			}
			continue
		}
		if t.index >= 0 {
			return nil, targetsError(ReasonNotEditable, "The file has two triggers with the name %s.", name)
		}
		if l.shared[n] || l.shared[findKey(n, "metadata")] {
			return nil, targetsError(ReasonNotEditable, "The trigger %s uses YAML anchors. Write it out in the file.", name)
		}
		t.index, t.state.Found = i, true
		t.state.URL = scalarValue(findKey(findKey(n, "metadata"), urlKey))
	}
	if place.ValuePath != "" {
		return t, nil
	}
	at := l.at[:len(l.at)-1]
	if t.spec, err = l.placeEditor.at(at); err != nil {
		return nil, err
	}
	t.state.HasFallback = findKey(t.spec, fallbackKey) != nil
	t.fallback, err = l.placeEditor.at(slices.Concat(at, fieldPlace(fallbackKey)))
	if err != nil || t.fallback == nil {
		return t, err
	}
	pods, err := strconv.ParseInt(scalarValue(findKey(t.fallback, replicasKey)), 10, 32)
	if err == nil && len(t.fallback.Content) == 4 &&
		scalarValue(findKey(t.fallback, failureThresholdKey)) == strconv.Itoa(fallbackFailures) {
		t.state.Fallback = new(int32(pods))
	}
	return t, nil
}

func setTrigger(content []byte, place AutoscalerPlace, name string, change TriggerChange) (*FluxResult, error) {
	t, err := findTrigger(content, place, name)
	if err != nil {
		return nil, err
	}
	want := t.state
	switch {
	case change.URL == "" && !t.state.Found:
	case change.URL == "" && len(t.list.Content) == 1:
		return nil, targetsError(ReasonNotEditable, "%s is the only trigger, and KEDA needs one.", name)
	case change.URL == "":
		t.file.removeItem(t.list, t.index)
		want.Found, want.URL = false, ""
	case t.state.Found:
		t.file.setScalar(findKey(t.list.Content[t.index], "metadata"), urlKey, change.URL)
		want.URL = change.URL
	default:
		t.file.structural = true
		// The style stays when the address changes.
		url := newText(change.URL)
		url.Style = yaml.DoubleQuotedStyle
		t.list.Content = append(t.list.Content, newMapping(
			"type", newText(triggerMetricsAPI), nameKey, newText(name),
			// The default, but KEDA 2.17 refuses a fallback without it.
			"metricType", newText("AverageValue"),
			"metadata", newMapping(urlKey, url, "valueLocation", newText("pods"), "targetValue", newText("1")),
		))
		want.Found, want.URL = true, change.URL
	}
	switch {
	case change.RemoveFallback && t.state.HasFallback:
		t.file.removeKey(t.spec, fallbackKey)
		want.HasFallback, want.Fallback = false, nil
	case change.Fallback != nil && t.spec != nil:
		pods := strconv.Itoa(int(*change.Fallback))
		switch {
		case t.fallback != nil:
			t.file.setScalar(t.fallback, replicasKey, pods)
		case t.state.HasFallback:
			return nil, targetsError(ReasonNotEditable, "The fallback in the file is empty.")
		default:
			t.file.structural = true
			t.spec.Content = append(t.spec.Content, newText(fallbackKey), newMapping(
				failureThresholdKey, newNumber(strconv.Itoa(fallbackFailures)), replicasKey, newNumber(pods)))
		}
		want.HasFallback, want.Fallback = true, change.Fallback
	}
	if err := t.embed(); err != nil {
		return nil, err
	}
	res, err := t.outer.fluxResult(t.notes, nil)
	if err != nil {
		return nil, err
	}
	got, err := ReadTrigger(res.Content, place, name)
	if err != nil {
		return nil, err
	}
	same := got.Found == want.Found && got.URL == want.URL && got.HasFallback == want.HasFallback &&
		(want.Fallback == nil || got.Fallback != nil && *got.Fallback == *want.Fallback)
	if !same {
		return nil, errors.New("the file sets the triggers in another place too")
	}
	return res, nil
}

// newMapping returns a mapping with keys and their values in turn.
func newMapping(fields ...any) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: tagMap}
	for _, f := range fields {
		if key, ok := f.(string); ok {
			f = newText(key)
		}
		n.Content = append(n.Content, f.(*yaml.Node))
	}
	return n
}

func newText(s string) *yaml.Node {
	n := &yaml.Node{Kind: yaml.ScalarNode, Tag: tagStr, Value: s}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		n.Style = yaml.DoubleQuotedStyle
	}
	return n
}

func newNumber(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: tagInt, Value: s} }
