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
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// State tells whether a kind can be used in a cluster.
type State string

const (
	// StateActive means that resources of the kind can be read.
	StateActive State = "Active"
	// StateNotInstalled means that the cluster doesn't have the kind.
	StateNotInstalled State = "NotInstalled"
	// StateVersionNotServed means that the cluster has the kind, but only in
	// versions the definition was not written for.
	StateVersionNotServed State = "VersionNotServed"
	// StateForbidden means that the permission to read the kind is missing.
	StateForbidden State = "Forbidden"
	// StateDisabled means that the preset is turned off.
	StateDisabled State = "Disabled"
	// StateUnknown means that the check failed.
	StateUnknown State = "Unknown"
)

// Availability is the state of one kind.
type Availability struct {
	*Definition
	State State
	// Version is the version to read the kind with; empty when there is none.
	Version string
	// Message says what to do about a state other than Active, NotInstalled
	// and Disabled.
	Message string
}

// NeedsAttention reports whether the user should know: a kind that isn't
// installed or was turned off is as it should be.
func (a Availability) NeedsAttention() bool { return a.Message != "" }

// Check returns the state of every kind, including intermediates and those of
// disabled presets, sorted by group and kind. It lists one resource of each
// kind in the namespaces, or in the whole cluster when there are none, and
// never fails as a whole.
func (r *Registry) Check(ctx context.Context, reader client.Reader, mapper meta.RESTMapper, namespaces ...string) []Availability {
	if len(namespaces) == 0 {
		namespaces = []string{""}
	}
	var out []Availability
	for _, d := range slices.Concat(r.Definitions(), sorted(maps.Values(r.intermediates))) {
		// An intermediate can have a definition of its own.
		if other := r.Lookup(d.GroupKind()); other == nil || other == d {
			out = append(out, check(ctx, d, reader, mapper, namespaces))
		}
	}
	for _, d := range r.disabled {
		// A definition of the user can replace a disabled one.
		if r.Lookup(d.GroupKind()) == nil {
			out = append(out, Availability{Definition: d, State: StateDisabled})
		}
	}
	slices.SortStableFunc(out, func(a, b Availability) int {
		return strings.Compare(a.GroupKind().String(), b.GroupKind().String())
	})
	return out
}

func check(ctx context.Context, d *Definition, reader client.Reader, mapper meta.RESTMapper, namespaces []string) Availability {
	a := Availability{Definition: d}
	resource := d.Resource + "." + d.Group
	failed := func(state State, format string, args ...any) Availability {
		a.State, a.Message = state, fmt.Sprintf(format, args...)
		return a
	}
	mappings, err := mapper.RESTMappings(d.GroupKind())
	switch {
	case meta.IsNoMatchError(err) || err == nil && len(mappings) == 0:
		a.State = StateNotInstalled
		return a
	case err != nil:
		return failed(StateUnknown, "can't find out whether %s is installed: %v", resource, err)
	}
	served := make([]string, 0, len(mappings))
	for _, m := range mappings {
		served = append(served, m.GroupVersionKind.Version)
	}
	i := slices.IndexFunc(d.Versions, func(v string) bool { return slices.Contains(served, v) })
	if i < 0 {
		return failed(StateVersionNotServed, "the cluster serves %s in %s, but its definition is for %s",
			resource, strings.Join(served, ", "), strings.Join(d.Versions, ", "))
	}
	a.Version = d.Versions[i]

	for _, ns := range namespaces {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(d.GroupKind().WithVersion(a.Version).GroupVersion().WithKind(d.Kind.Kind + "List"))
		err := reader.List(ctx, list, client.InNamespace(ns), client.Limit(1))
		switch {
		case err == nil:
		case meta.IsNoMatchError(err) || apierrors.IsNotFound(err):
			// The kind was removed since the mapper read it.
			a.State, a.Version = StateNotInstalled, ""
			return a
		case apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):
			return failed(StateForbidden, "missing permission to get and list %s", resource)
		default:
			return failed(StateUnknown, "can't list %s: %v", resource, err)
		}
	}
	a.State = StateActive
	return a
}
