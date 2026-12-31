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

// Package access says which roles there are, what each may do, and in which
// clusters and namespaces.
package access

import (
	"fmt"
	"slices"
)

// Role is a set of things that somebody may do.
type Role string

const (
	// Viewer reads.
	Viewer Role = "viewer"
	// Operator also changes how workloads are sized, writes to Git, and reads logs.
	Operator Role = "operator"
	// Approver reads, also logs, and decides about what waits for an approval.
	Approver Role = "approver"
	// Admin also changes the settings of Sartor.
	Admin Role = "admin"
)

// Roles has every role. Operator and Approver can each do something that the other can't.
var Roles = []Role{Viewer, Operator, Approver, Admin}

// ParseRole returns the role with this name.
func ParseRole(name string) (Role, error) {
	if !slices.Contains(Roles, Role(name)) {
		return "", fmt.Errorf("unknown role %q: use viewer, operator, approver or admin", name)
	}
	return Role(name), nil
}

// Includes tells whether r can do everything that needed can.
func (r Role) Includes(needed Role) bool {
	return r == needed && slices.Contains(Roles, r) || r == Admin && slices.Contains(Roles, needed) ||
		needed == Viewer && slices.Contains(Roles, r)
}

// Capped returns the role that can do only what both r and limit can.
func (r Role) Capped(limit Role) Role {
	switch {
	case r.Includes(limit):
		return limit
	case limit.Includes(r):
		return r
	case slices.Contains(Roles, r) && slices.Contains(Roles, limit):
		return Viewer
	}
	return ""
}
