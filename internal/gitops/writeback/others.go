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

package writeback

import (
	"cmp"
	"slices"

	"k8s.io/apimachinery/pkg/util/validation"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

const kindKustomization = "Kustomization"

// markOthers sets OtherObject of the edits that are for something else than the workload.
//
// A manifest without a namespace is where that of the workload in the same file is, if that has
// none either. Otherwise nobody can tell where it is, and neither for a patch whose target has no
// namespace or a regular expression for it.
func (r Request) markOthers(edits []FileEdit) {
	type place struct {
		path  string
		inner bool
	}
	nearby := map[place]bool{}
	for i := range edits {
		e := &edits[i]
		s, own := r.subject(*e)
		switch {
		case !own:
			e.OtherObject = &OtherObject{}
			if s != nil {
				e.OtherObject = &OtherObject{Kind: s.Kind, Name: s.Name, Namespace: cmp.Or(s.Into, s.Namespace)}
				if s.Kind == kindKustomization {
					e.OtherObject.Namespace = s.Into // Its own namespace says nothing about what it applies.
				}
			}
		case s != nil && s.Namespace == "" && !s.Selected && r.owns(s):
			nearby[place{e.Path, e.Inner != nil}] = true
		}
	}
	for i := range edits {
		e := &edits[i]
		unknown := e.Inner != nil && e.Inner.Selected
		if o := e.OtherObject; o != nil && o.Namespace == "" && o.Kind != kindKustomization && !unknown && nearby[place{e.Path, e.Inner != nil}] {
			o.Namespace = r.Target.Namespace
		}
		e.Outer, e.Inner = nil, nil
	}
}

// subject returns the resource that a value is for, or nil when the file doesn't say it, and
// whether that is the workload or something that is only there for it.
func (r Request) subject(e FileEdit) (s *writer.Subject, own bool) {
	outer, inner := e.Outer, e.Inner
	switch {
	case r.Type == autoscalingv1alpha1.WriteBackTypeHelm && e.Path == r.Path:
		return nil, true
	case outer == nil && inner == nil:
		return nil, r.helmValues()
	case outer != nil && outer.Kind == kindKustomization:
		if r.Type != autoscalingv1alpha1.WriteBackTypeFluxKustomization || !r.fluxNames(outer) {
			return outer, false
		}
		if inner == nil {
			return nil, true
		}
		patched := *inner
		patched.Into = outer.Into
		if patched.Selected && !r.selects(&patched) {
			return &patched, false
		}
		return &patched, r.owns(&patched)
	case inner != nil:
		return inner, r.owns(inner)
	}
	return outer, r.owns(outer) || r.hasValues(outer)
}

// selects tells whether the target s of a patch is only for one namespace, or doesn't say any. It
// replaces what s has as its namespace by the only one, or by nothing.
func (r Request) selects(s *writer.Subject) bool {
	switch {
	case s.Into != "" || s.Namespace == "":
		s.Namespace = ""
	case s.Namespace == r.Target.Namespace+"|default":
		// The writer adds such a target, because kustomize takes default for a manifest without one.
		s.Namespace = r.Target.Namespace
	case len(validation.IsDNS1123Label(s.Namespace)) > 0:
		s.Namespace = ""
		return false
	}
	return true
}

// owns tells whether s is the workload or scales it.
func (r Request) owns(s *writer.Subject) bool {
	if ns := cmp.Or(s.Into, s.Namespace); ns != "" && ns != r.Target.Namespace {
		return false
	}
	is := func(o *writer.EditedObject) bool {
		return o != nil && o.Name == r.Target.Name && (r.Target.Kind == "" || o.Kind == r.Target.Kind)
	}
	if is(&s.EditedObject) && s.Into == "" && slices.Contains(s.Placed, r.Target.Namespace) {
		return false // The other manifest is the workload.
	}
	return is(&s.EditedObject) || is(s.Scales) ||
		s.Kind == writer.KindVerticalPodAutoscaler && r.VPABounds[s.Name] != nil ||
		r.Autoscaler != nil && s.Kind == string(r.Autoscaler.Kind) && s.Name == r.Autoscaler.Name
}

// hasValues tells whether the file has the Helm values of the workload in s.
func (r Request) hasValues(s *writer.Subject) bool {
	if r.Type != autoscalingv1alpha1.WriteBackTypeFluxHelmRelease {
		return false
	}
	if s.Kind == "ConfigMap" {
		return r.Flux != nil && r.Flux.ValuesConfigMap != nil && s.Name == r.Flux.ValuesConfigMap.Name && r.fluxNamespace(s)
	}
	return s.Kind == "HelmRelease" && r.fluxNames(s)
}

func (r Request) fluxNames(s *writer.Subject) bool {
	return r.Flux == nil || (r.Flux.Name == "" || s.Name == r.Flux.Name) && r.fluxNamespace(s)
}

func (r Request) fluxNamespace(s *writer.Subject) bool {
	return r.Flux.Namespace == "" || s.Namespace == "" || s.Namespace == r.Flux.Namespace
}
