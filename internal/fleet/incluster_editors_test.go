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

package fleet

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/policies"
)

// ci is a key that nobody knows the person of.
var ci = actor.Actor{Kind: actor.APIKey, Name: "ci"}

var apiWorkload = policies.Workload{Cluster: "east", Namespace: appNamespace, Group: groupApps, Kind: "Deployment", Name: "api"}

// save saves a policy as somebody who has read it before.
func (a *applying) save(who actor.Actor, name, body string) policies.Policy {
	a.t.Helper()
	store := policies.NewStore(a.db)
	var c policies.Content
	require.NoError(a.t, json.Unmarshal([]byte(body), &c), body)
	var condition policies.Condition
	if old, err := store.Get(a.t.Context(), access.Everything(), name); !errors.Is(err, policies.ErrNotFound) {
		require.NoError(a.t, err)
		condition.Revision = &old.Revision.Number
	}
	p, _, err := store.Put(actor.Into(a.t.Context(), who), access.Everything(), name, condition, c)
	require.NoError(a.t, err)
	return p
}

func (a *applying) remove(who actor.Actor, name string) {
	a.t.Helper()
	require.NoError(a.t, policies.NewStore(a.db).Delete(actor.Into(a.t.Context(), who), access.Everything(), name, nil))
}

// saveOverride saves the same override each time.
func (a *applying) saveOverride(who actor.Actor) policies.Override {
	a.t.Helper()
	store := policies.NewStore(a.db)
	var c policies.OverrideContent
	require.NoError(a.t, json.Unmarshal([]byte(`{"settings": {"minChangePercent": 1}}`), &c))
	var condition policies.Condition
	if old, err := store.Override(a.t.Context(), apiWorkload); !errors.Is(err, policies.ErrOverrideNotFound) {
		require.NoError(a.t, err)
		condition.Revision = &old.Revision.Number
	}
	o, _, err := store.PutOverride(actor.Into(a.t.Context(), who), apiWorkload, condition, c)
	require.NoError(a.t, err)
	return o
}

func (a *applying) removeOverride(who actor.Actor) {
	a.t.Helper()
	require.NoError(a.t, policies.NewStore(a.db).DeleteOverride(actor.Into(a.t.Context(), who), apiWorkload, nil))
}

const (
	agentOnly   = `{"priority": 5, "settings": {"applyWith": "agent"}}`
	capped      = `{"priority": 6, "guardrails": {"maxChangePercent": 90}}`
	cappedOff   = `{"priority": 6, "enabled": false, "guardrails": {"maxChangePercent": 90}}`
	cappedThere = `{"priority": 6, "scope": {"include": [{"namespaces": ["other"]}]}, "guardrails": {"maxChangePercent": 90}}`
	cappedMore  = `{"priority": 6, "guardrails": {"maxChangePercent": 80}}`
	overridden  = `{"settings": {"minChangePercent": 1}}`
)

// TestInCluster_EditorUnknown has policies and overrides that somebody changes with a key. The workload
// is blocked until a person answers for it, who then can't approve what comes of it.
func TestInCluster_EditorUnknown(t *testing.T) {
	carl := person("usr_carl")
	for name, tt := range map[string]struct {
		key    func(*applying)
		says   string
		person func(*applying)
	}{
		"a policy, saved as it is": {
			func(a *applying) { a.save(ci, "limits", capped) }, "the policy limits (saved on ",
			func(a *applying) { a.save(person(ann), "limits", capped) },
		},
		"a policy, changed": {
			func(a *applying) { a.save(ci, "limits", capped) }, "the policy limits (saved on ",
			func(a *applying) { a.save(person(ann), "limits", cappedMore) },
		},
		"a policy, taken out of its scope": {
			func(a *applying) { a.save(ci, "limits", capped) }, "the policy limits (saved on ",
			func(a *applying) { a.save(person(ann), "limits", cappedThere) },
		},
		"a policy, removed": {
			func(a *applying) { a.save(ci, "limits", capped) }, "the policy limits (saved on ",
			func(a *applying) { a.remove(person(ann), "limits") },
		},
		"turned off, saved as it is": {
			func(a *applying) { a.save(carl, "limits", capped); a.save(ci, "limits", cappedOff) }, "the policy limits (saved on ",
			func(a *applying) { a.save(person(ann), "limits", cappedOff) },
		},
		"turned off, removed": {
			func(a *applying) { a.save(carl, "limits", capped); a.save(ci, "limits", cappedOff) }, "the policy limits (saved on ",
			func(a *applying) { a.remove(person(ann), "limits") },
		},
		"turned off, and changed with a key after that": {
			func(a *applying) { a.save(carl, "limits", capped); a.save(ci, "limits", cappedOff) }, "the policy limits (saved on ",
			func(a *applying) { a.save(person(ann), "limits", cappedOff); a.save(ci, "limits", cappedThere) },
		},
		"out of scope, saved as it is": {
			func(a *applying) { a.save(carl, "limits", capped); a.save(ci, "limits", cappedThere) }, "the policy limits (saved on ",
			func(a *applying) { a.save(person(ann), "limits", cappedThere) },
		},
		"out of scope, removed": {
			func(a *applying) { a.save(carl, "limits", capped); a.save(ci, "limits", cappedThere) }, "the policy limits (saved on ",
			func(a *applying) { a.remove(person(ann), "limits") },
		},
		"removed, made again": {
			func(a *applying) { a.save(carl, "limits", capped); a.remove(ci, "limits") }, "the policy limits (removed on ",
			func(a *applying) { a.save(person(ann), "limits", capped) },
		},
		"removed, made again and removed": {
			func(a *applying) { a.save(carl, "limits", capped); a.remove(ci, "limits") }, "the policy limits (removed on ",
			func(a *applying) { a.save(person(ann), "limits", capped); a.remove(person(ann), "limits") },
		},
		"an override, saved as it is": {
			func(a *applying) { a.saveOverride(ci) }, "the override of the workload (saved on ",
			func(a *applying) { a.saveOverride(person(ann)) },
		},
		"an override, removed": {
			func(a *applying) { a.saveOverride(ci) }, "the override of the workload (saved on ",
			func(a *applying) { a.removeOverride(person(ann)) },
		},
		"an override, removed with a key": {
			func(a *applying) { a.saveOverride(carl); a.removeOverride(ci) }, "the override of the workload (removed on ",
			func(a *applying) { a.saveOverride(person(ann)); a.removeOverride(person(ann)) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newApplying(t, "")
			a.save(person("usr_dora"), "agent", agentOnly)
			tt.key(a)
			c := readyCondition(t, a.analyzeNow())
			assert.Equal(t, engine.ReasonRequesterUnknown, c.Reason, c.Message)
			assert.Contains(t, c.Message, tt.says)
			assert.Zero(t, a.count("approvals"))

			tt.person(a)
			a.analyzeNow()
			r := a.request()
			assert.False(t, r.Unknown)
			assert.True(t, r.Include(ann), "%+v", r.Requesters)
			require.ErrorIs(t, a.decide(ann, r, true), approval.ErrOwn)
			require.NoError(t, a.decide(bob, r, true))
			a.apply()
			assert.Len(t, a.sent(), 1)
		})
	}
}

// TestInCluster_EditorStaysKnown saves with a key what a person has saved.
func TestInCluster_EditorStaysKnown(t *testing.T) {
	a := newApplying(t, "")
	a.save(person(ann), "agent", agentOnly)
	before, override := a.save(person(ann), "limits", capped), a.saveOverride(person(ann))
	updates := func() int {
		return len(a.texts("SELECT action FROM audit_events WHERE action IN ('policy.update', 'override.update')"))
	}
	assert.Equal(t, before, a.save(ci, "limits", capped))
	assert.Equal(t, override, a.saveOverride(ci))
	assert.Equal(t, before, a.save(person(bob), "limits", capped), "ann answers for it already")
	assert.Zero(t, updates())
	a.analyzeNow()
	assert.False(t, a.request().Unknown)

	// With other content, nobody answers for it any more.
	a.save(ci, "limits", cappedMore)
	assert.Equal(t, engine.ReasonRequesterUnknown, readyCondition(t, a.analyzeNow()).Reason)
	after := a.save(person(ann), "limits", cappedMore)
	assert.Equal(t, ann, after.Revision.UpdatedBy.ID)
	assert.Greater(t, after.Revision.Number, before.Revision.Number)
	assert.Equal(t, 2, updates())
}

// TestInCluster_EditorsUnknown names all that somebody has to save again.
func TestInCluster_EditorsUnknown(t *testing.T) {
	a := newApplying(t, "")
	a.save(ci, "agent", agentOnly)
	a.save(ci, "limits", capped)
	a.save(ci, "gone", `{"priority": 7, "settings": {"minChangePercent": 3}}`)
	a.remove(ci, "gone")
	a.save(ci, "elsewhere", `{"priority": 8, "scope": {"include": [{"namespaces": ["other"]}]}, "settings": {"minChangePercent": 3}}`)
	a.save(ci, "approvals", `{"priority": 9, "guardrails": {"approval": {"required": true}}}`)
	a.saveOverride(ci)
	reason := func() string {
		c := readyCondition(t, a.analyzeNow())
		if c.Reason != engine.ReasonRequesterUnknown {
			return ""
		}
		return c.Message
	}
	assert.Regexp(t, `applied: Nobody knows who last changed the override of the workload \(saved on [0-9-]+\), the policy agent \(saved on [0-9-]+\), `+
		`the policy gone \(removed on [0-9-]+\) and the policy limits \(saved on [0-9-]+\), because`, reason())
	a.saveOverride(person(ann))
	a.save(person(ann), "agent", agentOnly)
	assert.Regexp(t, `changed the policy gone \(removed on [0-9-]+\) and the policy limits \(saved on [0-9-]+\), because`, reason())
	a.save(person(ann), "limits", capped)
	assert.Contains(t, reason(), "changed the policy gone (removed on ")
	a.save(person(ann), "gone", `{"priority": 7, "enabled": false}`)
	assert.Empty(t, reason())
	a.remove(person(ann), "gone")
	assert.Empty(t, reason())
	assert.False(t, a.request().Unknown)
}
