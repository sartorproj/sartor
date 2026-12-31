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
}

const anything = "*"

// matches tells whether s is pattern, in which * stands for any characters.
func matches(pattern, s string) bool {
	parts := strings.Split(pattern, anything)
	if len(parts) == 1 {
		return pattern == s
	}
	last := parts[len(parts)-1]
	s, ok := strings.CutPrefix(s, parts[0])
	if !ok || !strings.HasSuffix(s, last) {
		return false
	}
	s = strings.TrimSuffix(s, last)
	for _, part := range parts[1 : len(parts)-1] {
		_, after, found := strings.Cut(s, part)
		if !found {
			return false
		}
		s = after
	}
	return true
}

func matchesAny(patterns []string, s string) bool {
	return patterns == nil || slices.ContainsFunc(patterns, func(p string) bool { return matches(p, s) })
}

func matchesKind(pattern string, w Workload) bool {
	kind, group, ok := strings.Cut(pattern, ".")
	return matches(kind, w.Kind) && (!ok || matches(group, w.Group))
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

// visible returns s as somebody sees it who can only see these clusters. ok is false
// when s selects nothing in them.
func (s Scope) visible(clusters []string) (seen Scope, ok bool) {
	if clusters == nil {
		return s, true
	}
	reduce := func(selectors []Selector) (out []Selector) {
		for _, sel := range selectors {
			if sel.Clusters != nil {
				kept := slices.DeleteFunc(slices.Clone(sel.Clusters), func(p string) bool {
					return !slices.ContainsFunc(clusters, func(c string) bool { return matches(p, c) })
				})
				seen.OtherClusters = seen.OtherClusters || len(kept) < len(sel.Clusters)
				if len(kept) == 0 {
					continue
				}
				sel.Clusters = kept
			}
			out = append(out, sel)
		}
		return out
	}
	seen.Include = reduce(s.Include)
	seen.Exclude = reduce(s.Exclude)
	return seen, s.Include == nil || seen.Include != nil
}

// only tells whether s can only select workloads in these clusters, and names no
// others.
func (s Scope) only(clusters []string) bool {
	if clusters == nil {
		return true
	}
	named := func(sel Selector) bool {
		return !slices.ContainsFunc(sel.Clusters, func(c string) bool { return !slices.Contains(clusters, c) })
	}
	return s.Include != nil &&
		!slices.ContainsFunc(s.Include, func(sel Selector) bool { return sel.Clusters == nil || !named(sel) }) &&
		!slices.ContainsFunc(s.Exclude, func(sel Selector) bool { return !named(sel) })
}

var kindRE = regexp.MustCompile(`^[A-Z*][A-Za-z0-9*]*(\.[a-z0-9.*-]*)?$`)

const maxSelectors = 50

func (s Scope) check() error {
	if s.OtherClusters {
		return invalidf("scope.otherClusters can't be set: this policy also names clusters that this API key can't be used for")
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
