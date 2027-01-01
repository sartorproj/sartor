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
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
)

// Used names a policy, or an override without a name, with the revision that was used.
type Used struct {
	Name     string `json:"name,omitempty"`
	Revision int64  `json:"revision"`
	// Approval is true for a policy that requires an approval.
	Approval bool `json:"approval,omitempty"`
	// Automatic is true for the policy that lets the agent apply changes without one.
	Automatic bool        `json:"automatic,omitempty"`
	UpdatedAt time.Time   `json:"updatedAt"`
	UpdatedBy actor.Actor `json:"updatedBy"`
}

// Rules are the policies that apply to a workload, the highest priority first, and its override.
type Rules struct {
	Policies []Used `json:"policies"`
	Override *Used  `json:"override,omitempty"`
}

// Equal tells whether both are the same revisions of the same policies and override.
func (r Rules) Equal(o Rules) bool {
	same := func(a, b Used) bool { return a.Name == b.Name && a.Revision == b.Revision }
	return slices.EqualFunc(r.Policies, o.Policies, same) &&
		(r.Override == nil) == (o.Override == nil) && (r.Override == nil || same(*r.Override, *o.Override))
}

// RulesOf returns those of matching, which come from Matching, and o, which can be nil.
func RulesOf(matching []Policy, o *Override) Rules {
	used := func(name string, r Revision) Used {
		return Used{Name: name, Revision: r.Number, UpdatedAt: r.UpdatedAt.UTC(), UpdatedBy: r.UpdatedBy}
	}
	rules, by := Rules{Policies: make([]Used, 0, len(matching))}, automaticBy(matching, o)
	for i := range matching {
		u := used(matching[i].Name, matching[i].Revision)
		u.Approval, u.Automatic = matching[i].approval() != nil, by != "" && u.Name == by
		rules.Policies = append(rules.Policies, u)
	}
	if o != nil {
		rules.Override = new(used("", o.Revision))
	}
	return rules
}

// approval returns what p says about approvals if it requires one, or nil.
func (p *Policy) approval() *ApprovalRule {
	if a := p.guardrails().Approval; a != nil && a.Required {
		return a
	}
	return nil
}

// Approval is how the approval has to be that the policies of a workload require together.
type Approval struct {
	AllowSelf bool
	ValidFor  time.Duration
	// Automatic is true when Sartor itself approves what it recommends for the agent. Somebody has
	// to approve what a person asks for, which can be without the safeguards of an analysis.
	Automatic bool
}

// ApprovalFor returns the strictest of what matching requires, or nil when none requires an
// approval. Nothing but a policy can require one or do without it. agent is true for what the
// agent applies, which always requires one. o can be nil.
func ApprovalFor(matching []Policy, o *Override, agent bool) *Approval {
	var out *Approval
	for i := range matching {
		a := matching[i].approval()
		if a == nil {
			continue
		}
		validFor, err := ParseDuration(DefaultApprovalTime)
		if a.ExpiresAfter != "" {
			validFor, err = ParseDuration(a.ExpiresAfter)
		}
		if err != nil {
			validFor = time.Hour // It was checked before it was saved.
		}
		if out == nil {
			out = &Approval{AllowSelf: a.AllowSelf, ValidFor: validFor}
			continue
		}
		out.AllowSelf, out.ValidFor = out.AllowSelf && a.AllowSelf, min(out.ValidFor, validFor)
	}
	if !agent {
		return out
	}
	if out == nil {
		out = &Approval{ValidFor: maxAgentApproval, Automatic: automaticBy(matching, o) != ""}
	}
	out.ValidFor = min(out.ValidFor, maxAgentApproval)
	return out
}

// automaticBy returns the policy whose settings let the agent apply the changes of a workload
// automatically, or "".
func automaticBy(matching []Policy, o *Override) string {
	in := Input{Override: o}
	for _, l := range in.layers(matching) {
		if v := applyAutomatically(&l.settings); v != nil {
			if *v {
				return l.source.Name
			}
			break
		}
	}
	return ""
}

// Locked returns what applies to w. Nobody can change policies or overrides until tx ends.
func Locked(ctx context.Context, tx pgx.Tx, w Workload) (matching []Policy, o *Override, err error) {
	if _, err := tx.Exec(ctx, "LOCK TABLE policies, workload_overrides IN SHARE MODE"); err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query(ctx, "SELECT "+policyColumns+" FROM policies ORDER BY priority DESC")
	if err != nil {
		return nil, nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (p Policy, err error) {
		err = row.Scan(p.fields()...)
		return p, err
	})
	if err != nil {
		return nil, nil, err
	}
	found, err := getOverride(ctx, tx, w)
	switch {
	case err == nil:
		o = &found
	case !errors.Is(err, ErrOverrideNotFound):
		return nil, nil, err
	}
	return Matching(all, w), o, nil
}
