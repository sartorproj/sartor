// Package visible has the names that integrations use for what somebody may see, which
// package access decides.
package visible

import "github.com/sartorproj/sartor/internal/access"

// Scope is some clusters and namespaces. Everything that reads for somebody takes one.
// Always pass the namespace too, or "" for what isn't in one.
type Scope = access.Scope

// Everything is every cluster, and what isn't in one. It is also for what Sartor does
// itself.
func Everything() Scope { return access.Everything() }

// Exactly returns the scope of these clusters. An empty name is nowhere.
func Exactly(clusters []string) Scope { return access.Exactly(clusters) }
