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

package policies

import (
	"regexp"
	"slices"
	"strings"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
)

// Workload is what a policy selects. It always names its cluster.
type Workload = autoscalingv1alpha1.TargetIdentity

// Selector selects the workloads that match all of its fields. In names, * stands
// for any characters. A field that is nil matches everything.
type Selector struct {
	Clusters   []string `json:"clusters,omitempty"`
	Namespaces []string `json:"namespaces,omitempty"`
	// Kinds are Kind or Kind.group.
	Kinds []string `json:"kinds,omitempty"`
	Names []string `json:"names,omitempty"`
}

// Scope selects the workloads that match any of Include, or all if that is nil, and
// none of Exclude.
type Scope struct {
	Include []Selector `json:"include,omitempty"`
	Exclude []Selector `json:"exclude,omitempty"`
	// OtherClusters is true when names of clusters were left out for a caller who
	// can't see them. It is never saved.
	OtherClusters bool `json:"otherClusters,omitempty"`
	// OtherNamespaces is the same for names of namespaces.
	OtherNamespaces bool `json:"otherNamespaces,omitempty"`
}

func matchesAny(patterns []string, s string) bool {
	return patterns == nil || slices.ContainsFunc(patterns, func(p string) bool { return access.Matches(p, s) })
}

func matchesKind(pattern string, w Workload) bool {
	kind, group, ok := strings.Cut(pattern, ".")
	return access.Matches(kind, w.Kind) && (!ok || access.Matches(group, w.Group))
}

func (s Selector) matches(w Workload) bool {
	return matchesAny(s.Clusters, w.Cluster) && matchesAny(s.Namespaces, w.Namespace) && matchesAny(s.Names, w.Name) &&
		(s.Kinds == nil || slices.ContainsFunc(s.Kinds, func(p string) bool { return matchesKind(p, w) }))
}

// Matches tells whether s selects w.
func (s Scope) Matches(w Workload) bool {
	match := func(sel Selector) bool { return sel.matches(w) }
	return (s.Include == nil || slices.ContainsFunc(s.Include, match)) && !slices.ContainsFunc(s.Exclude, match)
}

// visible returns s as somebody sees it who can only see what is in reader. ok is false
// when s selects nothing there.
func (s Scope) visible(reader access.Scope) (seen Scope, ok bool) {
	if reader.All() {
		return s, true
	}
	reduce := func(selectors []Selector) (out []Selector) {
		for _, sel := range selectors {
			reached := reader.Reaches(sel.Clusters, sel.Namespaces)
			clusters := slices.DeleteFunc(slices.Clone(sel.Clusters), func(p string) bool { return reached.Reaches([]string{p}, nil).Nowhere() })
			namespaces := slices.DeleteFunc(slices.Clone(sel.Namespaces), func(p string) bool { return reached.Reaches(nil, []string{p}).Nowhere() })
			seen.OtherClusters = seen.OtherClusters || len(clusters) < len(sel.Clusters)
			seen.OtherNamespaces = seen.OtherNamespaces || len(namespaces) < len(sel.Namespaces)
			if !reached.Nowhere() {
				sel.Clusters, sel.Namespaces = clusters, namespaces
				out = append(out, sel)
			}
		}
		return out
	}
	seen.Include = reduce(s.Include)
	seen.Exclude = reduce(s.Exclude)
	return seen, s.Include == nil || seen.Include != nil
}

// only tells whether s can only select workloads in what the writer has, and names nothing
// else.
func (s Scope) only(writer access.Scope) bool {
	if writer.All() {
		return true
	}
	within := func(sel Selector) bool {
		for _, cluster := range orAll(sel.Clusters) {
			for _, namespace := range orAll(sel.Namespaces) {
				if !writer.Includes(cluster, namespace) {
					return false
				}
			}
		}
		return true
	}
	return s.Include != nil &&
		!slices.ContainsFunc(s.Include, func(sel Selector) bool { return !within(sel) }) &&
		!slices.ContainsFunc(s.Exclude, func(sel Selector) bool { return !writer.Named(sel.Clusters, sel.Namespaces) })
}

// orAll returns names, or the empty one for all.
func orAll(names []string) []string {
	if len(names) == 0 {
		return []string{""}
	}
	return names
}

var kindRE = regexp.MustCompile(`^[A-Z*][A-Za-z0-9*]*(\.[a-z0-9.*-]*)?$`)

const maxSelectors = 50

func (s Scope) check() error {
	if s.OtherClusters {
		return invalidf("scope.otherClusters can't be set: this policy also names clusters that this API key can't be used for")
	}
	if s.OtherNamespaces {
		return invalidf("scope.otherNamespaces can't be set: this policy also names namespaces that this API key can't be used for")
	}
	for name, selectors := range map[string][]Selector{"scope.include": s.Include, "scope.exclude": s.Exclude} {
		if selectors != nil && len(selectors) == 0 {
			return invalidf("%s is empty. Leave it out instead", name)
		}
		if len(selectors) > maxSelectors {
			return invalidf("%s has more than %d items", name, maxSelectors)
		}
		for _, sel := range selectors {
			if sel.Clusters == nil && sel.Namespaces == nil && sel.Kinds == nil && sel.Names == nil {
				return invalidf("%s has an item that selects everything. Leave out scope.include for that", name)
			}
			err := first(
				checkNames(name+".clusters", sel.Clusters, maxNames, 253), checkNames(name+".namespaces", sel.Namespaces, maxNames, 253),
				checkNames(name+".kinds", sel.Kinds, maxNames, 253), checkNames(name+".names", sel.Names, maxNames, 253),
			)
			if err != nil {
				return err
			}
			for _, kind := range sel.Kinds {
				if !kindRE.MatchString(kind) {
					return invalidf("%s.kinds: %q is neither Kind nor Kind.group", name, kind)
				}
			}
		}
	}
	return nil
}
