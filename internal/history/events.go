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

package history

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// savedRecord is what the table changes has of a change.
type savedRecord struct {
	autoscalingv1alpha1.ChangeRecord
	// Ignored is that of Change. The status that has it can be missing for a while,
	// for example until a server takes over from a controller.
	Ignored bool `json:"ignored,omitempty"`
}

// formerIDs is a field of the saved record that only Finish writes: the ids of the changes that
// were proposed on their own, and whose values then went into the pull request of this one.
const formerIDs = "formerIds"

// saveChange saves c, and records what happened to it since it was saved last.
func saveChange(ctx context.Context, tx pgx.Tx, c Change, workload int64) error {
	encoded, err := json.Marshal(savedRecord{c.Record, c.Ignored})
	if err != nil {
		return err
	}
	var by *string
	if c.RequestedBy != nil {
		encoded, err := json.Marshal(c.RequestedBy)
		if err != nil {
			return err
		}
		by = new(string(encoded))
	}
	var before *autoscalingv1alpha1.ChangeRecord
	var requestedBy []byte
	// The first part still sees the row as it was.
	err = tx.QueryRow(ctx, `
		WITH before AS (SELECT record FROM changes WHERE id = $1), saved AS (
			INSERT INTO changes AS old (id, workload_id, tailoring_cluster, tailoring_namespace, tailoring_name, state, created_at, record, requested_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9::jsonb)
			ON CONFLICT (id) DO UPDATE SET requested_by = COALESCE(old.requested_by, excluded.requested_by), workload_id = excluded.workload_id,
				tailoring_cluster = excluded.tailoring_cluster, tailoring_namespace = excluded.tailoring_namespace, tailoring_name = excluded.tailoring_name, state = excluded.state,
				created_at = excluded.created_at,
				record = excluded.record || jsonb_strip_nulls(jsonb_build_object('`+formerIDs+`', old.record->'`+formerIDs+`'))
			WHERE (old.workload_id, old.record - '`+formerIDs+`', old.tailoring_namespace, old.tailoring_name)
				IS DISTINCT FROM (excluded.workload_id, excluded.record, excluded.tailoring_namespace, excluded.tailoring_name)
			RETURNING id, requested_by
		)
		SELECT before.record, saved.requested_by FROM saved LEFT JOIN before ON true`,
		c.ID, workload, c.TailoringCluster, c.Tailoring.Namespace, c.Tailoring.Name, c.Record.State, c.Record.CreatedAt.Time, string(encoded), by).Scan(&before, &requestedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // Nothing has changed.
	}
	if err != nil {
		return err
	}
	c.RequestedBy = nil
	if requestedBy != nil {
		if err := json.Unmarshal(requestedBy, &c.RequestedBy); err != nil {
			return err
		}
	}
	if before == nil {
		// Those from before there was an audit log are not news, and neither
		// are those that are removed again for their age.
		var news bool
		err := tx.QueryRow(ctx, "SELECT $1 >= started_at AND $1 > now() - $2::interval FROM audit_log",
			c.Record.CreatedAt.Time, Retention).Scan(&news)
		if err != nil || !news {
			return err
		}
	}
	for _, e := range changeEvents(before, c) {
		if err := audit.Record(ctx, tx, e); err != nil {
			return err
		}
	}
	return nil
}

// Object is c for an audit event.
func (c *Change) Object() audit.Object {
	w := c.Workload
	return audit.Object{
		Type: audit.TypeChange, ID: c.ID, Cluster: w.Cluster, Namespace: w.Namespace, Group: w.Group, Kind: w.Kind, Name: w.Name, Component: w.Component,
	}
}

// tailoringDetail names the Tailoring of c for its events, or is nil without one.
func (c *Change) tailoringDetail() map[string]string {
	if c.Tailoring.Name == "" {
		return nil
	}
	return map[string]string{"cluster": c.TailoringCluster, "namespace": c.Tailoring.Namespace, "name": c.Tailoring.Name}
}

// changeEvents returns what happened between before, which is nil for a new
// change, and c.
func changeEvents(before *autoscalingv1alpha1.ChangeRecord, c Change) (events []audit.Event) {
	r := c.Record
	if r.Applied != nil {
		return appliedEvents(before, c)
	}
	details := map[string]any{"number": r.PRNumber}
	if tailoring := c.tailoringDetail(); tailoring != nil {
		details["tailoring"] = tailoring
	}
	for name, value := range map[string]string{"provider": r.Provider, "url": r.PRUrl, "mergeCommit": r.MergeCommitSHA} {
		if value != "" {
			details[name] = value
		}
	}
	add := func(action audit.Action, at *metav1.Time, more map[string]any) {
		if c.left && (at == nil || at.IsZero()) {
			return // Nobody knows when that was, and it isn't now.
		}
		by := actor.Actor{Kind: actor.System, Name: "sartor"}
		switch {
		case c.RequestedBy == nil:
			by.Origin = actor.OriginController
		case action == audit.ChangeOpened:
			by = *c.RequestedBy
		}
		e := audit.Event{
			Actor: by, Action: action,
			Object:  c.Object(),
			Details: map[string]any{},
		}
		if action == audit.ChangeOpened && !c.left {
			e.OperationID = c.ID // as that of change.opening
		}
		if at != nil && !at.IsZero() {
			e.Time = at.Time
			// The same event isn't recorded again after the change itself was
			// removed, or lost with a backup.
			e.ID = eventID(c.ID, string(action), at.UTC().Format(time.RFC3339))
		}
		for _, some := range []map[string]any{details, more} {
			for name, value := range some {
				e.Details[name] = value
			}
		}
		events = append(events, e)
	}

	state, phase := string(provider.StateOpen), autoscalingv1alpha1.VerificationPhase("")
	if before == nil {
		details := map[string]any{"before": r.Before, "written": r.Written}
		if r.Autoscaling != nil {
			details["autoscaling"] = r.Autoscaling
		}
		if r.Trigger != nil {
			details["trigger"] = r.Trigger
		}
		add(audit.ChangeOpened, &r.CreatedAt, details)
	} else {
		state = before.State
		if before.Verification != nil {
			phase = before.Verification.Phase
		}
	}
	if r.State != state {
		switch r.State {
		case provider.StateMerged:
			add(audit.ChangeMerged, r.MergedAt, nil)
		case provider.StateClosed:
			add(audit.ChangeClosed, nil, nil)
		case provider.StateOpen:
			add(audit.ChangeReopened, nil, nil)
		}
	}
	if v := r.Verification; v != nil && v.Phase != phase {
		if action := verified[v.Phase]; action != "" {
			add(action, v.CheckedAt, messageOf(v))
		}
	}
	return events
}

var verified = map[autoscalingv1alpha1.VerificationPhase]audit.Action{
	autoscalingv1alpha1.VerificationVerified:     audit.ChangeVerified,
	autoscalingv1alpha1.VerificationRegressed:    audit.ChangeRegressed,
	autoscalingv1alpha1.VerificationInconclusive: audit.ChangeInconclusive,
}

// appliedEvents is changeEvents for a change that an agent applies.
func appliedEvents(before *autoscalingv1alpha1.ChangeRecord, c Change) (events []audit.Event) {
	r, a := c.Record, c.Record.Applied
	add := func(action audit.Action, at *metav1.Time, details map[string]any) {
		e := audit.Event{Actor: actor.Actor{Kind: actor.System, Name: "sartor"}, Action: action, Object: c.Object(), Details: map[string]any{"applyWith": "agent"}}
		if tailoring := c.tailoringDetail(); tailoring != nil {
			e.Details["tailoring"] = tailoring
		}
		maps.Copy(e.Details, details)
		if !at.IsZero() {
			e.Time, e.ID = at.Time, eventID(c.ID, string(action), at.UTC().Format(time.RFC3339))
		}
		if before == nil {
			e.OperationID = c.ID // as that of change.applying
			if c.RequestedBy != nil {
				e.Actor = *c.RequestedBy
			}
		}
		events = append(events, e)
	}
	why := map[string]any{"reason": a.Reason, "message": a.Message}
	if before == nil {
		if a.Phase == autoscalingv1alpha1.AppliedFailed && r.State == provider.StateClosed && r.MergedAt == nil {
			add(audit.ChangeFailed, a.Since, why)
			events[0].Result = audit.Failed
			return events
		}
		add(audit.ChangeAccepted, &r.CreatedAt, map[string]any{"before": r.Before, "written": r.Written})
		before = &autoscalingv1alpha1.ChangeRecord{State: provider.StateOpen, Applied: &autoscalingv1alpha1.ChangeApplied{}}
	}
	if r.MergedAt != nil && before.MergedAt == nil {
		add(audit.ChangeApplied, r.MergedAt, nil)
	}
	// When it goes on after it was replaced, some pods can still have what they had before it.
	if r.RolledOutAt != nil && before.RolledOutAt == nil && before.State != provider.StateClosed {
		add(audit.ChangeRolledOut, r.RolledOutAt, nil)
	}
	was := autoscalingv1alpha1.AppliedPhase("")
	if before.Applied != nil {
		was = before.Applied.Phase
	}
	if a.Phase != was {
		switch a.Phase {
		case autoscalingv1alpha1.AppliedFailed:
			add(audit.ChangeFailed, a.Since, why)
		case autoscalingv1alpha1.AppliedUndone:
			add(audit.ChangeUndone, a.Since, why)
		case autoscalingv1alpha1.AppliedSuperseded:
			add(audit.ChangeSuperseded, a.Since, why)
		}
	}
	// What ends with the change itself isn't news.
	if v := r.Verification; v != nil && r.State == provider.StateMerged && (before.Verification == nil || v.Phase != before.Verification.Phase) {
		if action := verified[v.Phase]; action != "" {
			add(action, v.CheckedAt, messageOf(v))
		}
	}
	return events
}

func eventID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return "evt_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:16]))
}

func messageOf(v *autoscalingv1alpha1.ChangeVerification) map[string]any {
	return map[string]any{"message": v.Message}
}
