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
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Autoscaler kinds edited alongside the workload in raw manifests.
const (
	KindVerticalPodAutoscaler = "VerticalPodAutoscaler"
	KindScaledObject          = "ScaledObject"
)

const (
	resourceCPU    = "cpu"
	resourceMemory = "memory"
)

// modeOff is the VPA updateMode and container policy mode that disables updates.
const modeOff = "Off"

// AutoscalerNote reports what was done to an autoscaler found in the same
// manifest file as the workload.
type AutoscalerNote struct {
	Kind string
	Name string
	// Adjusted is true when the autoscaler document was changed.
	Adjusted bool
	// KeepsScalingPoint is true for a ScaledObject whose cpu/memory
	// Utilization triggers all follow the written requests (changed now or
	// already consistent), so its HPA's scaling point does not move.
	KeepsScalingPoint bool
	// Details lists the individual changes, or why nothing was changed.
	Details []string
}

// RawOptions configures RawWriter.Update.
type RawOptions struct {
	// SkipMissingContainers skips updates for containers that are not in the
	// manifest instead of failing (pod-level values may include injected sidecars).
	SkipMissingContainers bool
	// KeepUtilizationTargets lists the resources (cpu, memory) whose requests
	// were sized for their Utilization target: ScaledObject triggers on them
	// are left unchanged instead of rescaled.
	KeepUtilizationTargets []string
	// VPABounds holds recommended minAllowed/maxAllowed by VPA name and
	// container. They are applied to VPAs whose updateMode is not Off.
	VPABounds map[string]map[string]VPABounds
	// OnlyRaise leaves everything alone that would be lowered: minAllowed of a VPA, and the
	// percentages of a ScaledObject.
	OnlyRaise bool
}

// VPABounds are recommended VPA container policy bounds.
type VPABounds struct {
	MinAllowed *ResourceValues
	MaxAllowed *ResourceValues
}

// RawResult is the result of RawWriter.Update.
type RawResult struct {
	Content []byte
	// Skipped lists containers that were not found in the manifest.
	Skipped []string
	// Autoscalers reports the VerticalPodAutoscaler and ScaledObject documents
	// in the file that target the workload.
	Autoscalers []AutoscalerNote
	// Notes explain what else was written, in Markdown.
	Notes []string
}

// Update writes the resource updates into the workload document matching
// target and keeps the autoscalers in the same file consistent with them:
//   - VerticalPodAutoscaler: recommended bounds (opts.VPABounds) are applied:
//     minAllowed is set to the recommendation, maxAllowed is raised to it but
//     never lowered. Then minAllowed/maxAllowed are widened so that each new
//     request stays within them. updateMode Off is left untouched;
//   - KEDA ScaledObject: cpu/memory triggers with metricType Utilization are
//     rescaled so the absolute usage at which it scales stays the same,
//     except for opts.KeepUtilizationTargets. AverageValue and
//     non-cpu/memory triggers are left untouched.
func (w *RawWriter) Update(content []byte, target ManifestTarget, updates []ResourceUpdate, opts RawOptions) (*RawResult, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	spec, err := findTargetPodSpec(f, target)
	if err != nil {
		return nil, err
	}

	before := containerRequests(spec)
	res := &RawResult{}
	for _, update := range updates {
		if opts.SkipMissingContainers && findPodContainer(spec, update) == nil {
			res.Skipped = append(res.Skipped, update.ContainerName)
			continue
		}
		if err := updatePodContainer(f, spec, update); err != nil {
			return nil, fmt.Errorf("failed to update container %s: %w", update.ContainerName, err)
		}
	}
	if res.Autoscalers, err = adjustAutoscalers(f, target, before, containerRequests(spec), opts); err != nil {
		return nil, err
	}
	if res.Content, err = f.render(); err != nil {
		return nil, err
	}
	return res, nil
}

// adjustAutoscalers keeps the autoscalers of the target in f consistent with
// its requests before and after the change.
func adjustAutoscalers(f *yamlFile, target ManifestTarget, before, after podRequests, opts RawOptions) ([]AutoscalerNote, error) {
	var notes []AutoscalerNote
	for i := range f.docs {
		doc, err := f.rootMapping(i)
		if err != nil {
			continue
		}
		kind := scalarValue(findKey(doc, "kind"))
		name := scalarValue(findKey(findKey(doc, "metadata"), "name"))
		spec := findKey(doc, "spec")
		switch {
		case kind == KindVerticalPodAutoscaler && refMatches(findKey(spec, "targetRef"), target, ""):
			note, err := adjustVPA(f, spec, name, before.all, after.all, opts.VPABounds[name], opts.OnlyRaise)
			if err != nil {
				return nil, fmt.Errorf("VerticalPodAutoscaler %s: %w", name, err)
			}
			notes = append(notes, note)
		case kind == KindScaledObject && refMatches(findKey(spec, "scaleTargetRef"), target, "Deployment"):
			notes = append(notes, adjustScaledObject(f, spec, name, before.containers, after.containers, opts.KeepUtilizationTargets, opts.OnlyRaise))
		}
	}

	return notes, nil
}

func hasContainer(containers *yaml.Node, name string) bool {
	for _, c := range containers.Content {
		if n := findKey(c, "name"); n != nil && n.Value == name {
			return true
		}
	}
	return false
}

func scalarValue(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

// refMatches reports whether a targetRef/scaleTargetRef names the workload.
func refMatches(ref *yaml.Node, target ManifestTarget, defaultKind string) bool {
	if ref == nil || scalarValue(findKey(ref, "name")) != target.Name {
		return false
	}
	kind := scalarValue(findKey(ref, "kind"))
	if kind == "" {
		kind = defaultKind
	}
	if v := scalarValue(findKey(ref, "apiVersion")); v != "" && target.Definition != nil {
		if gv, err := schema.ParseGroupVersion(v); err != nil || gv.Group != target.Definition.Group {
			return false
		}
	}
	return target.Kind == "" || kind == target.Kind
}

// podRequests are the requests of the containers of a pod by name.
type podRequests struct {
	containers map[string]*ResourceValues
	// all includes the init containers, which a VPA can size but which a
	// Utilization trigger doesn't follow here.
	all map[string]*ResourceValues
}

func newPodRequests(containers, initContainers map[string]ResourceUpdate) podRequests {
	r := podRequests{map[string]*ResourceValues{}, map[string]*ResourceValues{}}
	for name, u := range containers {
		r.containers[name], r.all[name] = u.Requests, u.Requests
	}
	for name, u := range initContainers {
		r.all[name] = u.Requests
	}
	return r
}

// containerRequests reads each container's requests from the pod spec.
func containerRequests(spec *yaml.Node) podRequests {
	return newPodRequests(readContainers(findKey(spec, containersKey)), readContainers(findKey(spec, initContainersKey)))
}

func parseQuantity(n *yaml.Node) *resource.Quantity {
	v := scalarValue(n)
	if v == "" {
		return nil
	}
	q, err := resource.ParseQuantity(v)
	if err != nil {
		return nil
	}
	return &q
}

func pick(v *ResourceValues, res string) *resource.Quantity {
	if v == nil {
		return nil
	}
	if res == resourceCPU {
		return v.CPU
	}
	return v.Memory
}

func requestChanged(before, after map[string]*ResourceValues, container, res string) bool {
	b, a := pick(before[container], res), pick(after[container], res)
	if b == nil || a == nil {
		return b != a
	}
	return b.Cmp(*a) != 0
}

// adjustVPA applies the recommended bounds, then widens minAllowed/maxAllowed
// so every changed request stays in bounds.
func adjustVPA(f *yamlFile, spec *yaml.Node, name string, before, after map[string]*ResourceValues, bounds map[string]VPABounds, onlyRaise bool) (AutoscalerNote, error) {
	note := AutoscalerNote{Kind: KindVerticalPodAutoscaler, Name: name}
	mode := scalarValue(findKey(findKey(spec, "updatePolicy"), "updateMode"))
	if mode == "" {
		mode = "Auto"
	}
	if mode == modeOff {
		note.Details = append(note.Details, "updateMode is Off: the VPA only recommends, bounds left unchanged")
		return note, nil
	}
	if len(bounds) > 0 {
		if err := applyVPABounds(f, spec, bounds, &note); err != nil {
			return note, err
		}
	}
	policies := findKey(findKey(spec, "resourcePolicy"), "containerPolicies")
	if policies == nil || policies.Kind != yaml.SequenceNode {
		if !note.Adjusted {
			note.Details = append(note.Details, fmt.Sprintf("updateMode %s: no containerPolicies, no bounds to adjust", mode))
		}
		return note, nil
	}

	type bound struct {
		name string
		sign int
	}
	widened, already := []bound{{"minAllowed", -1}, {"maxAllowed", 1}}, "bounds already contain the new requests"
	if onlyRaise {
		widened, already = widened[1:], "no maxAllowed is below the new requests"
	}
	named := map[string]bool{}
	for _, p := range policies.Content {
		if n := scalarValue(findKey(p, "containerName")); n != "" && n != "*" {
			named[n] = true
		}
	}
	for _, p := range policies.Content {
		if p.Kind != yaml.MappingNode || scalarValue(findKey(p, "mode")) == modeOff {
			continue
		}
		policyName := scalarValue(findKey(p, "containerName"))
		controlled := []string{resourceCPU, resourceMemory}
		if cr := findKey(p, "controlledResources"); cr != nil && cr.Kind == yaml.SequenceNode {
			controlled = nil
			for _, r := range cr.Content {
				controlled = append(controlled, r.Value)
			}
		}
		for _, container := range sortedNames(after) {
			if policyName != container && (policyName != "*" || named[container]) {
				continue
			}
			for _, res := range controlled {
				if res != resourceCPU && res != resourceMemory {
					continue
				}
				req := pick(after[container], res)
				if req == nil || !requestChanged(before, after, container, res) {
					continue
				}
				for _, w := range widened {
					if d := widen(f, p, w.name, res, req, w.sign); d != "" {
						note.Adjusted = true
						note.Details = append(note.Details, fmt.Sprintf("%s (container %s)", d, container))
					}
				}
			}
		}
	}
	if !note.Adjusted {
		note.Details = append(note.Details, fmt.Sprintf("updateMode %s: %s", mode, already))
	}
	return note, nil
}

// applyVPABounds writes the recommended bounds into each container's policy.
// A container without its own policy gets one, copied from the "*" policy
// when there is one so that its mode and controlled resources are kept.
func applyVPABounds(f *yamlFile, spec *yaml.Node, bounds map[string]VPABounds, note *AutoscalerNote) error {
	resourcePolicy, err := f.ensureMapping(spec, "resourcePolicy")
	if err != nil {
		return err
	}
	policies, err := f.ensureSequence(resourcePolicy, "containerPolicies")
	if err != nil {
		return err
	}
	containers := make([]string, 0, len(bounds))
	for c := range bounds {
		containers = append(containers, c)
	}
	sort.Strings(containers)
	for _, container := range containers {
		policy := findPolicy(policies, container)
		if policy == nil {
			policy = &yaml.Node{Kind: yaml.MappingNode, Tag: tagMap}
			if wildcard := findPolicy(policies, "*"); wildcard != nil {
				if scalarValue(findKey(wildcard, "mode")) == modeOff {
					note.Details = append(note.Details, fmt.Sprintf("container %s: policy mode is Off, bounds left unchanged", container))
					continue
				}
				policy = copyNode(wildcard)
			}
			f.markStructural(policies)
			f.setScalar(policy, "containerName", container)
			policies.Content = append(policies.Content, policy)
			note.Adjusted = true
			note.Details = append(note.Details, fmt.Sprintf("added a containerPolicy for container %s", container))
		}
		if scalarValue(findKey(policy, "mode")) == modeOff {
			note.Details = append(note.Details, fmt.Sprintf("container %s: policy mode is Off, bounds left unchanged", container))
			continue
		}
		b := bounds[container]
		for _, res := range controlledResources(policy) {
			for _, s := range []struct {
				bound     string
				want      *resource.Quantity
				raiseOnly bool
			}{{"minAllowed", pick(b.MinAllowed, res), false}, {"maxAllowed", pick(b.MaxAllowed, res), true}} {
				d, changed, err := setBound(f, policy, s.bound, res, s.want, s.raiseOnly)
				if err != nil {
					return err
				}
				if d != "" {
					note.Adjusted = note.Adjusted || changed
					note.Details = append(note.Details, fmt.Sprintf("%s (container %s)", d, container))
				}
			}
		}
	}
	return nil
}

// setBound sets policy[bound][res] to want. With raiseOnly a current value
// above want is kept: a lower ceiling could cap the VPA under a peak the
// analysis window did not see. It returns a description and whether the
// value changed.
func setBound(f *yamlFile, policy *yaml.Node, bound, res string, want *resource.Quantity, raiseOnly bool) (string, bool, error) {
	if want == nil {
		return "", false, nil
	}
	cur := parseQuantity(findKey(findKey(policy, bound), res))
	switch {
	case cur != nil && cur.Cmp(*want) == 0:
		return "", false, nil
	case cur != nil && raiseOnly && cur.Cmp(*want) > 0:
		return fmt.Sprintf("%s.%s %s kept (wider than the recommended %s)", bound, res, cur.String(), want.String()), false, nil
	}
	m, err := f.ensureMapping(policy, bound)
	if err != nil {
		return "", false, err
	}
	f.setScalar(m, res, want.String())
	if cur == nil {
		return fmt.Sprintf("%s.%s set to %s", bound, res, want.String()), true, nil
	}
	return fmt.Sprintf("%s.%s %s -> %s", bound, res, cur.String(), want.String()), true, nil
}

func findPolicy(policies *yaml.Node, container string) *yaml.Node {
	for _, p := range policies.Content {
		if p.Kind == yaml.MappingNode && scalarValue(findKey(p, "containerName")) == container {
			return p
		}
	}
	return nil
}

// controlledResources returns the cpu/memory resources a policy controls.
func controlledResources(policy *yaml.Node) []string {
	cr := findKey(policy, "controlledResources")
	if cr == nil || cr.Kind != yaml.SequenceNode {
		return []string{resourceCPU, resourceMemory}
	}
	var out []string
	for _, r := range cr.Content {
		if r.Value == resourceCPU || r.Value == resourceMemory {
			out = append(out, r.Value)
		}
	}
	return out
}

func copyNode(n *yaml.Node) *yaml.Node {
	c := *n
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, child := range n.Content {
		c.Content[i] = copyNode(child)
	}
	c.Line, c.Column = 0, 0
	return &c
}

// widen moves policy[bound][res] to req when req lies outside it (sign -1 for
// minAllowed, +1 for maxAllowed). It returns a description of the change.
func widen(f *yamlFile, policy *yaml.Node, bound, res string, req *resource.Quantity, sign int) string {
	b := findKey(policy, bound)
	cur := parseQuantity(findKey(b, res))
	if cur == nil || req.Cmp(*cur)*sign <= 0 {
		return ""
	}
	f.setScalar(b, res, req.String())
	return fmt.Sprintf("%s.%s %s -> %s", bound, res, cur.String(), req.String())
}

// adjustScaledObject rescales cpu/memory Utilization triggers so the absolute
// scaling point stays where it was.
func adjustScaledObject(f *yamlFile, spec *yaml.Node, name string, before, after map[string]*ResourceValues, keep []string, onlyRaise bool) AutoscalerNote {
	note := AutoscalerNote{Kind: KindScaledObject, Name: name}
	triggers := findKey(spec, "triggers")
	if triggers == nil || triggers.Kind != yaml.SequenceNode {
		note.Details = append(note.Details, "no triggers")
		return note
	}
	tracked, untracked := 0, 0
	for i, t := range triggers.Content {
		typ := scalarValue(findKey(t, "type"))
		if typ != resourceCPU && typ != resourceMemory {
			continue
		}
		meta := findKey(t, "metadata")
		metricType := scalarValue(findKey(t, "metricType"))
		if metricType == "" {
			metricType = scalarValue(findKey(meta, "type"))
		}
		label := fmt.Sprintf("trigger %d (%s)", i, typ)
		switch metricType {
		case "Utilization":
		case "AverageValue":
			note.Details = append(note.Details, label+": AverageValue is an absolute target, left unchanged")
			continue
		default:
			untracked++
			note.Details = append(note.Details, fmt.Sprintf("%s: metric type %q, left unchanged", label, metricType))
			continue
		}
		if slices.Contains(keep, typ) {
			tracked++
			note.Details = append(note.Details, label+": the requests are sized for this Utilization target, left unchanged")
			continue
		}
		valueNode := findKey(meta, valueKey)
		value, err := strconv.ParseFloat(strings.TrimSpace(scalarValue(valueNode)), 64)
		if err != nil || value <= 0 {
			untracked++
			note.Details = append(note.Details, label+": no numeric value, left unchanged")
			continue
		}
		oldReq, newReq, why := utilizationBase(before, after, scalarValue(findKey(meta, "containerName")), typ)
		if why != "" {
			untracked++
			note.Details = append(note.Details, label+": "+why+", left unchanged")
			continue
		}
		tracked++
		if oldReq == newReq {
			continue
		}
		next := int64(math.Max(1, math.Round(value*oldReq/newReq)))
		oldValue, newValue := scalarValue(valueNode), strconv.FormatInt(next, 10)
		if newValue == oldValue {
			continue
		}
		if onlyRaise && next < int64(math.Ceil(value)) {
			tracked--
			untracked++
			note.Details = append(note.Details, fmt.Sprintf("%s: Utilization stays at %s%%, because values are only raised here. "+
				"It stands for more usage with the higher request, so pods are added later than now", label, oldValue))
			continue
		}
		f.setScalar(meta, valueKey, newValue)
		note.Adjusted = true
		note.Details = append(note.Details, fmt.Sprintf("%s: Utilization %s%% -> %s%%", label, oldValue, newValue))
	}
	note.KeepsScalingPoint = tracked > 0 && untracked == 0
	if len(note.Details) == 0 {
		note.Details = append(note.Details, "no cpu/memory Utilization trigger depends on the changed requests")
	}
	return note
}

// utilizationBase returns the requests a Utilization target is relative to,
// before and after the update: the named container's, or the sum over all
// containers of the pod (as the HPA computes it).
func utilizationBase(before, after map[string]*ResourceValues, container, res string) (float64, float64, string) {
	names := []string{container}
	if container == "" {
		names = sortedNames(after)
	}
	var oldSum, newSum float64
	for _, n := range names {
		b, a := pick(before[n], res), pick(after[n], res)
		if b == nil || a == nil {
			return 0, 0, fmt.Sprintf("container %q has no %s request", n, res)
		}
		oldSum += b.AsApproximateFloat64()
		newSum += a.AsApproximateFloat64()
	}
	if oldSum <= 0 || newSum <= 0 {
		return 0, 0, fmt.Sprintf("zero %s request", res)
	}
	return oldSum, newSum, ""
}

func sortedNames(m map[string]*ResourceValues) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// RestoreAutoscalers sets what an earlier Update made less careful, because of lower requests, back
// to what base has: a minAllowed of a VPA that is lower, and a Utilization percentage of a
// ScaledObject that is higher. restored tells for which requests, where an empty container
// means any. uncapped tells for which resources a VPA also loses the maxAllowed that base doesn't
// have, or the whole policy of the container when that is new.
func RestoreAutoscalers(content, base []byte, target ManifestTarget, restored, uncapped func(container, res string) bool) ([]byte, error) {
	f, err := parseYAMLFile(content)
	if err != nil {
		return nil, err
	}
	old, err := parseYAMLFile(base)
	if err != nil {
		return nil, err
	}
	before := map[string]*yaml.Node{}
	autoscalersOf(old, target, func(kind, name string, spec *yaml.Node) { before[kind+" "+name] = spec })
	autoscalersOf(f, target, func(kind, name string, spec *yaml.Node) {
		was := before[kind+" "+name]
		if was == nil {
			return
		}
		if kind == KindScaledObject {
			restorePercentages(f, findKey(spec, "triggers"), findKey(was, "triggers"), restored)
			return
		}
		policies, had := findKey(findKey(spec, "resourcePolicy"), "containerPolicies"), findKey(findKey(was, "resourcePolicy"), "containerPolicies")
		if policies == nil {
			return
		}
		removeCaps(f, spec, had, uncapped)
		if had == nil {
			return
		}
		for _, p := range had.Content {
			container := scalarValue(findKey(p, "containerName"))
			policy := findPolicy(policies, container)
			if container == "*" {
				container = ""
			}
			for _, res := range []string{resourceCPU, resourceMemory} {
				least := findKey(policy, "minAllowed")
				is, want := parseQuantity(findKey(least, res)), findKey(findKey(p, "minAllowed"), res)
				if q := parseQuantity(want); is != nil && q != nil && is.Cmp(*q) < 0 && restored(container, res) {
					f.setScalar(least, res, want.Value)
				}
			}
		}
	})
	return f.render()
}

// removeCaps removes what caps the containers in the policies of a VPA and isn't in had, its
// policies before.
func removeCaps(f *yamlFile, spec, had *yaml.Node, uncapped func(container, res string) bool) {
	resourcePolicy := findKey(spec, "resourcePolicy")
	policies := findKey(resourcePolicy, "containerPolicies")
	capped := func(p *yaml.Node) (all []string) {
		container := scalarValue(findKey(p, "containerName"))
		for _, res := range []string{resourceCPU, resourceMemory} {
			if container != "" && container != "*" && uncapped(container, res) {
				all = append(all, res)
			}
		}
		return all
	}
	added := func(p *yaml.Node) bool {
		return len(capped(p)) > 0 && (had == nil || findPolicy(had, scalarValue(findKey(p, "containerName"))) == nil)
	}
	if len(policies.Content) > 0 && !slices.ContainsFunc(policies.Content, func(p *yaml.Node) bool { return !added(p) }) {
		if len(resourcePolicy.Content) == 2 {
			f.removeKey(spec, "resourcePolicy")
		} else {
			f.removeKey(resourcePolicy, "containerPolicies")
		}
		return
	}
	for i := len(policies.Content) - 1; i >= 0; i-- {
		p := policies.Content[i]
		if added(p) {
			f.removeItem(policies, i)
			continue
		}
		for _, res := range capped(p) {
			most := findKey(p, "maxAllowed")
			before := findPolicy(had, scalarValue(findKey(p, "containerName")))
			switch {
			case findKey(most, res) == nil || readKey(readKey(before, "maxAllowed"), res) != nil:
			case len(most.Content) == 2:
				f.removeKey(p, "maxAllowed")
			default:
				f.removeKey(most, res)
			}
		}
	}
}

// autoscalersOf calls do for the VPAs and ScaledObjects of target in f.
func autoscalersOf(f *yamlFile, target ManifestTarget, do func(kind, name string, spec *yaml.Node)) {
	for i := range f.docs {
		doc, err := f.rootMapping(i)
		if err != nil {
			continue
		}
		kind, spec := scalarValue(findKey(doc, "kind")), findKey(doc, "spec")
		if kind == KindVerticalPodAutoscaler && refMatches(findKey(spec, "targetRef"), target, "") ||
			kind == KindScaledObject && refMatches(findKey(spec, "scaleTargetRef"), target, "Deployment") {
			do(kind, scalarValue(findKey(findKey(doc, "metadata"), "name")), spec)
		}
	}
}

func restorePercentages(f *yamlFile, triggers, had *yaml.Node, restored func(container, res string) bool) {
	if triggers == nil || had == nil {
		return
	}
	percentage := func(t *yaml.Node) (meta *yaml.Node, res, container string, value float64) {
		meta, res = findKey(t, "metadata"), scalarValue(findKey(t, "type"))
		metric := scalarValue(findKey(t, "metricType"))
		if metric == "" {
			metric = scalarValue(findKey(meta, "type"))
		}
		if metric == "Utilization" && (res == resourceCPU || res == resourceMemory) {
			value, _ = strconv.ParseFloat(strings.TrimSpace(scalarValue(findKey(meta, valueKey))), 64)
		}
		return meta, res, scalarValue(findKey(meta, "containerName")), value
	}
	// A trigger can have been added at the end since, for example for the forecast.
	for i := range min(len(triggers.Content), len(had.Content)) {
		meta, res, container, is := percentage(triggers.Content[i])
		was, resBefore, containerBefore, want := percentage(had.Content[i])
		if res == resBefore && container == containerBefore && want > 0 && is > want && restored(container, res) {
			f.setScalar(meta, valueKey, scalarValue(findKey(was, valueKey)))
		}
	}
}
