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

package alertfix

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/visible"
)

// The errors of Propose that are about the fix.
var (
	// ErrChanged means that the fix isn't the one that was read any more.
	ErrChanged = errors.New("the fix is another one by now: read it again")
	// ErrBusy means that it isn't known yet what became of the fix.
	ErrBusy = errors.New("sartor is still sending the fix to Git: look at the alert again in a minute")
)

// errLowerInGit means that Git has less than when the fix was worked out, so that more would be
// written than people have seen.
var errLowerInGit = errors.New("the values in Git are lower by now")

// lowerInGit says that to people.
const lowerInGit = "Git has lower values than when Sartor worked out the fix"

// errElsewhere means that the server with the agent of the cluster sends the fix.
var errElsewhere = errors.New("another server sends the fix")

// NotPossibleError says why there is nothing to send.
type NotPossibleError struct{ Message string }

func (e *NotPossibleError) Error() string { return e.Message }

// Propose sends the fix of an alert in scope to Git, if it still has this version. Who asks is in
// ctx. The change can still wait for its pull request.
func (f *Fixer) Propose(ctx context.Context, scope visible.Scope, id, version string) (*history.Change, error) {
	a, err := f.read(ctx, id)
	if err != nil {
		return nil, err
	}
	if a == nil || !scope.Includes(a.Cluster, a.Namespace) {
		return nil, pgx.ErrNoRows
	}
	fix, change, err := f.fixOf(ctx, a)
	if err != nil {
		return nil, err
	}
	running := fix.State == Pending && fix.Reason == sending
	switch {
	case fix.State == NotPossible || fix.State == Blocked:
		return nil, &NotPossibleError{fix.Message}
	case fix.Version != version:
		return nil, ErrChanged
	case fix.State == AlreadyOpen && change != nil:
		return change, nil
	case running:
		return f.await(ctx, id, version, nil)
	case fix.State != Ready:
		return nil, ErrChanged
	case a.row.proposal.Unread:
		return nil, errors.Join(&NotPossibleError{engine.UnreadKills}, f.lookNow(ctx, id))
	}

	operation, err := f.Audit.Begin(ctx, audit.Event{
		Action: audit.FixPropose,
		Object: audit.Object{
			Type: audit.TypeWorkload, Cluster: a.Cluster, Namespace: a.Namespace, Group: a.Group, Kind: a.Kind, Name: a.Name,
			Component: a.Component,
		},
		Details: map[string]any{"alert": id, "version": version, "reason": fix.Reason, "before": fix.Before, "after": fix.After},
	})
	if err != nil {
		return nil, err
	}
	// Somebody else can ask for it at the same moment, also another server.
	by := asked{By: actor.From(ctx), At: a.now}
	mine, err := f.claim(ctx, a, version, &by)
	if err != nil {
		operation.End(ctx, err.Error(), nil)
		return nil, err
	}
	if !mine {
		out, err := f.await(ctx, id, version, nil)
		operation.End(ctx, textOf(err), changeDetail(out))
		return out, err
	}
	a.row.proposal.Asked, a.row.proposal.Ended, a.row.proposal.EndedAt = &by, "", nil
	done := make(chan outcome, 1)
	go func() {
		// It goes on when the client doesn't wait any longer.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
		defer cancel()
		written, err := f.send(ctx, id, a.row)
		details, out := map[string]any{}, outcome{err: err}
		if written != nil && written.Change != "" {
			details["change"], out.change = written.Change, written.Change
		}
		if written != nil && written.Wait != nil {
			details["waitingFor"] = written.Wait.Code
		}
		text := textOf(err)
		if errors.Is(err, errElsewhere) {
			text, details["waitingFor"] = "", history.WaitCluster
		}
		operation.End(context.WithoutCancel(ctx), text, details)
		done <- out
	}()
	return f.await(ctx, id, version, done)
}

func textOf(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func changeDetail(c *history.Change) map[string]any {
	if c == nil {
		return nil
	}
	return map[string]any{"change": c.ID}
}

// claim makes sure that only one server sends the fix.
func (f *Fixer) claim(ctx context.Context, a *alert, version string, by *asked) (bool, error) {
	data, err := json.Marshal(by)
	if err != nil {
		return false, err
	}
	n, err := f.DB.Exec(ctx, `UPDATE alert_fixes SET proposal = jsonb_set(proposal - 'ended', '{asked}', $3::jsonb), change_id = ''
		WHERE alert_id = $1 AND version = $2 AND state = ANY ($4) AND proposal->'asked' IS NOT DISTINCT FROM $5::jsonb AND NOT proposal ? 'unread'`,
		a.id, version, string(data), []string{string(Ready), string(AlreadyOpen)}, jsonOf(a.row.proposal.Asked))
	return err == nil && n > 0, err
}

// jsonOf returns the JSON of a, or nil for none.
func jsonOf(a *asked) *string {
	if a == nil {
		return nil
	}
	data, err := json.Marshal(a)
	if err != nil {
		return nil
	}
	return new(string(data))
}

// outcome is what became of a fix that was sent. change is the id of its change, if there is one.
type outcome struct {
	change string
	err    error
}

// await waits until there is a change, or done says what became of the fix.
func (f *Fixer) await(ctx context.Context, id, version string, done <-chan outcome) (*history.Change, error) {
	limit := time.NewTimer(f.wait)
	defer limit.Stop()
	poll := time.NewTicker(300 * time.Millisecond)
	defer poll.Stop()
	last := false
	for {
		select {
		case sent := <-done:
			if errors.Is(sent.err, errElsewhere) {
				done = nil
				continue
			}
			if sent.err != nil {
				return nil, sent.err
			}
			// The alert can be about another workload by now, and then it doesn't lead there.
			if sent.change != "" {
				if c, err := f.change(ctx, sent.change); c != nil || err != nil {
					return c, err
				}
			}
			last = true
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-limit.C:
			last = true
		case <-poll.C:
			if done != nil {
				continue
			}
		}
		a, err := f.read(ctx, id)
		if err != nil {
			return nil, err
		}
		if a == nil || a.row == nil || a.row.version != version {
			return nil, ErrChanged
		}
		if a.row.change != "" {
			if c, err := f.change(ctx, a.row.change); c != nil || err != nil {
				return c, err
			}
		}
		if p := &a.row.proposal; p.Asked.running(a.now) {
			if !last {
				continue
			}
			// Git can be slow, and the change is there before its pull request.
			if c, err := f.proposed(ctx, p); c != nil || err != nil {
				return c, err
			}
			return nil, ErrBusy
		}
		if a.row.change == "" && a.row.proposal.Asked.waits(a.now) && !last {
			continue
		}
		fix, change, err := f.fixOf(ctx, a)
		switch {
		case err != nil:
			return nil, err
		case change != nil:
			return change, nil
		case fix.State == NotPossible || fix.State == Blocked:
			return nil, &NotPossibleError{fix.Message}
		}
		return nil, ErrBusy
	}
}

func (f *Fixer) proposed(ctx context.Context, p *proposal) (*history.Change, error) {
	found, err := f.Fleet.ProposalFor(ctx, *p.For)
	if err != nil || found == nil || found.RequestedBy == nil || found.RequestedBy.ID != p.Asked.By.ID || found.RequestedBy.Kind != p.Asked.By.Kind {
		return nil, err
	}
	return f.change(ctx, found.ID)
}

// writtenIn returns the values that Sartor has written in a change.
func (f *Fixer) writtenIn(ctx context.Context, change string) ([]autoscalingv1alpha1.ContainerResourcesRecord, error) {
	c, err := f.change(ctx, change)
	if err != nil || c == nil {
		return nil, err
	}
	return c.Record.Written, nil
}

// refuse keeps why a fix isn't sent, and returns that.
func (r *row) refuse(why *engine.NotAllowedError) string {
	r.state, r.reason, r.message = Blocked, why.Reason, why.Message
	if why.Reason == engine.ReasonPullRequestCurrent {
		r.state, r.reason, r.message, r.proposal.Higher = NotPossible, alreadyInGit, "The open pull request has about these values already", true
		if more, ok := strings.CutPrefix(why.Message, fleet.NothingToRaise); ok {
			r.message = higherInGit + more // It can say what became of the open pull request.
		}
	}
	r.version, r.proposal.Asked = "", nil
	return r.message
}

// refuseGit notes why Git can't get the fix, and returns it as it is shown.
func (r *row) refuseGit(why string) string {
	r.state, r.reason, r.version, r.proposal.Asked = Blocked, "GitRefused", "", nil
	r.message = "Sartor can't write the change to Git: " + why
	return r.message
}

// higherInGit is why there is nothing to propose.
const higherInGit = fleet.NothingToRaise + ", and they aren't live yet"

// unchanged returns an error when now, which is about to be written, isn't what people have seen in r.
func (r *row) unchanged(now *fleet.Fix, last *autoscalingv1alpha1.AnalysisResult) error {
	p := &r.proposal
	if now.Blocked != nil {
		return nil // The error says so.
	}
	version, err := versionOf(p.Place, now.Raised, targetOf(&now.Request), p.Why, p.Shown)
	if err != nil {
		return err
	}
	if version != r.version || newer(p, last) {
		return fleet.ErrFixChanged
	}
	if len(p.Shown) > 0 && now.GitError != nil {
		return now.GitError // Git can have lower values by now, and then more would be written than was shown.
	}
	if len(p.Shown) > 0 && now.Raising != nil && !covers(p.Shown, onlyIn(p.After, *now.Raising)) {
		return errLowerInGit
	}
	return nil
}

// send writes the fix in r to Git for who asked for it, and keeps what became of it. The
// error says why there is no change.
func (f *Fixer) send(ctx context.Context, id string, r *row) (*fleet.Written, error) {
	p := &r.proposal
	written, err := f.Fleet.WriteFix(ctx, *p.For, p.Basis, p.Live, p.Why, func(ctx context.Context, now *fleet.Fix, last *autoscalingv1alpha1.AnalysisResult) error {
		if about, err := f.about(ctx, id, p.Place); err != nil || !about {
			return cmp.Or(err, fleet.ErrFixChanged)
		}
		return r.unchanged(now, last)
	})
	// What became of it has to be kept, also when there is no time left.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	keep := func(change func(*row)) { err = errors.Join(err, f.settle(ctx, id, r.version, change)) }
	var refused *engine.NotAllowedError
	switch why := asNoRaise(err); {
	case err == nil && written.Result.PR == nil:
		message := higherInGit
		err = &NotPossibleError{message}
		keep(func(r *row) {
			r.state, r.reason, r.message, r.version, r.proposal.Asked = NotPossible, alreadyInGit, message, "", nil
			r.proposal.Higher = true
		})
	case written != nil && written.Result != nil && written.Result.PR != nil:
		if err != nil {
			f.Log.Error(err, "A fix is in Git, but not everything about it was saved", "alert", id)
			err = nil
		}
		var values []autoscalingv1alpha1.ContainerResourcesRecord
		if written.Result.Higher {
			values, err = f.writtenIn(ctx, written.Change)
		}
		keep(func(r *row) {
			r.state, r.change, r.proposal.Asked = AlreadyOpen, written.Change, nil
			r.proposal.Higher, r.proposal.Written = written.Result.Higher, values
		})
	case written != nil && written.Wait != nil && written.Change != "" && decided(written.Wait):
		err = nil
		keep(func(r *row) {
			r.change, r.proposal.Asked = written.Change, nil
			r.proposal.Higher, r.proposal.Written = false, nil
		})
	case written != nil && written.Wait != nil && temporary(written.Wait):
		err = nil
		keep(func(r *row) {
			r.change = written.Change
			if a := r.proposal.Asked; a != nil && a.Until == nil {
				a.Until = new(a.At.Add(retried))
			}
		})
	case errors.Is(err, errLowerInGit):
		err = ErrChanged
		keep(func(r *row) {
			*r = row{state: Pending, message: lowerInGit + ", so it looks into it again",
				proposal: proposal{Generation: r.proposal.Generation, Place: r.proposal.Place, Ended: lowerInGit}}
		})
	case errors.Is(err, fleet.ErrFixChanged) || why != nil:
		// The next one is worked out from what is there now.
		err = ErrChanged
		keep(func(r *row) {
			*r = row{state: Pending, message: "The workload or its settings have changed, so Sartor looks into it again",
				proposal: proposal{Generation: r.proposal.Generation, Place: r.proposal.Place}}
		})
	case errors.Is(err, agents.ErrNotConnected):
		err = f.withoutAgent(ctx, id, r, err)
	case errors.As(err, &refused) && refused.Reason == engine.ReasonSignalsUnavailable:
		// The fix is still the right one once they can be read. One that waits for Git goes on waiting.
		err = &NotPossibleError{refused.Message}
		if p.Asked == nil || p.Asked.Until == nil {
			keep(func(r *row) { r.proposal.Asked, r.proposal.Unread = nil, true })
			err = errors.Join(err, f.lookNow(ctx, id))
		}
	case errors.As(err, &refused):
		err = &NotPossibleError{(&row{}).refuse(refused)}
		keep(func(r *row) { r.refuse(refused) })
	case written != nil && written.Wait != nil:
		err = &NotPossibleError{(&row{}).refuseGit(written.Wait.Message)}
		keep(func(r *row) { r.refuseGit(written.Wait.Message) })
	default:
		keep(func(r *row) { r.proposal.Asked = nil })
	}
	return written, err
}

// about tells whether an alert is still about the workload of a fix.
func (f *Fixer) about(ctx context.Context, id, place string) (still bool, err error) {
	err = f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&still) }, "SELECT "+placeSQL+" = $2 FROM alerts a WHERE a.id = $1", id, place)
	return still, err
}

// withoutAgent keeps what a fix does whose agent isn't connected to this server, because of err.
func (f *Fixer) withoutAgent(ctx context.Context, id string, r *row, err error) error {
	switch {
	case f.connected(ctx, r.proposal.For.Home):
		if err := f.settle(ctx, id, r.version, func(r *row) {
			if a := r.proposal.Asked; a != nil {
				a.Until = new(a.At.Add(retried))
			}
		}); err != nil {
			return err
		}
		return cmp.Or(f.lookNow(ctx, id), errElsewhere)
	case r.proposal.Asked.waits(time.Now()):
		return err
	}
	return errors.Join(err, f.settle(ctx, id, r.version, func(r *row) { r.proposal.Asked = nil }))
}

// lookNow lets a server work the fix of an alert out again now.
func (f *Fixer) lookNow(ctx context.Context, id string) error {
	_, err := f.DB.Exec(ctx, "UPDATE jobs SET run_at = now() WHERE kind = $1 AND key = $2", jobKind, id)
	return err
}

// connected tells whether the agent of a cluster is connected to any server.
func (f *Fixer) connected(ctx context.Context, cluster string) bool {
	places, err := f.Fleet.Clusters.Places(ctx)
	return err == nil && slices.ContainsFunc(places, func(p clusters.Place) bool { return p.Name == cluster && p.Connected })
}

// newer tells whether an analysis after that of the fix wants still more. Their times are
// in seconds, so one of the same second counts.
func newer(p *proposal, last *autoscalingv1alpha1.AnalysisResult) bool {
	if last == nil || last.Timestamp.Before(&p.Basis.Analysis.Timestamp) {
		return false
	}
	for _, s := range p.For.Short {
		was, now := recommended(p.Basis.Analysis, s.Container), recommended(last, s.Container)
		if was == nil || now == nil || was.Limits == nil || now.Limits == nil {
			continue
		}
		if a, b := was.Limits.Memory, now.Limits.Memory; s.Memory && a != nil && b != nil && b.AsApproximateFloat64() > a.AsApproximateFloat64()*1.05 {
			return true
		}
		if a, b := was.Limits.CPU, now.Limits.CPU; s.CPU && a != nil && b != nil && b.AsApproximateFloat64() > a.AsApproximateFloat64()*1.05 {
			return true
		}
	}
	return false
}

// settle changes the row of an alert that still has this version. When it can't be sent
// any more, it is worked out again now.
func (f *Fixer) settle(ctx context.Context, id, version string, change func(*row)) error {
	return f.DB.InTx(ctx, func(tx pgx.Tx) error {
		// A move of the alert locks its job first too.
		if _, err := tx.Exec(ctx, "SELECT FROM jobs WHERE kind = $1 AND key = $2 FOR UPDATE", jobKind, id); err != nil {
			return err
		}
		r := &row{}
		var data []byte
		err := tx.QueryRow(ctx, "SELECT version, state, reason, message, change_id, proposal FROM alert_fixes WHERE alert_id = $1 AND version = $2 FOR UPDATE", id, version).
			Scan(&r.version, &r.state, &r.reason, &r.message, &r.change, &data)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err == nil {
			err = json.Unmarshal(data, &r.proposal)
		}
		if err != nil {
			return fmt.Errorf("the fix of %s: %w", id, err)
		}
		change(r)
		if data, err = json.Marshal(r.proposal); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE alert_fixes SET version = $2, state = $3, reason = $4, message = $5, change_id = $6, proposal = $7::jsonb WHERE alert_id = $1",
			id, r.version, string(r.state), r.reason, r.message, r.change, string(data)); err != nil {
			return err
		}
		if r.state == Pending || r.proposal.Asked != nil {
			delay := time.Duration(0)
			if r.proposal.Asked != nil {
				delay = time.Minute // Whatever was away hardly is back already.
			}
			_, err = tx.Exec(ctx, "UPDATE jobs SET run_at = now() + $3::interval WHERE kind = $1 AND key = $2", jobKind, id, delay)
		}
		return err
	})
}
