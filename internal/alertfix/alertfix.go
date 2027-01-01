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

// Package alertfix works out what would fix an alert about a workload that ran short of
// memory or cpu, and sends that to Git when somebody asks for it.
package alertfix

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/visible"
)

// Options is what a Fixer needs.
type Options struct {
	DB    *database.DB
	Fleet *fleet.Fleet
	// Evidence returns what is known about an alert.
	Evidence func(ctx context.Context, scope visible.Scope, alert string) (*troubleshoot.Evidence, bool, error)
	// Prices are nil without any.
	Prices func(context.Context) pricing.Prices
	Audit  *audit.Log
	Log    logr.Logger
}

// Fixer works out fixes and sends them.
type Fixer struct {
	Options
	// wait is how long somebody who asked for a fix waits for the pull request.
	wait time.Duration
}

// New returns a Fixer.
func New(o Options) *Fixer { return &Fixer{Options: o, wait: 9 * time.Second} }

// State is how far a fix is. They are those of the API.
type State string

// The states.
const (
	Pending     State = "pending"
	Ready       State = "ready"
	AlreadyOpen State = "alreadyOpen"
	Blocked     State = "blocked"
	NotPossible State = "notPossible"
)

// Outcome says whether a fix that was merged helped.
type Outcome string

// The outcomes. Waiting is before it can be told.
const (
	Waiting    Outcome = "waiting"
	Helped     Outcome = "helped"
	DidNotHelp Outcome = "didNotHelp"
	Unclear    Outcome = "unclear"
)

// Cost is what the higher requests cost.
type Cost struct {
	Difference float64 `json:"difference"`
	Currency   string  `json:"currency,omitempty"`
}

// Target is the file in Git.
type Target struct {
	Repository string `json:"repository"`
	Branch     string `json:"branch,omitempty"`
	Path       string `json:"path"`
}

// Fix is what people see.
type Fix struct {
	State                    State
	Version, Reason, Message string
	Before, After            []autoscalingv1alpha1.ContainerResourcesRecord
	Cost                     *Cost
	Target                   *Target
	Change                   string
	Outcome                  Outcome
	ComputedAt               *time.Time

	// opened is true when the message explains the values of its open pull request.
	opened bool
}

// proposal is what is kept of a fix.
type proposal struct {
	Generation int32                                          `json:"generation"`
	Place      string                                         `json:"place"`
	Before     []autoscalingv1alpha1.ContainerResourcesRecord `json:"before,omitempty"`
	After      []autoscalingv1alpha1.ContainerResourcesRecord `json:"after,omitempty"`
	// Shown are the values of After that the pull request changes when Git has the others already.
	Shown  []autoscalingv1alpha1.ContainerResourcesRecord `json:"shown,omitempty"`
	Cost   *Cost                                          `json:"cost,omitempty"`
	Target *Target                                        `json:"target,omitempty"`

	// The rest is only there when it can be sent.
	For    *fleet.FixFor `json:"for,omitempty"`
	Basis  *engine.Basis `json:"basis,omitempty"`
	Live   string        `json:"live,omitempty"`
	Why    string        `json:"why,omitempty"`
	Reason string        `json:"reason,omitempty"`

	// Asked is who asked for it, until it is a pull request or was given up.
	Asked *asked `json:"asked,omitempty"`

	// Higher is set when Git had some of the values already, or higher ones, when the fix was
	// sent. Sartor didn't write those, so the record of the change doesn't have them. Written
	// is what it had then: Higher is void once Sartor writes something else there.
	Higher  bool                                           `json:"higher,omitempty"`
	Written []autoscalingv1alpha1.ContainerResourcesRecord `json:"written,omitempty"`

	// Ended says what became of an earlier fix that isn't in Git, until somebody asks for one again,
	// and EndedAt when that was noticed.
	Ended   string     `json:"ended,omitempty"`
	EndedAt *time.Time `json:"endedAt,omitempty"`

	// Unread is set while the OOM kills of a container can't be read, so that nobody can send it.
	Unread bool `json:"unread,omitempty"`
}

// seen returns p with only the values that people see.
func (p *proposal) seen() *proposal {
	if len(p.Shown) == 0 {
		return p
	}
	s := *p
	s.Before, s.After = beforeOf(p.Before, p.Shown), p.Shown
	return &s
}

// in tells whether a change has what the fix raises, or more.
func (p *proposal) in(c *autoscalingv1alpha1.ChangeRecord) bool {
	return carries(c, p.After) || p.Higher && equality.Semantic.DeepEqual(p.Written, c.Written)
}

type asked struct {
	By actor.Actor `json:"by"`
	At time.Time   `json:"at"`
	// Until is set once it has to wait, and says for how long it is tried again.
	Until *time.Time `json:"until,omitempty"`
}

// running tells whether a server sends it at the moment.
func (a *asked) running(now time.Time) bool {
	return a != nil && a.Until == nil && now.Sub(a.At) < sendTimeout+time.Minute
}

func (a *asked) waits(now time.Time) bool { return a != nil && a.Until != nil && now.Before(*a.Until) }

type row struct {
	version, reason, message, change string
	state                            State
	computed                         time.Time
	proposal                         proposal
	// compared is set when Git was just asked for its values, and no pull request can have others.
	compared bool
	// refused is why Git can't get the fix until somebody changes something there, or "".
	refused string
	// lowered is set when the open pull request has something lower than Git, so that it isn't the fix.
	lowered bool
}

// alert is what matters here of one.
type alert struct {
	id string
	history.Workload
	generation   int32
	place        string
	started, now time.Time
	ended        *time.Time
	row          *row
}

// over tells whether it ended too long ago to do something about it.
func (a *alert) over() bool { return a.ended != nil && a.now.Sub(*a.ended) > recent }

// current tells whether the row is about this start of the alert.
func (a *alert) current() bool { return a.row != nil && a.row.proposal.Generation == a.generation }

const (
	// recent is how long after its end an alert still gets a fix.
	recent = 24 * time.Hour
	// retried is how long a fix is tried again when Git or a cluster is away.
	retried = 24 * time.Hour
	// sendTimeout is how long one try can take, with the wait for an analysis.
	sendTimeout = 3 * time.Minute

	// sending is the reason while somebody waits for the pull request.
	sending = "Sending"
	// alreadyInGit is the reason when somebody else has written as much, or more.
	alreadyInGit = "AlreadyInGit"

	// near is how far apart two values are that are the same to people.
	near = 0.05

	placeSQL = "md5(concat_ws('|', a.cluster_id, a.namespace, a.api_group, a.kind, a.name))"
)

// read returns an alert with its fix, or nil. A fix for another workload, which the alert was about
// before, isn't one of it.
func (f *Fixer) read(ctx context.Context, id string) (a *alert, err error) {
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		a = &alert{id: id}
		var version, state, reason, message, change *string
		var kept []byte
		var computed *time.Time
		err := rows.Scan(&a.Cluster, &a.Namespace, &a.Group, &a.Kind, &a.Name, &a.generation, &a.place, &a.started, &a.now, &a.ended,
			&version, &state, &reason, &message, &kept, &change, &computed)
		if err != nil || version == nil {
			return err
		}
		a.row = &row{version: *version, state: State(*state), reason: *reason, message: *message, change: *change, computed: computed.UTC()}
		if len(kept) == 0 {
			return nil
		}
		return json.Unmarshal(kept, &a.row.proposal)
	}, `SELECT coalesce(c.name, ''), a.namespace, a.api_group, a.kind, a.name, a.generation, `+placeSQL+`,
			CASE WHEN w.generation = a.generation THEN w.started_at ELSE a.opened_at END, now(), a.ended_at,
			x.version, x.state, x.reason, x.message, x.proposal, x.change_id, x.computed_at
		FROM alerts a LEFT JOIN clusters c ON c.id = a.cluster_id LEFT JOIN alert_watches w ON w.alert_id = a.id 
			LEFT JOIN alert_fixes x ON x.alert_id = a.id AND x.proposal->>'place' = `+placeSQL+`
		WHERE a.id = $1`, id)
	return a, err
}

// Fix returns what would fix an alert, or nil when there is no such alert in scope.
func (f *Fixer) Fix(ctx context.Context, scope visible.Scope, id string) (*Fix, error) {
	a, err := f.read(ctx, id)
	if err != nil || a == nil || !scope.Includes(a.Cluster, a.Namespace) {
		return nil, err
	}
	fix, _, err := f.fixOf(ctx, a)
	return fix, err
}

func (f *Fixer) fixOf(ctx context.Context, a *alert) (*Fix, *history.Change, error) {
	switch {
	case a.Name == "":
		return &Fix{State: NotPossible, Reason: "NoWorkload", Message: "The alert isn't about a known workload"}, nil, nil
	case !a.current() && a.over():
		return over(), nil, nil
	case !a.current():
		if fix, c, err := f.earlier(ctx, a); err != nil || fix != nil {
			return fix, c, err
		}
		return &Fix{State: Pending, Message: "Sartor is still looking into it"}, nil, nil
	}
	r, p := a.row, &a.row.proposal
	fix := r.fix()
	if p.Asked.running(a.now) {
		fix.State, fix.Reason, fix.Message = Pending, sending, p.Asked.By.Name+" asked for this fix, and Sartor is sending it to Git"
		return fix, nil, nil
	}
	if r.change != "" {
		c, err := f.change(ctx, r.change)
		if err != nil {
			return nil, nil, err
		}
		ended, err := f.ended(ctx, r, c)
		if err != nil {
			return nil, nil, err
		}
		// What waits by now is something else if the request for the fix has ended.
		if c != nil && (ended == "" || !undecided(c)) && fix.follow(c, r, p.Asked.waits(a.now)) {
			f.sayWritten(ctx, fix, p)
			return fix, c, nil
		}
		p.Ended = ended
	}
	if fix.State == AlreadyOpen {
		fix.State = Ready // Its pull request was closed, or is gone.
	}
	if p.Asked.waits(a.now) {
		fix.State, fix.Reason, fix.Message = Pending, sending, p.Asked.By.Name+" asked for this fix, and Sartor tries to send it to Git"
		return fix, nil, nil
	}
	if a.over() && r.state != NotPossible {
		return over(), nil, nil
	}
	if p.Ended != "" && (fix.State == Ready || fix.State == NotPossible && strings.HasPrefix(p.Ended, closedEarlier)) {
		fix.Message = p.Ended + ". " + fix.Message
	}
	return fix, nil, nil
}

func (r *row) fix() *Fix {
	p := r.proposal.seen()
	return &Fix{
		State: r.state, Version: r.version, Reason: r.reason, Message: r.message, Before: p.Before, After: p.After, Cost: p.Cost, Target: p.Target,
		ComputedAt: &r.computed,
	}
}

// earlier returns the fix from before the alert fired again while its change still waits or its pull
// request is open, or nil. It stays until a new one is worked out.
func (f *Fixer) earlier(ctx context.Context, a *alert) (*Fix, *history.Change, error) {
	if a.row == nil || a.current() || a.row.change == "" {
		return nil, nil, nil
	}
	c, err := f.change(ctx, a.row.change)
	if err != nil || c == nil || c.Phase() != history.Proposed && c.Phase() != history.Opened {
		return nil, nil, err
	}
	ended, err := f.ended(ctx, a.row, c)
	if err != nil || ended != "" && undecided(c) {
		return nil, nil, err
	}
	fix := a.row.fix()
	if !fix.follow(c, a.row, a.row.proposal.Asked.waits(a.now)) {
		return nil, nil, nil
	}
	f.sayWritten(ctx, fix, &a.row.proposal)
	return fix, c, nil
}

// sayWritten works out what the values of the pull request cost when they aren't those of the fix p.
// While it is open, the message says so as well.
func (f *Fixer) sayWritten(ctx context.Context, x *Fix, p *proposal) {
	asked := p.seen()
	if equality.Semantic.DeepEqual(x.Before, asked.Before) && equality.Semantic.DeepEqual(x.After, asked.After) {
		return
	}
	text := ""
	if x.Cost = nil; p.Basis != nil && p.Basis.Analysis != nil {
		x.Cost, text = f.costOf(ctx, &fleet.Fix{Basis: p.Basis}, &engine.Raised{Before: x.Before, After: x.After})
	}
	if !x.opened {
		return // The message is about what became of it.
	}
	for _, old := range []string{costMore, costLess, costNothing, costUnknown} {
		x.Message, _, _ = strings.Cut(x.Message, ". "+old)
	}
	for _, more := range []string{engine.Higher(p.After, x.Before, x.After), text} {
		if more != "" {
			x.Message += ". " + more
		}
	}
}

// ended says why the last request for an approval of the fix in r ended without a decision, or why
// Sartor closed its pull request c. Otherwise it returns "".
func (f *Fixer) ended(ctx context.Context, r *row, c *history.Change) (why string, err error) {
	if r.change == "" {
		return r.proposal.Ended, nil
	}
	used := false
	err = f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&why, &used) }, `SELECT CASE WHEN state IN ('ended', 'expired') THEN message ELSE '' END, state = 'used'
		FROM approvals WHERE change_id = $1 AND (content->>'onlyRaises')::boolean ORDER BY id DESC LIMIT 1`, r.change)
	switch {
	case err != nil:
		return "", err
	case used && c != nil && c.Phase() == history.Withdrawn && c.Withdrawn.Reason != "":
		return "An earlier request for a fix was approved, but nothing was written: " + c.Withdrawn.Reason, nil
	case why != "":
		return "An earlier request for a fix ended: " + why, nil
	case c != nil && c.Record.State == provider.StateClosed && c.Record.Fix != nil && c.Record.Fix.ClosedBecause != "":
		return closedEarlier + c.Record.Fix.ClosedBecause, nil
	}
	return "", nil
}

// closedEarlier is also said when there is no new fix: the pull request is gone without anybody having closed it.
const closedEarlier = "Sartor closed the pull request with an earlier fix, because "

// undecided tells whether somebody has to approve c before it is written.
func undecided(c *history.Change) bool {
	return c.Phase() == history.Proposed && c.WaitingFor != nil && decided(c.WaitingFor)
}

func over() *Fix {
	return &Fix{State: NotPossible, Reason: "AlertOver", Message: "The alert was over more than a day ago"}
}

// What a fix says about the open pull request goes between these.
const (
	wouldLower = "The open pull request would lower "
	setsBack   = ", and the fix sets that back"
)

// follow makes x say what became of the change c. It returns false when that was given up
// and what was worked out counts again.
func (x *Fix) follow(c *history.Change, r *row, waits bool) bool {
	link := func(state State, reason, message string) bool {
		x.State, x.Reason, x.Message, x.Change = state, reason, message, c.ID
		// The pull request can have less, because Git had the rest. It can also have more by now, also
		// of what the fix isn't about, and is compared with what was running when Sartor opened it,
		// like in its description.
		if c.Phase() != history.Proposed && len(onlyIn(c.Record.Written, r.proposal.After)) > 0 {
			x.Before, x.After = changesIn(c, r.proposal.After)
		}
		return true
	}
	phase := c.Phase()
	waiting := undecided(c)
	if waiting && !carries(&c.Record, r.proposal.After) {
		return false // Somebody has asked for something else since.
	}
	if phase != history.Proposed && phase != history.Ignored && !r.proposal.in(&c.Record) {
		return false
	}
	switch phase {
	case history.Proposed:
		if c.WaitingFor == nil {
			return link(AlreadyOpen, "Waiting", "Sartor is writing the change to Git")
		}
		if waiting {
			text := "The fix waits until somebody approves it, because a policy requires that"
			if c.WaitingFor.Code == history.WaitSignIn {
				text = "A policy requires that somebody approves the fix, and nobody can, because sign-in is turned off"
			}
			return link(AlreadyOpen, "WaitingForApproval", text)
		}
		text := "The change waits, because Git can't be written to at the moment"
		if c.WaitingFor.Message != "" {
			text = "The change waits for Git: " + c.WaitingFor.Message
		}
		if waits {
			text += ". Sartor tries it again by itself"
		}
		return link(AlreadyOpen, "Waiting", text)
	case history.Opened:
		if !carries(&c.Record, r.proposal.After) {
			return link(AlreadyOpen, alreadyInGit, "The open pull request has these values already, or higher ones")
		}
		message := r.message
		if why, rest, ok := strings.Cut(message, ". "+wouldLower); ok {
			_, rest, _ = strings.Cut(rest, setsBack)
			message = why + rest // It has been set back.
		}
		link(AlreadyOpen, cmp.Or(r.proposal.Reason, r.reason), message)
		x.opened = true
		return true
	case history.Withdrawn:
		return c.Withdrawn.Reason == fleet.NothingToRaise && link(NotPossible, alreadyInGit, c.Withdrawn.Reason)
	case history.Closed:
		return false
	case history.Rejected:
		text := "Somebody decided against the fix"
		if c.Withdrawn.Reason != "" {
			text += ": " + c.Withdrawn.Reason
		}
		return link(Blocked, engine.ReasonRejected, text)
	case history.Ignored:
		return link(Blocked, engine.ReasonIgnored, "The pull request was closed with the label "+engine.SartorIgnoreLabel+", so Sartor opens no more for the workload")
	}
	var text string
	x.Outcome, text = outcomeOf(&c.Record, r.proposal.After)
	return link(NotPossible, "FixMerged", text)
}

// onlyIn returns the values of records that by has values for.
func onlyIn(records, by []autoscalingv1alpha1.ContainerResourcesRecord) (out []autoscalingv1alpha1.ContainerResourcesRecord) {
	for _, r := range records {
		i := slices.IndexFunc(by, func(b autoscalingv1alpha1.ContainerResourcesRecord) bool { return b.Name == r.Name })
		if i < 0 {
			continue
		}
		r.Requests, r.Limits = valuesIn(r.Requests, by[i].Requests), valuesIn(r.Limits, by[i].Limits)
		if r.Requests != nil || r.Limits != nil {
			out = append(out, r)
		}
	}
	return out
}

// without returns the values of records that by has no values for.
func without(records, by []autoscalingv1alpha1.ContainerResourcesRecord) (out []autoscalingv1alpha1.ContainerResourcesRecord) {
	only := func(v, by *autoscalingv1alpha1.ResourceValues) *autoscalingv1alpha1.ResourceValues {
		if v == nil || by == nil {
			return v
		}
		left := *v
		if by.CPU != nil {
			left.CPU = nil
		}
		if by.Memory != nil {
			left.Memory = nil
		}
		return &left
	}
	for _, r := range records {
		for _, b := range by {
			if b.Name == r.Name {
				r.Requests, r.Limits = only(r.Requests, b.Requests), only(r.Limits, b.Limits)
			}
		}
		out = append(out, r)
	}
	return out
}

// withBack returns records with the values of back as well.
func withBack(records, back []autoscalingv1alpha1.ContainerResourcesRecord) []autoscalingv1alpha1.ContainerResourcesRecord {
	set := func(v, by *autoscalingv1alpha1.ResourceValues) *autoscalingv1alpha1.ResourceValues {
		if by == nil {
			return v
		}
		out := cmp.Or(v, &autoscalingv1alpha1.ResourceValues{}).DeepCopy()
		out.CPU, out.Memory = cmp.Or(by.CPU, out.CPU), cmp.Or(by.Memory, out.Memory)
		return out
	}
	for _, b := range back {
		i := slices.IndexFunc(records, func(r autoscalingv1alpha1.ContainerResourcesRecord) bool { return r.Name == b.Name })
		if i < 0 {
			records = append(records, b)
			continue
		}
		records[i].Requests, records[i].Limits = set(records[i].Requests, b.Requests), set(records[i].Limits, b.Limits)
	}
	return records
}

// beforeOf returns what was there before for each of after.
func beforeOf(before, after []autoscalingv1alpha1.ContainerResourcesRecord) []autoscalingv1alpha1.ContainerResourcesRecord {
	out := make([]autoscalingv1alpha1.ContainerResourcesRecord, len(after))
	for i, a := range after {
		out[i].Name = a.Name
		for _, b := range before {
			if b.Name == a.Name {
				out[i].Requests, out[i].Limits = valuesIn(b.Requests, a.Requests), valuesIn(b.Limits, a.Limits)
			}
		}
	}
	return out
}

// changesIn returns what c changes, and what was running before it. What stays the same is only among
// it when the fix is about that.
func changesIn(c *history.Change, fix []autoscalingv1alpha1.ContainerResourcesRecord) (before, after []autoscalingv1alpha1.ContainerResourcesRecord) {
	for _, w := range c.Record.Written {
		var was, asked autoscalingv1alpha1.ContainerResourcesRecord
		for _, b := range c.Record.Before {
			if b.Name == w.Name {
				was = b
			}
		}
		for _, a := range fix {
			if a.Name == w.Name {
				asked = a
			}
		}
		if w.Requests, w.Limits = changed(w.Requests, was.Requests, asked.Requests), changed(w.Limits, was.Limits, asked.Limits); w.Requests != nil || w.Limits != nil {
			after = append(after, w)
		}
	}
	return beforeOf(c.Record.Before, after), after
}

// changed returns the values of v that aren't those of was, or that asked has too.
func changed(v, was, asked *autoscalingv1alpha1.ResourceValues) *autoscalingv1alpha1.ResourceValues {
	differs := func(of func(*autoscalingv1alpha1.ResourceValues) *resource.Quantity) *resource.Quantity {
		if now, before := of(v), of(was); now != nil && (of(asked) != nil || before == nil || now.Cmp(*before) != 0) {
			return now
		}
		return nil
	}
	if out := (&autoscalingv1alpha1.ResourceValues{CPU: differs(cpu), Memory: differs(memory)}); out.CPU != nil || out.Memory != nil {
		return out
	}
	return nil
}

func valuesIn(v, by *autoscalingv1alpha1.ResourceValues) *autoscalingv1alpha1.ResourceValues {
	out := &autoscalingv1alpha1.ResourceValues{}
	if cpu(by) != nil {
		out.CPU = cpu(v)
	}
	if memory(by) != nil {
		out.Memory = memory(v)
	}
	if out.CPU == nil && out.Memory == nil {
		return nil
	}
	return out
}

// carries tells whether a change still has what the fix raises. The normal analysis writes to
// the same pull request, and can want less. What isn't in the change was in Git before.
func carries(c *autoscalingv1alpha1.ChangeRecord, after []autoscalingv1alpha1.ContainerResourcesRecord) bool {
	found := false
	for _, want := range after {
		i := slices.IndexFunc(c.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool { return w.Name == want.Name })
		if i < 0 {
			continue
		}
		has := c.Written[i]
		for _, p := range [][2]*resource.Quantity{
			{memory(want.Limits), memory(has.Limits)}, {memory(want.Requests), memory(has.Requests)}, {cpu(want.Limits), cpu(has.Limits)}, {cpu(want.Requests), cpu(has.Requests)},
		} {
			if p[0] == nil || p[1] == nil {
				continue
			}
			if p[1].AsApproximateFloat64() < p[0].AsApproximateFloat64()*(1-near) {
				return false
			}
			found = true
		}
	}
	return found
}

// outcomeOf says whether a change that was merged has helped the containers that got more.
func outcomeOf(c *autoscalingv1alpha1.ChangeRecord, after []autoscalingv1alpha1.ContainerResourcesRecord) (Outcome, string) {
	v := c.Verification
	if v == nil {
		return Waiting, "The fix was merged. It isn't known yet whether it helps"
	}
	for _, s := range v.After {
		for i := range after {
			if after[i].Name != s.Name {
				continue
			}
			if s.OOMKills != nil && *s.OOMKills > 0 && (memory(after[i].Limits) != nil || memory(after[i].Requests) != nil) {
				return DidNotHelp, "The fix was merged, but the container " + s.Name + " was killed again since, because it needs still more memory"
			}
			if l := after[i].Limits; s.CPUThrottledPercent != nil && float64(*s.CPUThrottledPercent) >= throttled && l != nil && l.CPU != nil {
				return DidNotHelp, fmt.Sprintf("The fix was merged, but the container %s is still slowed down in %d%% of the time", s.Name, *s.CPUThrottledPercent)
			}
		}
	}
	switch v.Phase {
	case autoscalingv1alpha1.VerificationAwaitingRollout:
		return Waiting, "The fix was merged, and isn't live yet"
	case autoscalingv1alpha1.VerificationObserving:
		return Waiting, "The fix is live. Sartor watches whether it helps"
	case autoscalingv1alpha1.VerificationVerified:
		return Helped, "The fix is live, and the containers don't run short any more"
	case autoscalingv1alpha1.VerificationRegressed:
		return DidNotHelp, strings.TrimSpace("The fix is live, and the workload runs short more often than before. " + v.Message)
	}
	return Unclear, strings.TrimSpace("The fix was merged, but it can't be told whether it helped. " + v.Message)
}

func (f *Fixer) change(ctx context.Context, id string) (*history.Change, error) {
	reader, query := history.NewReader(f.DB), history.ChangeQuery{Filter: history.Filter{Scope: access.Everything()}, ID: id, Limit: 1}
	list, err := reader.Changes(ctx, query)
	if err == nil && len(list) == 0 {
		// Its values went into a pull request that was open already.
		if query.ID, err = reader.Current(ctx, id); err == nil && query.ID != "" {
			list, err = reader.Changes(ctx, query)
		}
	}
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

// versionOf is another one for every other fix, also when two workloads have the same file in Git.
func versionOf(place string, r *engine.Raised, target *Target, why string, shown []autoscalingv1alpha1.ContainerResourcesRecord) (string, error) {
	data, err := json.Marshal([]any{place, r.Before, r.After, target, why, shown})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16]), err
}

// alike tells whether two fixes are so near that nobody has to read the new one.
func alike(x, y *proposal) bool {
	if len(x.After) != len(y.After) || len(x.Before) != len(y.Before) || (x.Target == nil) != (y.Target == nil) || x.Target != nil && *x.Target != *y.Target {
		return false
	}
	alikeTo := func(a, b *resource.Quantity, most float64) bool {
		if a == nil || b == nil {
			return a == b
		}
		v, w := a.AsApproximateFloat64(), b.AsApproximateFloat64()
		return max(v, w)-min(v, w) <= max(v, w)*most
	}
	same := func(a, b []autoscalingv1alpha1.ContainerResourcesRecord, most float64) bool {
		for i := range a {
			if a[i].Name != b[i].Name {
				return false
			}
			for _, p := range [][2]*autoscalingv1alpha1.ResourceValues{{a[i].Requests, b[i].Requests}, {a[i].Limits, b[i].Limits}} {
				v, w := p[0], p[1]
				if v == nil {
					v = &autoscalingv1alpha1.ResourceValues{}
				}
				if w == nil {
					w = &autoscalingv1alpha1.ResourceValues{}
				}
				if !alikeTo(v.CPU, w.CPU, most) || !alikeTo(v.Memory, w.Memory, most) {
					return false
				}
			}
		}
		return true
	}
	return same(x.Before, y.Before, 0) && same(x.After, y.After, near)
}

// asNoRaise returns why nothing is raised, or nil when err is about something else.
func asNoRaise(err error) *engine.NoRaise {
	var why *engine.NoRaise
	errors.As(err, &why)
	return why
}
