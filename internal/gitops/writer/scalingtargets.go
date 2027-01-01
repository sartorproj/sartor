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
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/sartorproj/sartor/internal/targetkind"
)

// KindHorizontalPodAutoscaler is the kind of the HPA.
const KindHorizontalPodAutoscaler = "HorizontalPodAutoscaler"

const (
	groupAutoscaling = "autoscaling"
	groupKEDA        = "keda.sh"

	metricUtilization  = "Utilization"
	metricAverageValue = "AverageValue"

	utilizationKey  = "averageUtilization"
	averageValueKey = "averageValue"
	valueKey        = "value"
)

// Reasons why the targets of an autoscaler can't be changed in Git.
const (
	ReasonAutoscalerNotInGit = "AutoscalerNotInGit"
	ReasonPercentageOnly     = "PercentageOnly"
	ReasonListNotInFile      = "ListNotInFile"
	ReasonOldAPIVersion      = "OldAPIVersion"
	ReasonSharedFile         = "SharedFile"
	ReasonNotEditable        = "NotEditable"
)

// TargetsError says why the targets of an autoscaler can't be read or changed
// in a file.
type TargetsError struct{ Reason, Message string }

func (e *TargetsError) Error() string { return e.Message }

func targetsError(reason, format string, args ...any) error {
	return &TargetsError{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// notEditable gives an error a reason if it has none.
func notEditable(err error) error {
	var known *TargetsError
	if err == nil || errors.As(err, &known) {
		return err
	}
	return &TargetsError{Reason: ReasonNotEditable, Message: err.Error()}
}

// AutoscalerPlace says where a file has the targets of an autoscaler. Without
// ValuePath, it is looked for as a manifest.
type AutoscalerPlace struct {
	// Kind is HorizontalPodAutoscaler or ScaledObject.
	Kind, Name, Namespace string
	// Workload is what it scales.
	Workload ManifestTarget
	// ValuePath is where Helm values have the list of metrics or triggers.
	ValuePath string
	// Release is set when the values are those of a HelmRelease of Flux.
	Release *FluxRelease
	// Kustomization is set when the patches of a Kustomization of Flux can have
	// the list.
	Kustomization *FluxKustomization
}

// IsHelmValues reports whether the place is in Helm values.
func (p AutoscalerPlace) IsHelmValues() bool { return p.ValuePath != "" }

// ScalingTarget is a cpu or memory target of an autoscaler. It has either a
// utilization in percent or a value.
type ScalingTarget struct {
	Resource, Container string
	Utilization         int32
	Value               *resource.Quantity
}

// Equal reports whether both have the same target.
func (t ScalingTarget) Equal(o ScalingTarget) bool {
	if t.Resource != o.Resource || t.Container != o.Container || (t.Value == nil) != (o.Value == nil) {
		return false
	}
	if t.Value != nil {
		return t.Value.Cmp(*o.Value) == 0
	}
	return t.Utilization == o.Utilization
}

func (t ScalingTarget) String() string {
	if t.Value != nil {
		return t.Value.String()
	}
	return strconv.Itoa(int(t.Utilization)) + "%"
}

// text is the value as it is written. A plain number of cores would not be a
// text in YAML, which KEDA needs.
func (t ScalingTarget) text() string {
	if t.Value == nil {
		return strconv.Itoa(int(t.Utilization))
	}
	if s := t.Value.String(); t.Resource != resourceCPU || strings.HasSuffix(s, "m") {
		return s
	}
	return strconv.FormatInt(t.Value.MilliValue(), 10) + "m"
}

// ReadScalingTargets returns the cpu and memory targets of an autoscaler in a
// file. An error is a *TargetsError.
func ReadScalingTargets(content []byte, place AutoscalerPlace) ([]ScalingTarget, error) {
	l, err := findTargetList(content, place)
	if err != nil {
		return nil, notEditable(err)
	}
	out := make([]ScalingTarget, 0, len(l.items))
	for _, item := range l.items {
		out = append(out, item.ScalingTarget)
	}
	return out, nil
}

// AutoscalerName returns what the manifest calls the autoscaler, or "" when
// something else has its targets, such as Helm values. It can differ from the name
// in the cluster, for example by a prefix of Kustomize.
func AutoscalerName(content []byte, place AutoscalerPlace) string {
	l, err := findTargetList(content, place)
	if err != nil {
		return ""
	}
	return l.name
}

// SetScalingTargets changes targets that the file has, and nothing else. An
// error is a *TargetsError.
func SetScalingTargets(content []byte, place AutoscalerPlace, targets []ScalingTarget) (*FluxResult, error) {
	res, err := setScalingTargets(content, place, targets)
	return res, notEditable(err)
}

func setScalingTargets(content []byte, place AutoscalerPlace, targets []ScalingTarget) (*FluxResult, error) {
	l, err := findTargetList(content, place)
	if err != nil {
		return nil, err
	}
	want := make([]ScalingTarget, 0, len(l.items))
	for _, item := range l.items {
		want = append(want, item.ScalingTarget)
	}
	for _, t := range targets {
		i := slices.IndexFunc(want, func(o ScalingTarget) bool { return o.Resource == t.Resource && o.Container == t.Container })
		if i < 0 {
			return nil, targetsError(ReasonListNotInFile, "The list in the file has no %s target%s.", t.Resource, ofContainer(t.Container))
		}
		if want[i].Equal(t) {
			continue
		}
		want[i] = t
		l.set(l.items[i], t)
	}
	if err := l.embed(); err != nil {
		return nil, err
	}
	res, err := l.outer.fluxResult(l.notes, nil)
	if err != nil {
		return nil, err
	}
	got, err := ReadScalingTargets(res.Content, place)
	if err != nil {
		return nil, err
	}
	if !slices.EqualFunc(got, want, ScalingTarget.Equal) {
		return nil, errors.New("the file sets the targets in another place too")
	}
	return res, nil
}

func ofContainer(name string) string {
	if name == "" {
		return ""
	}
	return " for container " + name
}

// targetList is the list of metrics of an HPA or triggers of a ScaledObject.
type targetList struct {
	// name is that of the manifest, or "".
	name string
	placeEditor
	outer *yamlFile
	// embed writes a changed text value back to the file it is in.
	embed func() error
	at    targetkind.Place
	items []listedTarget
	notes []string
}

// listedTarget is a target and where its fields are.
type listedTarget struct {
	ScalingTarget
	// typed has the key with the type, and valued the one with the value.
	typed, valued     *yaml.Node
	typeKey, valueKey string
}

func (l *targetList) set(item listedTarget, t ScalingTarget) {
	typ, key := metricUtilization, utilizationKey
	if t.Value != nil {
		typ, key = metricAverageValue, averageValueKey
	}
	l.file.setScalar(item.typed, item.typeKey, typ)
	if item.valueKey == valueKey {
		l.file.setText(item.valued, item.valueKey, t.text())
		return
	}
	l.file.setScalar(item.valued, item.valueKey, t.text())
	l.file.renameKey(item.valued, item.valueKey, key)
}

func listField(kind string) string {
	if kind == KindScaledObject {
		return "triggers"
	}
	return "metrics"
}

func findTargetList(content []byte, place AutoscalerPlace) (*targetList, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	l := &targetList{outer: f, embed: func() error { return nil }}
	switch {
	case place.ValuePath != "":
		err = l.inValues(place)
	case place.Kustomization != nil:
		var found bool
		if found, err = l.inPatches(place); err == nil && !found {
			err = l.inManifest(place)
		}
	default:
		err = l.inManifest(place)
	}
	if err != nil {
		return nil, err
	}
	return l, l.read(place)
}

func (l *targetList) inValues(place AutoscalerPlace) error {
	path, err := valueSteps(place.ValuePath)
	if err != nil {
		return err
	}
	l.at = path
	if place.Release == nil {
		doc, err := l.outer.rootMapping(0)
		if err != nil {
			return err
		}
		l.placeEditor = placeEditor{file: l.outer, root: doc, shared: sharedNodes(doc)}
		return nil
	}
	v, err := findFluxValues(l.outer, *place.Release)
	if err != nil {
		return err
	}
	if err := v.checkOverrides(l.outer, *place.Release, []targetkind.Place{path}, []targetkind.Place{path}); err != nil {
		return err
	}
	l.placeEditor, l.at, l.notes = v.placeEditor, slices.Concat(v.base, path), v.notes
	if v.text != nil {
		l.embed = func() error { return l.outer.embed(v.key, v.text, v.file) }
	}
	return nil
}

func groupOf(kind string) string {
	if kind == KindScaledObject {
		return groupKEDA
	}
	return groupAutoscaling
}

func (l *targetList) inManifest(place AutoscalerPlace) error {
	var named, scaling []*yaml.Node
	for doc := range l.outer.objects() {
		gv, err := schema.ParseGroupVersion(scalarValue(findKey(doc, "apiVersion")))
		if err != nil || gv.Group != groupOf(place.Kind) || scalarValue(findKey(doc, "kind")) != place.Kind || !namespaceMatches(doc, place.Namespace) {
			continue
		}
		if documentMatches(doc, ManifestTarget{Name: place.Name}) {
			named = append(named, doc)
		}
		if refMatches(findKey(findKey(doc, "spec"), "scaleTargetRef"), place.Workload, "Deployment") {
			scaling = append(scaling, doc)
		}
	}
	found := named
	if len(found) == 0 {
		found = scaling
	}
	switch {
	case len(found) == 0:
		return targetsError(ReasonAutoscalerNotInGit, "The file has no %s %s%s.", place.Kind, place.Name, listed("; it has ", l.outer.objectNames()))
	case len(found) > 1:
		return targetsError(ReasonAutoscalerNotInGit, "The file has several %s documents for this workload, so it isn't clear which one is %s.", place.Kind, place.Name)
	}
	doc := found[0]
	if v := scalarValue(findKey(doc, "apiVersion")); v == "autoscaling/v1" || v == "autoscaling/v2beta1" {
		return targetsError(ReasonOldAPIVersion, "The file has the HorizontalPodAutoscaler in version %s, whose targets have other fields. Change it to autoscaling/v2.", v)
	}
	l.placeEditor = placeEditor{file: l.outer, root: doc, shared: sharedNodes(doc)}
	l.at = fieldPlace("spec", listField(place.Kind))
	l.name = scalarValue(findKey(findKey(doc, "metadata"), nameKey))
	return nil
}

// inPatches looks for the list in the patches of a Kustomization of Flux. The
// last patch that has it wins.
func (l *targetList) inPatches(place AutoscalerPlace) (bool, error) {
	target := ManifestTarget{Kind: place.Kind, Name: place.Name, Namespace: place.Namespace}
	p, err := newFluxPatches(l.outer, *place.Kustomization, target, groupOf(place.Kind))
	if err != nil {
		if place.Kustomization.Name == "" {
			return false, nil
		}
		return false, targetsError(ReasonAutoscalerNotInGit, "%s", err)
	}
	if err := p.load(); err != nil {
		return false, err
	}
	field := listField(place.Kind)
	if mentions(findKey(findKey(p.doc, "spec"), "patchesJson6902"), field) {
		return false, targetsError(ReasonNotEditable, "spec.patchesJson6902 of the Kustomization can change the %s, and it is applied after spec.patches.", field)
	}
	for _, patch := range slices.Backward(p.patches) {
		if patch.doc == nil {
			if mentions(patch.inner.docs[0], field) {
				return false, targetsError(ReasonListNotInFile,
					"spec.patches[%d] is a JSON patch that changes the %s. Use a patch with the whole list instead.", patch.index, field)
			}
			continue
		}
		if findKey(findKey(patch.doc, "spec"), field) == nil {
			continue
		}
		if !patch.exact {
			return false, targetsError(ReasonSharedFile, "spec.patches[%d] also applies to other autoscalers. Add a patch that is only for %s %s.",
				patch.index, place.Kind, place.Name)
		}
		if err := p.checkText(patch); err != nil {
			return false, err
		}
		l.placeEditor = placeEditor{file: patch.inner, root: patch.doc, shared: sharedNodes(patch.doc)}
		l.at = fieldPlace("spec", field)
		l.embed = func() error {
			patch.changed = true
			return p.embed()
		}
		return true, nil
	}
	return false, nil
}

func (l *targetList) read(place AutoscalerPlace) error {
	list, err := l.placeEditor.at(l.at)
	if err != nil {
		return err
	}
	switch {
	case list == nil && place.ValuePath != "":
		return targetsError(ReasonListNotInFile, "The values have no %s, so the targets come from the chart or from another source. Set the whole list there.", place.ValuePath)
	case list == nil:
		return targetsError(ReasonListNotInFile, "The %s in the file has no %s.", place.Kind, strings.TrimPrefix(l.at.String(), "."))
	case list.Kind == yaml.ScalarNode && place.ValuePath != "":
		return targetsError(ReasonPercentageOnly, "%s is a single value and not a list of %s, so the chart only takes a percentage there.", place.ValuePath, listField(place.Kind))
	case list.Kind != yaml.SequenceNode:
		return targetsError(ReasonListNotInFile, "%s in the file is not a list.", strings.TrimPrefix(l.at.String(), "."))
	}
	for i := range list.Content {
		entry := slices.Concat(l.at, targetkind.Place{{Item: true, Index: i}})
		n, err := l.placeEditor.at(entry)
		if err != nil {
			return err
		}
		read := l.readMetric
		if place.Kind == KindScaledObject {
			read = l.readTrigger
		}
		item, err := read(n, entry)
		if err != nil {
			return err
		}
		if item == nil {
			continue
		}
		if slices.ContainsFunc(l.items, func(o listedTarget) bool { return o.Resource == item.Resource && o.Container == item.Container }) {
			return fmt.Errorf("the list has two %s targets%s", item.Resource, ofContainer(item.Container))
		}
		l.items = append(l.items, *item)
	}
	return nil
}

// readMetric returns the target of a metric of an HPA, or nil for another one
// than cpu or memory of the pods.
func (l *targetList) readMetric(n *yaml.Node, at targetkind.Place) (*listedTarget, error) {
	field := ""
	switch typ := scalarValue(findKey(n, "type")); typ {
	case "Resource":
		field = "resource"
	case "ContainerResource":
		field = "containerResource"
	case "Pods", "Object", "External":
		return nil, nil
	default:
		return nil, fmt.Errorf("%s has the unknown type %q", at, typ)
	}
	source, err := l.placeEditor.at(slices.Concat(at, fieldPlace(field)))
	if err != nil {
		return nil, err
	}
	res := scalarValue(findKey(source, nameKey))
	if res != resourceCPU && res != resourceMemory {
		if source == nil || hasVariable(res) {
			return nil, fmt.Errorf("%s doesn't say which resource it is for", at)
		}
		return nil, nil
	}
	target, err := l.placeEditor.at(slices.Concat(at, fieldPlace(field, "target")))
	if err != nil {
		return nil, err
	}
	out := &listedTarget{typed: target, typeKey: "type", valued: target}
	out.Resource, out.Container = res, scalarValue(findKey(source, "container"))
	typ := scalarValue(findKey(target, "type"))
	switch typ {
	case metricUtilization:
		out.valueKey = utilizationKey
	case metricAverageValue:
		out.valueKey = averageValueKey
	}
	for _, key := range []string{utilizationKey, averageValueKey} {
		if out.valueKey != "" && key != out.valueKey && findKey(target, key) != nil {
			return nil, fmt.Errorf("%s has the type %s and also %s", at, typ, key)
		}
	}
	return out, l.parse(out, typ, at)
}

// readTrigger returns the target of a trigger of a ScaledObject.
func (l *targetList) readTrigger(n *yaml.Node, at targetkind.Place) (*listedTarget, error) {
	res := scalarValue(findKey(n, "type"))
	if res != resourceCPU && res != resourceMemory {
		if res == "" || hasVariable(res) {
			return nil, fmt.Errorf("%s doesn't say which type it has", at)
		}
		return nil, nil
	}
	meta, err := l.placeEditor.at(slices.Concat(at, fieldPlace("metadata")))
	if err != nil {
		return nil, err
	}
	out := &listedTarget{typed: n, typeKey: "metricType", valued: meta, valueKey: valueKey}
	out.Resource, out.Container = res, scalarValue(findKey(meta, "containerName"))
	if findKey(n, out.typeKey) == nil {
		// Older versions of KEDA have the type here.
		out.typed, out.typeKey = meta, "type"
	}
	return out, l.parse(out, scalarValue(findKey(out.typed, out.typeKey)), at)
}

func (l *targetList) parse(out *listedTarget, typ string, at targetkind.Place) error {
	for _, n := range []*yaml.Node{findKey(out.typed, out.typeKey), findKey(out.valued, out.valueKey)} {
		if n != nil && (n.Kind != yaml.ScalarNode || l.shared[n]) {
			return fmt.Errorf("%s uses YAML anchors, so a change would affect other places too. Write it out in the file", at)
		}
		if v := scalarValue(n); hasVariable(v) || strings.Contains(v, "{{") {
			return fmt.Errorf("%s has %q, which comes from a variable. Write the value out in the file", at, v)
		}
	}
	value := strings.TrimSpace(scalarValue(findKey(out.valued, out.valueKey)))
	switch typ {
	case metricUtilization:
		percent, err := strconv.ParseInt(value, 10, 32)
		if err != nil || percent <= 0 || percent > math.MaxInt32 {
			return fmt.Errorf("%s has the utilization %q, which is not a whole number", at, value)
		}
		out.Utilization = int32(percent)
	case metricAverageValue:
		q, err := resource.ParseQuantity(value)
		if err != nil {
			return fmt.Errorf("%s has the value %q, which is not a quantity", at, value)
		}
		out.Value = &q
	default:
		return fmt.Errorf("%s has the target type %q; known are %s and %s", at, typ, metricUtilization, metricAverageValue)
	}
	return nil
}

var percentageKey = regexp.MustCompile(`(?i)^(target(average)?(cpu|memory)(average)?(utilization)?(percent(age)?)?|(cpu|memory)(average)?(target)?utilization(percent(age)?)?)$`)

// PercentageValue returns the path of a value that looks like the utilization
// target of a chart, such as autoscaling.targetCPUUtilizationPercentage, or "".
func PercentageValue(content []byte, release *FluxRelease) string {
	f, err := parseYAMLFile(content)
	if err != nil {
		return ""
	}
	root, _ := f.rootMapping(0)
	if release != nil {
		v, err := findFluxValues(f, *release)
		if err != nil {
			return ""
		}
		root = nodeAt(v.root, v.base)
	}
	return percentageValue(root, nil)
}

func percentageValue(n *yaml.Node, at targetkind.Place) string {
	if n == nil || n.Kind != yaml.MappingNode {
		return ""
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, value := n.Content[i].Value, n.Content[i+1]
		here := slices.Concat(at, fieldPlace(key))
		if value.Kind == yaml.ScalarNode && value.Tag == "!!int" && percentageKey.MatchString(key) {
			return strings.TrimPrefix(here.String(), ".")
		}
		if found := percentageValue(value, here); found != "" {
			return found
		}
	}
	return ""
}
