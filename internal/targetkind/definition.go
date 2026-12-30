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

// Package targetkind describes the kinds of resources Sartor can size besides
// Deployments, StatefulSets and DaemonSets: which pods belong to a resource,
// where its containers are, and which fields hold their requests and limits.
//
// The definitions are data. The presets subdirectory has those of common kinds
// and operators, and users add or replace definitions in the same format.
package targetkind

import (
	"errors"
	"fmt"
	"regexp"
	"slices"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"

	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
)

// Kinds that create pods without being a target kind of a Set.
const (
	kindDeployment  = "Deployment"
	kindStatefulSet = "StatefulSet"
	kindDaemonSet   = "DaemonSet"
	kindReplicaSet  = "ReplicaSet"
	kindJob         = "Job"
	kindPod         = "Pod"

	groupApps  = "apps"
	groupBatch = "batch"
)

// Set is a preset, or a definition of the user: the target kinds of one
// operator or API.
type Set struct {
	// Name identifies a preset in the configuration.
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Intermediates are other kinds between a resource and its pods. They are
	// only read to find the owner of a pod.
	Intermediates []Intermediate `json:"intermediates,omitempty"`
	Kinds         []Kind         `json:"kinds"`
}

// Object is a kind of the Kubernetes API.
type Object struct {
	// Group is empty for the core API.
	Group string `json:"group,omitempty"`
	Kind  string `json:"kind"`
	// Resource is the plural name, which RBAC rules use.
	Resource string `json:"resource"`
	// Versions are the versions the paths are valid for. The first one the
	// cluster serves is used.
	Versions []string `json:"versions"`
}

// GroupKind returns the group and kind.
func (o Object) GroupKind() schema.GroupKind { return schema.GroupKind{Group: o.Group, Kind: o.Kind} }

// Intermediate is a kind of object that an operator creates between its resource
// and the pods.
type Intermediate struct {
	Object `json:",inline"`
	// Pods is a list with the pods the object creates, each with a spec. It
	// tells what the pods get, like the pod template of a StatefulSet.
	Pods Path `json:"pods,omitzero"`
}

// Kind is a kind of resource that owns pods.
type Kind struct {
	Object `json:",inline"`
	// Runs is true when the pods run to completion. They are sized from the
	// peak usage of the last runs.
	Runs bool `json:"runs,omitempty"`
	// LastRuns is how many of the last runs in the analysis window count, 10
	// by default. More cover a rarer peak, fewer forget an old one sooner.
	LastRuns int `json:"lastRuns,omitempty"`
	// Components are the groups of pods that a resource creates, each with its
	// own containers and replicas.
	Components []Component `json:"components"`
}

// With fewer than minLastRuns runs, nothing is ever lowered.
const minLastRuns, maxLastRuns = 3, 100

// RunsToSize returns how many of the last runs count, 0 unless the pods run to
// completion.
func (k *Kind) RunsToSize() int {
	switch {
	case !k.Runs:
		return 0
	case k.LastRuns == 0:
		return metricsapi.DefaultLastRuns
	}
	return k.LastRuns
}

// Component is a group of equal pods.
type Component struct {
	// Name identifies the component in a resource.
	Name Template `json:"name"`
	// ForEach is a list with one component for each item. Paths that start
	// with "item." are relative to the item.
	ForEach Path `json:"forEach,omitzero"`
	// Single refuses a resource whose list has more than one item, for kinds
	// where the pods don't tell which item they belong to.
	Single bool `json:"single,omitempty"`
	// When is a field that must exist and not be false for the component to exist.
	When Path `json:"when,omitzero"`
	// Pods tells which pods belong to the component.
	Pods PodSource `json:"pods,omitzero"`
	// Replicas is the field with the number of pods.
	Replicas Path `json:"replicas,omitzero"`
	// PodSpec is a Kubernetes PodSpec, whose containers can all be sized.
	PodSpec Path `json:"podSpec,omitzero"`
	// TemplateRef is a reference to another workload that has the pod
	// template, used when it is set.
	TemplateRef Path `json:"templateRef,omitzero"`
	// Containers are containers with a field of their own for the resources.
	// The operator always runs them, so they don't have to be in PodSpec.
	Containers []Container `json:"containers,omitempty"`
}

// PodSource identifies the pods of a component by what creates them.
type PodSource struct {
	// CreatedBy is the kind of the object that creates the pods: Deployment,
	// StatefulSet, DaemonSet, ReplicaSet, Job or an intermediate. Empty means
	// that the resource itself does.
	CreatedBy string `json:"createdBy,omitempty"`
	// Name is the name of that object. ReplicaSets and Jobs have generated
	// names and are found by their owner instead.
	Name Template `json:"name,omitzero"`
}

// Container is a container whose resources are in a field of their own.
type Container struct {
	Name Template `json:"name"`
	// When is a field that must exist and not be false for the container to exist.
	When Path `json:"when,omitzero"`
	// Resources is the field with the requests and limits.
	Resources Path `json:"resources"`
	// OverriddenBy is a field whose requests and limits win, value by value,
	// over those in Resources.
	OverriddenBy Path `json:"overriddenBy,omitzero"`
	// InheritsFrom is a field the operator uses instead while Resources is
	// not set at all.
	InheritsFrom Path `json:"inheritsFrom,omitzero"`
	// AddToList allows adding the container to the list Resources goes
	// through when it is not in it, with nothing but its name and resources.
	// The operator must fill in the rest, such as the image.
	AddToList bool `json:"addToList,omitempty"`
	// MemorySettings fix how much memory the container takes, whatever its
	// usage was so far. Its memory limit is not lowered below them.
	MemorySettings []MemorySetting `json:"memorySettings,omitempty"`
}

// MemorySetting is a setting for the memory of a program. Either Field or
// Variable is set.
type MemorySetting struct {
	// Runtime is jvm or postgresql, which says how the value is written.
	Runtime string `json:"runtime"`
	// Field is the field of the resource with the value.
	Field Path `json:"field,omitzero"`
	// Variable is an environment variable of the generated container.
	Variable string `json:"variable,omitempty"`
}

var (
	kindRE    = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
	versionRE = regexp.MustCompile(`^v[1-9][0-9]*((alpha|beta)[1-9][0-9]*)?$`)
)

// Builtin reports whether Sartor sizes the kind without a definition. The API
// group of these kinds was never looked at, so a kind without a definition is
// built in whatever its group.
func Builtin(kind string) bool {
	return slices.Contains([]string{kindDeployment, kindStatefulSet, kindDaemonSet}, kind)
}

func builtin(gk schema.GroupKind) bool { return gk.Group == groupApps && Builtin(gk.Kind) }

// NeedsComponent reports whether a target of the kind must name a component.
// The definition decides and not the resource: when that has one component now
// and another one later, a target without a name would silently change.
func (k *Kind) NeedsComponent() bool {
	return len(k.Components) > 1 || !k.Components[0].ForEach.IsZero()
}

// UsesTemplates reports whether resources of the kind can take their pod
// template from another workload.
func (k *Kind) UsesTemplates() bool {
	return slices.ContainsFunc(k.Components, func(c Component) bool { return !c.TemplateRef.IsZero() })
}

// HasOperatorContainers reports whether an operator runs containers of its own in
// the pods, for which it can have default resources.
func (k *Kind) HasOperatorContainers() bool {
	return slices.ContainsFunc(k.Components, func(c Component) bool { return len(c.Containers) > 0 })
}

// validate returns every problem of the set, with the field it is in.
func (s *Set) validate() error {
	var errs []error
	if msgs := validation.IsDNS1123Label(s.Name); len(msgs) > 0 {
		errs = append(errs, fmt.Errorf("name: %q: %s", s.Name, msgs[0]))
	}
	if len(s.Kinds) == 0 {
		errs = append(errs, errors.New("kinds: at least one is required"))
	}
	seen := map[schema.GroupKind]bool{}
	object := func(o Object) error {
		if seen[o.GroupKind()] {
			return fmt.Errorf("%s is defined twice", o.GroupKind())
		}
		seen[o.GroupKind()] = true
		return o.validate()
	}
	for i, o := range s.Intermediates {
		errs = appendAt(errs, fmt.Sprintf("intermediates[%d]", i), object(o.Object))
		v := &pathValidator{errs: errs}
		v.path(fmt.Sprintf("intermediates[%d].pods", i), o.Pods, false)
		errs = v.errs
	}
	for i := range s.Kinds {
		k := &s.Kinds[i]
		errs = appendAt(errs, fmt.Sprintf("kinds[%d]", i), object(k.Object), k.validateComponents(s.Intermediates))
	}
	return errors.Join(errs...)
}

// appendAt appends the errors, each with the field that has it.
func appendAt(errs []error, field string, more ...error) []error {
	for _, err := range more {
		if err == nil {
			continue
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, e := range joined.Unwrap() {
				errs = append(errs, fmt.Errorf("%s.%w", field, e))
			}
			continue
		}
		errs = append(errs, fmt.Errorf("%s: %w", field, err))
	}
	return errs
}

func (o Object) validate() error {
	switch {
	case !kindRE.MatchString(o.Kind):
		return fmt.Errorf("kind %q is not the name of a kind", o.Kind)
	case o.Group != "" && len(validation.IsDNS1123Subdomain(o.Group)) > 0:
		return fmt.Errorf("group %q is not the name of an API group", o.Group)
	case len(validation.IsDNS1123Label(o.Resource)) > 0:
		return fmt.Errorf("resource %q is not the plural name of a kind, such as %q", o.Resource, "clusters")
	case len(o.Versions) == 0:
		return errors.New("versions: at least one is required")
	case builtin(o.GroupKind()):
		return fmt.Errorf("%s is built in and can't be defined", o.GroupKind())
	}
	for _, v := range o.Versions {
		if !versionRE.MatchString(v) {
			return fmt.Errorf("versions: %q is not an API version, such as %q", v, "v1beta1")
		}
	}
	return nil
}

func (k *Kind) validateComponents(intermediates []Intermediate) error {
	var errs []error
	if len(k.Components) == 0 {
		errs = append(errs, errors.New("components: at least one is required"))
	}
	switch {
	case k.LastRuns == 0:
	case !k.Runs:
		errs = append(errs, errors.New("lastRuns: only allowed if runs is true"))
	case k.LastRuns < minLastRuns || k.LastRuns > maxLastRuns:
		errs = append(errs, fmt.Errorf("lastRuns: must be from %d to %d", minLastRuns, maxLastRuns))
	}
	names := map[string]bool{}
	for i := range k.Components {
		c := &k.Components[i]
		field := fmt.Sprintf("components[%d]", i)
		if names[c.Name.raw] {
			errs = append(errs, fmt.Errorf("%s: the name %q is used twice", field, c.Name))
		}
		names[c.Name.raw] = true
		errs = appendAt(errs, field, c.validate(), c.Pods.validate(intermediates))
		// Without Job in between, only a Job itself creates pods that end.
		if byJob := c.Pods.CreatedBy == kindJob || k.Group == groupBatch && k.Kind == kindJob; byJob != k.Runs {
			errs = append(errs, fmt.Errorf("%s: runs must be true if Jobs create the pods, and only then", field))
		}
	}
	return errors.Join(errs...)
}

func (c *Component) validate() error {
	v := &pathValidator{}
	v.path("forEach", c.ForEach, false)
	v.item = !c.ForEach.IsZero()
	v.name("name", c.Name)
	if v.item {
		if !c.Name.usesItem() {
			v.fail("name", "must have a placeholder such as {item.name}, because forEach gives several components")
		}
	} else if c.Single {
		v.fail("single", "needs forEach")
	}
	v.path("when", c.When, false)
	v.path("replicas", c.Replicas, false)
	v.path("podSpec", c.PodSpec, false)
	v.path("templateRef", c.TemplateRef, false)
	switch n := c.Pods.Name; {
	case n.err != nil:
		v.fail("pods.name", n.err.Error())
	case n.usesItem() && !v.item:
		v.fail("pods.name", "{item.…} needs forEach")
	}
	if c.PodSpec.IsZero() && len(c.Containers) == 0 {
		v.fail("containers", "podSpec or containers is required")
	}
	names := map[string]bool{}
	for i, ct := range c.Containers {
		field := fmt.Sprintf("containers[%d].", i)
		v.name(field+"name", ct.Name)
		if names[ct.Name.raw] {
			v.fail(field+"name", fmt.Sprintf("%q is used twice", ct.Name))
		}
		names[ct.Name.raw] = true
		v.path(field+"when", ct.When, false)
		v.path(field+"resources", ct.Resources, true)
		v.path(field+"overriddenBy", ct.OverriddenBy, false)
		v.path(field+"inheritsFrom", ct.InheritsFrom, false)
		for j, m := range ct.MemorySettings {
			field := fmt.Sprintf("%smemorySettings[%d].", field, j)
			if !runtimecap.CanParse(runtimecap.Runtime(m.Runtime)) {
				v.fail(field+"runtime", fmt.Sprintf("%q must be jvm or postgresql", m.Runtime))
			}
			v.path(field+"field", m.Field, false)
			if m.Field.IsZero() == (m.Variable == "") {
				v.fail(field+"field", "either field or variable is required")
			}
		}
		if ct.AddToList && !ct.Resources.named() {
			v.fail(field+"addToList", "needs resources with a list, such as containers[name=app].resources")
		}
	}
	return errors.Join(v.errs...)
}

// pathValidator collects the problems of the paths and names of a component.
type pathValidator struct {
	// item is true when the component has ForEach.
	item bool
	errs []error
}

func (v *pathValidator) fail(field, message string) {
	v.errs = append(v.errs, fmt.Errorf("%s: %s", field, message))
}

func (v *pathValidator) path(field string, p Path, required bool) {
	switch {
	case p.IsZero() && required:
		v.fail(field, "is required")
	case p.err != nil:
		v.fail(field, p.err.Error())
	case p.item && !v.item:
		v.fail(field, fmt.Sprintf("%q needs forEach", p))
	}
}

func (v *pathValidator) name(field string, t Template) {
	switch {
	case t.IsZero():
		v.fail(field, "is required")
	case t.err != nil:
		v.fail(field, t.err.Error())
	case t.usesItem() && !v.item:
		v.fail(field, "{item.…} needs forEach")
	case t.hasWildcard():
		v.fail(field, "* is only allowed in pods.name")
	}
}

func (p PodSource) validate(intermediates []Intermediate) error {
	named := slices.Contains([]string{kindDeployment, kindStatefulSet, kindDaemonSet}, p.CreatedBy) ||
		slices.ContainsFunc(intermediates, func(o Intermediate) bool { return o.Kind == p.CreatedBy })
	generated := []string{"", kindReplicaSet, kindJob}
	switch {
	case named:
		if p.Name.IsZero() {
			return fmt.Errorf("pods.name: is required, the name of the %s", p.CreatedBy)
		}
	case slices.Contains(generated, p.CreatedBy):
		if !p.Name.IsZero() {
			return errors.New("pods.name: only allowed for a Deployment, StatefulSet, DaemonSet or intermediate")
		}
	default:
		return fmt.Errorf("pods.createdBy: %q must be Deployment, StatefulSet, DaemonSet, ReplicaSet, Job or an intermediate", p.CreatedBy)
	}
	return nil
}
