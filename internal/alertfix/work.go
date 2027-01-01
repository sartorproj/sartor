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
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/savings"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	jobKind = alerts.FixJob

	lookEvery = 5 * time.Second
	// workEvery is how often a fix is brought up to date, and soon how soon it is tried
	// again after something was away.
	workEvery = 30 * time.Minute
	soon      = 2 * time.Minute

	workers    = 4
	perCluster = 2
)

// Run finds the alerts that need a fix until ctx ends. Every server does.
func (f *Fixer) Run(ctx context.Context) {
	failing := false
	for {
		err := f.look(ctx)
		if err != nil && ctx.Err() == nil && !failing {
			f.Log.Error(err, "Could not look for alerts to fix, trying again")
		}
		failing = err != nil
		select {
		case <-ctx.Done():
			return
		case <-time.After(lookEvery):
		}
	}
}

// look makes a job for every alert with new evidence, or whose fix nobody can approve any more.
func (f *Fixer) look(ctx context.Context) error {
	_, err := f.DB.Exec(ctx, `INSERT INTO jobs (kind, key, cluster_id, version)
		SELECT $1, a.id, a.cluster_id, md5(concat_ws('|', a.generation, `+placeSQL+`, max(e.collected_at), (
				SELECT max(p.ended_at) FROM alert_fixes x JOIN approvals p ON p.change_id = x.change_id WHERE x.alert_id = a.id AND p.state IN ('ended', 'expired'))))
		FROM alerts a JOIN alert_watches w ON w.alert_id = a.id AND w.generation = a.generation
			JOIN alert_evidence e ON e.alert_id = a.id AND e.generation = a.generation
		WHERE a.cluster_id IS NOT NULL AND a.name <> '' AND (a.ended_at IS NULL OR a.ended_at > now() - $2::interval)
		GROUP BY a.id ORDER BY a.id COLLATE "C"
		ON CONFLICT (kind, key) DO UPDATE SET cluster_id = excluded.cluster_id, version = excluded.version, run_at = now(), failures = 0
		WHERE jobs.version <> excluded.version OR jobs.cluster_id IS DISTINCT FROM excluded.cluster_id`, jobKind, recent)
	return err
}

// Pool returns the jobs that work out fixes, one for each alert.
func (f *Fixer) Pool() jobs.Pool {
	return jobs.Pool{
		Kind:    jobs.Kind{Name: jobKind, Every: workEvery, Timeout: 5 * time.Minute, Run: f.work},
		Workers: workers, PerCluster: perCluster, Clusters: f.reachable,
	}
}

// reachable returns the clusters with waiting jobs whose metrics this server can ask for, and
// whose agent is connected here if it is anywhere: nothing is written to Git without it.
func (f *Fixer) reachable(ctx context.Context) ([]int64, error) {
	var ids []int64
	err := f.DB.Query(ctx, func(rows pgx.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, "SELECT DISTINCT cluster_id FROM jobs WHERE kind = $1 AND run_at <= now() AND cluster_id IS NOT NULL", jobKind)
	if err != nil || len(ids) == 0 {
		return ids, err
	}
	places, err := f.Fleet.Clusters.Places(ctx)
	if err != nil {
		return nil, err
	}
	here := f.Fleet.Agents.Connected(agentlink.CapabilitySnapshot)
	for _, p := range places {
		if p.Connected && !slices.Contains(here, p.Name) {
			ids = slices.DeleteFunc(ids, func(id int64) bool { return id == p.ID })
		}
	}
	return ids, nil
}

func (f *Fixer) work(ctx context.Context, lease *jobs.Lease) error {
	a, err := f.read(ctx, lease.Key)
	if err != nil {
		return err
	}
	if a == nil || a.Name == "" {
		return f.forget(ctx, lease.Key)
	}
	if a.row != nil {
		if again, err := f.goOn(ctx, a); err != nil || again > 0 {
			lease.RunAgainIn(cmp.Or(again, soon))
			return err
		}
		if a, err = f.read(ctx, lease.Key); err != nil || a == nil {
			return err
		}
	}
	if a.over() {
		return f.forget(ctx, a.id)
	}
	open, decision, ended := false, false, ""
	var c *history.Change
	if a.row != nil {
		if a.row.change != "" {
			if c, err = f.change(ctx, a.row.change); err != nil {
				return err
			}
		}
		if ended, err = f.ended(ctx, a.row, c); err != nil {
			return err
		}
		// That Sartor closed a pull request also matters when the alert fires again, but not forever.
		at := a.row.proposal.EndedAt
		if !a.current() && (!strings.HasPrefix(ended, closedEarlier) || a.row.change == "" && (at == nil || a.now.Sub(*at) >= recent)) {
			ended = ""
		}
	}
	if a.current() && a.row.change != "" {
		if c != nil && a.row.goesOn(c, ended != "") {
			return nil
		}
		open = c != nil && c.Phase() == history.Opened && a.row.proposal.in(&c.Record)
		decision = c != nil && (&Fix{}).follow(c, a.row, false) && slices.Contains([]history.Phase{history.Rejected, history.Withdrawn}, c.Phase())
	}
	if fix, _, err := f.earlier(ctx, a); err != nil {
		return err
	} else if fix != nil {
		open = true
	}
	next, err := f.workOut(ctx, a, open, decision, ended)
	if next > 0 {
		lease.RunAgainIn(next)
	}
	return err
}

// goesOn tells whether what comes of the fix is read from its change c, and nothing has to be worked
// out: it isn't written yet, or it was merged. over is whether its request has ended.
func (r *row) goesOn(c *history.Change, over bool) bool {
	if c.Record.MergedAt != nil && r.proposal.in(&c.Record) || c.Phase() == history.Ignored {
		return true
	}
	return !over && c.Phase() == history.Proposed && (r.proposal.Asked != nil || carries(&c.Record, r.proposal.After))
}

func (f *Fixer) forget(ctx context.Context, id string) error {
	_, err := f.DB.Exec(ctx, "DELETE FROM jobs WHERE kind = $1 AND key = $2", jobKind, id)
	return err
}

// workOut works out the fix of an alert and keeps it. It returns when to try again if not
// everything could be read. open is whether its pull request is, as far as Sartor knows, or
// whether that of the last start still waits or is open, and ended what became of an earlier fix.
func (f *Fixer) workOut(ctx context.Context, a *alert, open, decision bool, ended string) (time.Duration, error) {
	e, found, err := f.Evidence(ctx, visible.Everything(), a.id)
	if err != nil || !found {
		return 0, err
	}
	if e.Generation != a.generation || slices.Contains([]troubleshoot.Status{e.Changes.Status, e.Usage.Status, e.Sizing.Status, e.Sartor.Status}, troubleshoot.Pending) {
		return lookEvery, nil
	}
	r, unavailable, err := f.compute(ctx, a, e)
	if why := asNoRaise(err); why != nil {
		if kept, err := f.keepsEarlier(ctx, a, why, open, unavailable); kept || err != nil {
			return soon, err
		}
		r, err = &row{state: NotPossible, reason: why.Reason, message: why.Message}, nil
	}
	if err != nil {
		if errors.Is(err, fleet.ErrController) {
			r = &row{state: NotPossible, reason: "Controller", message: "A controller analyzes this cluster, and the server can't propose fixes for it"}
		} else {
			return 0, err
		}
	}
	if open && r.reason == alreadyInGit {
		return soon, nil // It was merged, and Sartor hasn't seen that yet.
	}
	next := time.Duration(0)
	if unavailable || r.refused != "" {
		next = soon
	}
	offered := a.current() && a.row.state == Ready && a.row.change == ""
	if a.current() && a.row.stays(r, open, decision) && (r.refused == "" || !offered) {
		if kept, err := f.renew(ctx, a, r); kept || err != nil {
			return next, err
		}
	}
	if open && !a.current() {
		r.goOnFrom(a.row)
	}
	if r.refused != "" && r.state == Ready {
		r.refuseGit(r.refused)
	}
	r.proposal.end(ended, a)
	return next, f.keep(ctx, a, r)
}

// keepsEarlier tells whether what was worked out before stays although there is no fix now because of why.
func (f *Fixer) keepsEarlier(ctx context.Context, a *alert, why *engine.NoRaise, open, unavailable bool) (bool, error) {
	// What was worked out before is better than nothing.
	if unavailable && a.current() && (a.row.proposal.Higher || a.row.state != NotPossible && a.row.state != Pending) {
		if why.Reason == engine.ReasonSignalsUnavailable && !a.row.proposal.Unread {
			return true, f.settle(ctx, a.id, a.row.version, func(old *row) {
				old.proposal.Unread = old.proposal.Asked == nil && old.proposal.Place == a.place
			})
		}
		return true, nil
	}
	// The fix can be live before Sartor has seen that it was merged. After a new start, only
	// what can be over soon, says the same or that Sartor can't tell leaves the fix of the last one there.
	return open && (a.current() || unavailable ||
		slices.Contains([]string{"TooEarly", alreadyInGit, "Unavailable", notRecorded, tooManyChanges, usageUnknown}, why.Reason)), nil
}

// end notes what became of an earlier fix of a, and since when that is known.
func (p *proposal) end(why string, a *alert) {
	if p.Ended = why; why == "" {
		return
	}
	if p.EndedAt = &a.now; a.row.proposal.Ended == why && a.row.proposal.EndedAt != nil {
		p.EndedAt = a.row.proposal.EndedAt
	}
}

// renew keeps the fix of a, which says the same as r, but notes that the OOM kills could be read for r.
// It returns false when r has to take its place, because the one of a is from before they couldn't be.
func (f *Fixer) renew(ctx context.Context, a *alert, r *row) (kept bool, err error) {
	same := r.state == Ready && r.version == a.row.version
	switch {
	case same:
	case !a.row.proposal.Unread:
		return true, nil
	case a.row.state == Ready && a.row.change == "":
		return false, nil
	}
	return true, f.settle(ctx, a.id, a.row.version, func(old *row) {
		if old.proposal.Asked != nil {
			return
		}
		if old.proposal.Unread = false; same {
			old.proposal.Basis = r.proposal.Basis
		}
	})
}

// stays tells whether r, which was worked out just now, says nothing new. open is whether the fix is
// in an open pull request, and decision whether somebody has decided about it.
func (old *row) stays(r *row, open, decision bool) bool {
	p, was, live := &r.proposal, &old.proposal, old.proposal.Live == r.proposal.Live
	if r.state == Ready && decision && live && covers(was.After, p.After) {
		return true
	}
	// Git had as much as was sent before, or more.
	if r.state == Ready && !r.lowered && (open || old.reason == alreadyInGit && live && !r.compared) && was.Higher && (covers(was.After, p.After) || alike(p, was)) {
		return true
	}
	return r.state == old.state && r.version != "" && old.version != "" && r.change == old.change && alike(p.seen(), was.seen()) && live
}

// goOnFrom links the pull request of the last start of the alert when it has what r raises, also
// where somebody else wrote that.
func (r *row) goOnFrom(last *row) {
	p, was := &r.proposal, &last.proposal
	if r.state == Ready && !r.lowered && was.Higher && (covers(was.After, p.After) || alike(p, was)) {
		r.state, r.change, p.Higher, p.Written = AlreadyOpen, last.change, true, was.Written
	}
}

// keep saves r, unless the alert is about something else by now or somebody has asked for
// the fix meanwhile.
func (f *Fixer) keep(ctx context.Context, a *alert, r *row) error {
	r.proposal.Generation, r.proposal.Place = a.generation, a.place
	data, err := json.Marshal(r.proposal)
	if err != nil {
		return err
	}
	_, err = f.DB.Exec(ctx, `INSERT INTO alert_fixes AS x (alert_id, version, state, reason, message, proposal, change_id)
		SELECT a.id, $4, $5, $6, $7, $8::jsonb, $9 FROM alerts a WHERE a.id = $1 AND a.generation = $2 AND `+placeSQL+` = $3 FOR SHARE
		ON CONFLICT (alert_id) DO UPDATE SET version = excluded.version, state = excluded.state, reason = excluded.reason, message = excluded.message,
			proposal = excluded.proposal, change_id = excluded.change_id, computed_at = now()
		WHERE x.proposal->'asked' IS NULL OR (x.proposal->'asked'->>'at')::timestamptz < now() - $10::interval AND x.proposal->'asked'->'until' IS NULL
			OR (x.proposal->'asked'->>'until')::timestamptz < now()`,
		a.id, a.generation, a.place, r.version, string(r.state), r.reason, r.message, string(data), r.change, sendTimeout+time.Minute)
	return err
}

func (f *Fixer) compute(ctx context.Context, a *alert, e *troubleshoot.Evidence) (r *row, unavailable bool, err error) {
	s, err := f.judge(ctx, a, e)
	if err != nil {
		return nil, false, err
	}
	names := make([]string, 0, len(s.containers))
	for _, c := range s.containers {
		names = append(names, c.container)
	}
	x := fleet.FixFor{Short: s.short()}
	if x.Home, x.Key, err = f.Fleet.FixTarget(ctx, a.Workload, names); err != nil {
		return nil, false, err
	}
	fix, unavailable, err := f.Fleet.AnalyzeFix(ctx, x)
	if err != nil {
		if asNoRaise(err) == nil && !errors.Is(err, fleet.ErrController) && !errors.Is(err, database.ErrUnavailable) && ctx.Err() == nil {
			f.Log.Error(err, "Could not work out what would fix an alert", "alert", a.id)
			return nil, true, no("Unavailable", "Sartor couldn't read everything that it needs, and tries it again")
		}
		return nil, unavailable, err
	}
	// What Git has already isn't part of the pull request.
	changes, shown := *fix.Raised, []autoscalingv1alpha1.ContainerResourcesRecord(nil)
	switch {
	case fix.Raising != nil:
		shown = withBack(onlyIn(fix.After, *fix.Raising), onlyIn(fix.SetBack, fix.After))
	case a.current():
		shown = onlyIn(fix.After, a.row.proposal.Shown)
	}
	nothing := fix.Raising != nil && len(shown) == 0 && len(fix.Lowered) == 0 && fix.Refused == ""
	if equality.Semantic.DeepEqual(shown, fix.After) {
		shown = nil
	}
	if len(shown) > 0 {
		changes.Before, changes.After = beforeOf(fix.Before, shown), shown
	}
	var back []autoscalingv1alpha1.ContainerResourcesRecord
	if fix.Raising != nil {
		back = without(fix.SetBack, *fix.Raising)
	}
	parts := explain(s, fix.Basis, &changes, back)
	cost, text := f.costOf(ctx, fix, &changes)
	// Git can have something else by the time that this is written, so only the alert says what it has now.
	why := strings.Join(append(slices.Clone(parts), text), "\n- ")
	parts = append(parts, inGit(fix.After, changes.After)...)
	if len(fix.Lowered) > 0 {
		parts = append(parts, wouldLower+strings.Join(fix.Lowered, " and ")+setsBack)
	}
	parts = append(parts, text)
	r = &row{state: Ready, reason: s.reason, message: strings.Join(parts, ". "), proposal: proposal{
		Before: fix.Before, After: fix.After, Shown: shown, Cost: cost, Target: targetOf(&fix.Request), Reason: s.reason,
	}}
	if b := fix.Blocked; b != nil {
		r.state, r.reason, r.message = Blocked, b.Reason, b.Message
		return r, false, nil
	}
	p := &r.proposal
	p.For, p.Basis, p.Live, p.Why = &x, fix.Basis, fix.Live, "### Why\n\nThis raises resources because of an alert.\n\n- "+why+"\n\n"
	if r.version, err = versionOf(a.place, fix.Raised, p.Target, p.Why, p.Shown); err != nil {
		return nil, false, err
	}
	r.compared, r.refused, r.lowered = fix.Raising != nil && fix.PullRequest == nil, fix.Refused, len(fix.Lowered) > 0
	if nothing {
		r.state, r.reason, r.message, r.version, p.Higher = NotPossible, alreadyInGit, higherInGit, "", true
		return r, false, nil
	}
	if c := fix.PullRequest; c != nil && c.ID != "" && len(fix.Lowered) == 0 && covers(c.Written, changes.After) {
		r.state, r.change = AlreadyOpen, c.ID
		return r, false, nil
	}
	if r.change, err = f.waiting(ctx, x, fix.After); err != nil {
		return nil, false, err
	}
	if r.change != "" {
		r.state = AlreadyOpen
	}
	return r, false, nil
}

// waiting returns the change of a workload for which somebody has asked for these values, and which
// still waits for an approval or for being written, or "".
func (f *Fixer) waiting(ctx context.Context, x fleet.FixFor, after []autoscalingv1alpha1.ContainerResourcesRecord) (string, error) {
	p, err := f.Fleet.ProposalFor(ctx, x)
	if err != nil || p == nil {
		return "", err
	}
	asked, err := approval.Of(ctx, f.DB, []string{p.ID})
	if err != nil {
		return "", err
	}
	if r := asked[p.ID]; r == nil || !r.Open() && r.State != approval.Used || !r.Content.OnlyRaises {
		return "", nil
	}
	c, err := f.change(ctx, p.ID)
	if err != nil || c == nil || c.Phase() != history.Proposed || !coversBut(c.Record.Written, after, near) {
		return "", err
	}
	return c.ID, nil
}

// covers tells whether a pull request has all these values, or higher ones.
func covers(written, after []autoscalingv1alpha1.ContainerResourcesRecord) bool {
	return coversBut(written, after, 0)
}

// coversBut is covers, where a value can be lower by this share.
func coversBut(written, after []autoscalingv1alpha1.ContainerResourcesRecord, less float64) bool {
	enough := func(has, want *autoscalingv1alpha1.ResourceValues) bool {
		if want == nil {
			return true
		}
		if has == nil {
			has = &autoscalingv1alpha1.ResourceValues{}
		}
		high := func(has, want *resource.Quantity) bool {
			return want == nil || has != nil && has.AsApproximateFloat64() >= want.AsApproximateFloat64()*(1-less)
		}
		return high(has.CPU, want.CPU) && high(has.Memory, want.Memory)
	}
	for _, a := range after {
		if !slices.ContainsFunc(written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool {
			return w.Name == a.Name && enough(w.Requests, a.Requests) && enough(w.Limits, a.Limits)
		}) {
			return false
		}
	}
	return true
}

func targetOf(r *writeback.Request) *Target {
	if r.Repository == "" {
		return nil
	}
	return &Target{Repository: r.Repository, Branch: r.BaseBranch, Path: r.Path}
}

// The last part of a message starts with one of these.
const (
	costMore    = "The higher requests cost about"
	costLess    = "All requests together cost about"
	costNothing = "It costs nothing more, because the requests stay the same"
	costUnknown = "What the higher requests cost isn't known, because there are no prices or no number of pods"
)

// costOf returns what the higher requests cost in a month, and says it.
func (f *Fixer) costOf(ctx context.Context, fix *fleet.Fix, changes *engine.Raised) (*Cost, string) {
	var cores, gib float64
	for i := range changes.After {
		more := func(of func(*autoscalingv1alpha1.ResourceValues) *resource.Quantity) float64 {
			if changes.After[i].Requests == nil || of(changes.After[i].Requests) == nil {
				return 0
			}
			was := 0.0
			if b := changes.Before[i].Requests; b != nil && of(b) != nil {
				was = of(b).AsApproximateFloat64()
			}
			return of(changes.After[i].Requests).AsApproximateFloat64() - was
		}
		cores += more(func(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity { return v.CPU })
		gib += more(func(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity { return v.Memory }) / (1 << 30)
	}
	if cores == 0 && gib == 0 {
		return &Cost{}, costNothing
	}
	pods := savings.Pods(fix.Basis.Analysis.Replicas, fix.Basis.Analysis.PodSecondsPerDay)
	var prices pricing.Prices
	if f.Prices != nil {
		prices = f.Prices(ctx)
	}
	if pods == nil || cores != 0 && prices.CPUPricePerCoreHour == nil || gib != 0 && prices.MemPricePerGiBHour == nil {
		return nil, costUnknown
	}
	cost := &Cost{Currency: prices.Currency}
	if cores != 0 {
		cost.Difference += cores * *prices.CPUPricePerCoreHour
	}
	if gib != 0 {
		cost.Difference += gib * *prices.MemPricePerGiBHour
	}
	cost.Difference *= *pods * pricing.HoursPerMonth
	number := fmt.Sprintf("%.4g pods", *pods)
	if number == "1 pods" {
		number = "1 pod"
	}
	start, more := costMore, " more"
	if cost.Difference < 0 {
		start, more = costLess, " less"
	}
	return cost, strings.TrimSpace(fmt.Sprintf(start+" %.2f %s", math.Abs(cost.Difference), cost.Currency)) + more + " in a month, with " + number
}

// goOn tries a fix again that waits for Git. It returns when to look again while it waits.
func (f *Fixer) goOn(ctx context.Context, a *alert) (time.Duration, error) {
	p := &a.row.proposal
	switch {
	case p.Asked == nil:
		return 0, nil
	case p.Asked.running(a.now):
		return 30 * time.Second, nil
	case !p.Asked.waits(a.now):
		return 0, f.settle(ctx, a.id, a.row.version, func(r *row) { r.proposal.Asked = nil })
	}
	if a.row.change != "" {
		c, err := f.change(ctx, a.row.change)
		if err != nil {
			return 0, err
		}
		if c != nil {
			switch phase := c.Phase(); {
			case phase == history.Proposed, phase == history.Withdrawn:
			case phase == history.Closed, phase == history.Ignored, p.in(&c.Record):
				return 0, f.settle(ctx, a.id, a.row.version, func(r *row) { r.proposal.Asked = nil })
			}
			if w := c.WaitingFor; w != nil && w.Until != nil && a.now.Before(*w.Until) {
				return w.Until.Sub(a.now) + 10*time.Second, nil
			}
			if w := c.WaitingFor; w != nil && !temporary(w) {
				return workEvery, nil // For example for an approval.
			}
		}
	}
	// It can have waited for hours. What is approved is written by the server itself meanwhile.
	_, _, err := f.Fleet.AnalyzeFix(ctx, *p.For)
	if why := asNoRaise(err); why != nil && why.Reason == engine.ReasonSignalsUnavailable {
		return 5 * time.Minute, nil
	}
	_, err = f.send(actor.Into(ctx, p.Asked.By), a.id, a.row)
	switch {
	case errors.Is(err, database.ErrUnavailable):
		return 0, err
	case errors.Is(err, errElsewhere):
		return soon, nil
	case err != nil:
		f.Log.Info("A fix that was asked for can't be sent to Git", "alert", a.id, "reason", err.Error())
	}
	now, err := f.read(ctx, a.id)
	if err == nil && now != nil && now.row != nil && now.row.proposal.Asked.waits(now.now) {
		return 5 * time.Minute, nil
	}
	return 0, err
}

// decided tells whether somebody has to approve what waits.
func decided(w *history.Wait) bool {
	return w.Code == history.WaitApproval || w.Code == history.WaitSignIn
}

// temporary tells whether to try again what waits.
func temporary(w *history.Wait) bool {
	return w.Code == history.WaitRateLimit || w.Code == history.WaitUnavailable || w.Code == history.WaitCluster
}
