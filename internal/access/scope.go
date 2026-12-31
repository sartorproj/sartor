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

package access

import (
	"slices"
	"strings"
)

// Place is some namespaces of some clusters. In names, * stands for any characters.
type Place struct {
	// Clusters is nil for all of them.
	Clusters []string
	// Namespaces is nil for whole clusters, with what isn't in a namespace.
	Namespaces []string
}

// Scope says which clusters and namespaces something is about: those in any of its
// places. The zero value is nowhere.
//
// Everything that reads for somebody takes one, and Everything has to be asked for. What
// isn't in a single cluster is only in the scope of who sees all of them, and what isn't
// in a namespace only in that of who sees the whole cluster.
type Scope struct{ places []Place }

// Everything is every cluster, and what isn't in one. It is also for what Sartor does
// itself.
func Everything() Scope { return Scope{places: []Place{{}}} }

// In returns the scope of these places. An empty name is nowhere.
func In(places ...Place) Scope {
	var s Scope
	for _, p := range places {
		p.Clusters, p.Namespaces = named(p.Clusters), named(p.Namespaces)
		if somewhere(p) {
			s.places = append(s.places, p)
		}
	}
	return s
}

// named leaves out empty names.
func named(names []string) []string {
	if names == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == "" })
}

func somewhere(p Place) bool {
	return (p.Clusters == nil || len(p.Clusters) > 0) && (p.Namespaces == nil || len(p.Namespaces) > 0)
}

// Exactly returns the scope of clusters whose names have no patterns.
func Exactly(clusters []string) Scope {
	return In(Place{Clusters: exact(append([]string{}, clusters...))})
}

func exact(names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return strings.Contains(name, anything) })
}

// Places returns what s consists of. Nobody may change it.
func (s Scope) Places() []Place { return s.places }

// Or returns what is in s or in other.
func (s Scope) Or(other Scope) Scope { return Scope{places: slices.Concat(s.places, other.places)} }

// Nowhere tells whether there is nothing in s.
func (s Scope) Nowhere() bool { return len(s.places) == 0 }

// All tells whether everything is in s.
func (s Scope) All() bool {
	return slices.ContainsFunc(s.places, func(p Place) bool { return p.Clusters == nil && p.Namespaces == nil })
}

// Whole tells whether s has only whole clusters.
func (s Scope) Whole() bool {
	return !slices.ContainsFunc(s.places, func(p Place) bool { return p.Namespaces != nil })
}

// covers tells whether names has everything that name stands for. An empty one is in no
// list of names. A pattern has all that another one stands for if it matches the text of it.
func covers(names []string, name string) bool {
	return names == nil || name != "" && slices.ContainsFunc(names, func(pattern string) bool { return Matches(pattern, name) })
}

// Includes tells whether this is in s: a whole cluster if namespace is empty, and
// everything if both are. The names can be patterns.
func (s Scope) Includes(cluster, namespace string) bool {
	return slices.ContainsFunc(s.places, func(p Place) bool { return covers(p.Clusters, cluster) && covers(p.Namespaces, namespace) })
}

// Some tells whether something in the cluster is in s.
func (s Scope) Some(cluster string) bool {
	return slices.ContainsFunc(s.places, func(p Place) bool { return covers(p.Clusters, cluster) })
}

// Named tells whether s has places in all clusters and namespaces with these names or
// patterns. Nil stands for no names.
func (s Scope) Named(clusters, namespaces []string) bool {
	missing := func(names []string, of func(Place) []string) bool {
		return slices.ContainsFunc(names, func(name string) bool {
			return !slices.ContainsFunc(s.places, func(p Place) bool { return covers(of(p), name) })
		})
	}
	return !missing(clusters, func(p Place) []string { return p.Clusters }) && !missing(namespaces, func(p Place) []string { return p.Namespaces })
}

// Narrow returns what is in s and has one of these names, which aren't patterns. Nil
// stands for all of them.
func (s Scope) Narrow(clusters, namespaces []string) Scope {
	var out Scope
	for _, p := range s.places {
		p.Clusters, p.Namespaces = narrowed(p.Clusters, clusters), narrowed(p.Namespaces, namespaces)
		if somewhere(p) {
			out.places = append(out.places, p)
		}
	}
	return out
}

func narrowed(have, asked []string) []string {
	if asked == nil {
		return have
	}
	return slices.DeleteFunc(append([]string{}, asked...), func(name string) bool {
		return name == "" || strings.Contains(name, anything) || !covers(have, name)
	})
}

// Reaches returns the places of s that have something in common with clusters and
// namespaces with these patterns. Nil stands for all of them.
func (s Scope) Reaches(clusters, namespaces []string) Scope {
	return Scope{places: slices.DeleteFunc(slices.Clone(s.places), func(p Place) bool {
		return !share(p.Clusters, clusters) || !share(p.Namespaces, namespaces)
	})}
}

func share(a, b []string) bool {
	return a == nil || b == nil || slices.ContainsFunc(a, func(p string) bool {
		return slices.ContainsFunc(b, func(q string) bool { return Overlap(p, q) })
	})
}

// Product returns lists of names whose combinations are s, and false when there are none.
// Nil stands for all of them. known returns the clusters that patterns can stand for.
func (s Scope) Product(known func() []string) (clusters, namespaces []string, ok bool) {
	if s.All() {
		return nil, nil, true
	}
	if len(s.places) == 1 && s.places[0].Clusters == nil {
		namespaces = s.places[0].Namespaces
		return nil, unique(namespaces), len(exact(namespaces)) == len(namespaces)
	}
	in := map[string]*[]string{}
	for _, p := range s.places {
		if len(exact(p.Namespaces)) != len(p.Namespaces) {
			return nil, nil, false
		}
		names := exact(p.Clusters)
		if p.Clusters == nil || len(names) < len(p.Clusters) {
			for _, name := range known() {
				if covers(p.Clusters, name) {
					names = append(names, name)
				}
			}
		}
		for _, name := range names {
			switch have := in[name]; {
			case have == nil:
				in[name] = new(slices.Clone(p.Namespaces))
			case *have == nil || p.Namespaces == nil:
				*have = nil
			default:
				*have = append(*have, p.Namespaces...)
			}
		}
	}
	clusters = []string{}
	for name, of := range in {
		of := unique(*of)
		if len(clusters) > 0 && (!slices.Equal(of, namespaces) || (of == nil) != (namespaces == nil)) {
			return nil, nil, false
		}
		clusters, namespaces = append(clusters, name), of
	}
	slices.Sort(clusters)
	return clusters, namespaces, true
}

// unique returns names sorted, and each of them once.
func unique(names []string) []string {
	names = slices.Clone(names)
	slices.Sort(names)
	return slices.Compact(names)
}

// SQL returns the condition for rows in s. cluster and namespace are expressions, and
// argument adds an argument to the query and returns what stands for it.
func (s Scope) SQL(cluster, namespace string, argument func(any) string) string {
	places := make([]string, 0, len(s.places))
	for _, p := range s.places {
		places = append(places, "("+inSQL(cluster, p.Clusters, argument)+" AND "+inSQL(namespace, p.Namespaces, argument)+")")
	}
	if len(places) == 0 {
		return "false"
	}
	return "(" + strings.Join(places, " OR ") + ")"
}

var likePattern = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`, anything, `%`)

func inSQL(expression string, names []string, argument func(any) string) string {
	if names == nil {
		return "true"
	}
	var exactly, like []string
	for _, name := range names {
		if strings.Contains(name, anything) {
			like = append(like, likePattern.Replace(name))
		} else {
			exactly = append(exactly, name)
		}
	}
	var either []string
	if exactly != nil {
		either = append(either, expression+" = ANY("+argument(exactly)+"::text[])")
	}
	if like != nil {
		either = append(either, expression+" LIKE ANY("+argument(like)+"::text[])")
	}
	return "(" + expression + " <> '' AND (" + strings.Join(either, " OR ") + "))"
}
