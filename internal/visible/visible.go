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

// Package visible says which clusters and namespaces somebody may see.
package visible

import "slices"

// Scope is some clusters, or all of them. The zero value is nowhere. Everything that
// reads for somebody takes one.
//
// What isn't in a single cluster is only in the scope of who sees all of them. No scope
// is limited to namespaces yet. Always pass the namespace anyway.
type Scope struct {
	all      bool
	clusters []string
}

// Everything is every cluster, and what isn't in one. It is also for what Sartor does
// itself.
func Everything() Scope { return Scope{all: true} }

// Exactly returns the scope of these clusters. An empty name is nowhere.
func Exactly(clusters []string) Scope {
	return Scope{clusters: slices.DeleteFunc(slices.Clone(clusters), func(name string) bool { return name == "" })}
}

// All tells whether everything is in s.
func (s Scope) All() bool { return s.all }

// Nowhere tells whether there is nothing in s.
func (s Scope) Nowhere() bool { return !s.all && len(s.clusters) == 0 }

// Some tells whether something in the cluster is in s.
func (s Scope) Some(cluster string) bool { return s.all || slices.Contains(s.clusters, cluster) }

// Includes tells whether this is in s: a whole cluster if namespace is empty, and
// everything if both are.
func (s Scope) Includes(cluster, _ string) bool { return s.Some(cluster) }

// SQL returns the condition for rows in s. cluster and namespace are expressions, and
// argument adds an argument to the query and returns what stands for it.
func (s Scope) SQL(cluster, _ string, argument func(any) string) string {
	switch {
	case s.all:
		return "true"
	case s.Nowhere():
		return "false"
	}
	return "(" + cluster + " = ANY(" + argument(s.clusters) + "::text[]))"
}
