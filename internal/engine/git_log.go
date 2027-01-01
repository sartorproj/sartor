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

package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/store"
)

// GitLog is told about every write to Git, and about every change that is sent to an agent, for
// which nobody asks Git for anything. Servers that share the work use it to
// agree on who writes, and to keep what they are about to do.
type GitLog interface {
	// Begin is called before Git is asked for anything, with correction when only an
	// open pull request is corrected. After an error nothing is written; a
	// *NotAllowedError says that this is how it should be. Begin can put other values into
	// req, which are written then.
	Begin(ctx context.Context, t *autoscalingv1alpha1.Tailoring, req *writeback.Request, correction bool) (Begun, error)
	// End is called with the error of Begin or of the write. It returns when to try again, or the zero time
	// for the next analysis.
	End(ctx context.Context, err error) time.Time
	// Read calls read, which only asks Git for something, unless a rate limit has to be waited for.
	Read(ctx context.Context, read func() error) error
}

// Begun is what a GitLog knows about a write.
type Begun struct {
	// ChangeID is for the record of a pull request that is new.
	ChangeID string
	// Unfinished is when a write began of which nobody saw the end, or the zero time.
	Unfinished time.Time
	// Proposed is the record that was saved for a change that an agent applies, or nil.
	Proposed *autoscalingv1alpha1.ChangeRecord
}

// NotAllowedError means that nothing may be written to Git any more.
type NotAllowedError struct {
	Blocked
	// CloseLow is more than 0 when the open pull request has to be closed if it raises values by
	// this percentage too little, or lowers those of containers that ran short.
	CloseLow int32
	// Outdated means that Git has something else than when the write was decided, so the next
	// analysis has to decide again at once.
	Outdated bool
	// Compared means that it is known which values stay as they are in Git. Kept says which.
	Compared bool
	Kept     []string
}

func (e *NotAllowedError) Error() string { return e.Message }

// ApplyToGit is writeback.Apply for the Git provider of the Atelier, or lets the agent apply req.
// req has what was written afterwards.
func (e *Engine) ApplyToGit(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, req *writeback.Request,
) (*writeback.Result, error) {
	if req.Agent != nil {
		return e.sendToAgent(ctx, t, req)
	}
	return e.writeToGit(ctx, t, atelier, req, false, func(p provider.Provider, unfinished time.Time) (*writeback.Result, error) {
		if err := e.checkController(ctx, p, t, atelier, *req); err != nil {
			return nil, err
		}
		if !unfinished.IsZero() {
			if lost, err := lostPullRequest(ctx, p, t, *req, unfinished); lost != nil || err != nil {
				if lost != nil && req.Raise != nil {
					lost.Raised = req.Updates
				}
				return lost, err
			}
		}
		describeRaise(t, req)
		result, err := writeback.Apply(ctx, p, *req)
		if more := (*writeback.NotApprovedError)(nil); errors.As(err, &more) {
			return nil, &NotAllowedError{Outdated: true, Blocked: Blocked{
				Reason: ReasonWaitingForApproval, Message: "Recommendations calculated but nothing written to Git: " + more.Error(),
			}}
		}
		return result, err
	})
}

// ReasonControllerPullRequest is the reason of the Ready condition while a pull
// request of a controller is open.
const ReasonControllerPullRequest = "ControllerPullRequest"

// checkController returns a *NotAllowedError when a controller has opened a pull
// request for the workload before a server took over. Controllers use another
// branch, so a second one would be opened next to it.
func (e *Engine) checkController(
	ctx context.Context, p provider.Provider, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, req writeback.Request,
) error {
	if e.ClusterName == "" || store.WithoutTailoring(t) || req.Branch == controllerBranch(t, atelier) {
		return nil
	}
	pr, err := p.FindOpenPullRequest(ctx, req.Repository, controllerBranch(t, atelier), req.BaseBranch)
	if errors.Is(err, provider.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if pr == nil || !writer.SameTarget(writer.DescribedTarget(pr.Body), req.TargetName()) {
		return nil
	}
	return &NotAllowedError{Blocked: Blocked{Reason: ReasonControllerPullRequest, Message: fmt.Sprintf(
		"Recommendations calculated but nothing written to Git: %s (%s) on the branch %s, which a Sartor controller opened, is still open. "+
			"Merge or close it", provider.WordingFor(req.Provider).Numbered(pr.Number), pr.URL, controllerBranch(t, atelier))}}
}

// controllerBranch is the branch that a controller uses for t.
func controllerBranch(t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) string {
	prefix := ""
	if ps := atelier.Spec.PRSettings; ps != nil {
		prefix = ps.BranchPrefix
	}
	return prefix + t.Namespace + "/" + t.Name
}

// clockSkew is how much the clocks of Git and of Sartor can differ.
const clockSkew = time.Minute

// lostPullRequest returns the pull request that was opened after since by a write
// whose end nobody saw, if it isn't open any more. The status gets it like a new one, so that
// what somebody decided about it counts.
func lostPullRequest(
	ctx context.Context, p provider.Provider, t *autoscalingv1alpha1.Tailoring, req writeback.Request, since time.Time,
) (*writeback.Result, error) {
	pr, err := p.GetPullRequestByBranch(ctx, req.Repository, req.Branch)
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return nil, err
	}
	if err != nil || pr == nil || pr.State == provider.StateOpen ||
		!openedSince(pr, since) || findChange(t.Status.Changes, pr.Number, pr.URL) != nil ||
		!writer.SameTarget(writer.DescribedTarget(pr.Body), req.TargetName()) {
		return nil, nil
	}
	return &writeback.Result{Outcome: writeback.OutcomeCreated, PR: pr}, nil
}

// writeToGit calls write, unless the GitLog refuses that.
func (e *Engine) writeToGit(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, req *writeback.Request, correction bool,
	write func(p provider.Provider, unfinished time.Time) (*writeback.Result, error),
) (*writeback.Result, error) {
	attempt := func(begun Begun) (*writeback.Result, error) {
		p, err := e.GitProvider(ctx, atelier)
		if err != nil {
			return nil, err
		}
		return write(p, begun.Unfinished)
	}
	if e.GitLog == nil {
		return attempt(Begun{})
	}
	return e.logged(ctx, t, req, correction, attempt, func(refused *NotAllowedError) {
		if refused.CloseLow > 0 {
			e.closeLow(ctx, t, atelier, *req, refused)
		}
	})
}

// logged calls attempt between Begin and End of the GitLog, and notAllowed when it refuses that.
func (e *Engine) logged(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, req *writeback.Request, correction bool,
	attempt func(Begun) (*writeback.Result, error), notAllowed func(*NotAllowedError),
) (*writeback.Result, error) {
	var result *writeback.Result
	begun, err := e.GitLog.Begin(ctx, t, req, correction)
	if err == nil {
		result, err = attempt(begun)
	}
	if err == nil {
		result.ChangeID, result.Proposed = begun.ChangeID, begun.Proposed
	}
	if refused := (*NotAllowedError)(nil); errors.As(err, &refused) {
		notAllowed(refused)
	}
	if again := e.GitLog.End(ctx, err); !again.IsZero() {
		if next := t.Status.NextAnalysisTime; next == nil || again.Before(next.Time) {
			t.Status.NextAnalysisTime = &metav1.Time{Time: again}
		}
	}
	return result, err
}

const (
	notToMerge      = "Don't merge"
	outdatedWarning = "The description of"

	// lowPercent is how much too low an open pull request has to be at least to be closed, unless
	// the Atelier has a smaller MinChangePercent.
	lowPercent = 10
)

// CloseLowPercent returns how much too low, in percent, an open pull request has to be to be closed.
func CloseLowPercent(atelier *autoscalingv1alpha1.Atelier) int32 {
	return max(min(MinChangePercent(atelier), lowPercent), 1)
}

// closeLow closes the open pull request if merging it would leave the workload with too little,
// and adds what became of it to the message of refused.
func (e *Engine) closeLow(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, req writeback.Request, refused *NotAllowedError,
) {
	number := provider.WordingFor(req.Provider).Numbered(t.Status.PRNumber)
	var closed *provider.PullRequest
	err := e.GitLog.Read(ctx, func() error {
		p, err := e.GitProvider(ctx, atelier)
		if err != nil {
			return err
		}
		closed, err = writeback.CloseLow(ctx, p, req, refused.CloseLow)
		return err
	})
	switch {
	case err != nil:
		problem := fmt.Sprintf("%s %s: its values are too low by now, and it could not be closed: %v", notToMerge, number, err)
		refused.Message += ". " + problem
		e.setNeedsCheck(t, problem)
	case closed != nil:
		if fix := openFix(t); fix != nil {
			fix.ClosedBecause = "values in it were too low by then"
		}
		RecordPullRequestState(&t.Status, closed, req.Provider)
		t.Status.PRState = autoscalingv1alpha1.PRStateClosed
		// Its values were never enough, so nothing waits for their cooldown.
		t.Status.LastPRUpdateTime = nil
		e.setNeedsCheck(t, "")
		refused.Message += fmt.Sprintf(". Sartor closed %s, whose values are too low by now", number)
		if closed.Warning != "" {
			refused.Message += ", but " + closed.Warning
		}
	}
}

// NotClosed tells whether the open pull request was too low and could not be closed.
func NotClosed(status *autoscalingv1alpha1.TailoringStatus) bool {
	check := meta.FindStatusCondition(status.Conditions, ConditionTypePRNeedsCheck)
	return check != nil && strings.HasPrefix(check.Message, notToMerge)
}

// withdrawWarning removes what CloseLow has written into the description of the open pull request
// when its values aren't too low any more. It returns what is wrong when that didn't work.
func (e *Engine) withdrawWarning(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements, logger logr.Logger,
) (problem string) {
	check := meta.FindStatusCondition(t.Status.Conditions, ConditionTypePRNeedsCheck)
	if e.GitLog == nil || openChange(&t.Status) == nil || check == nil ||
		!strings.HasPrefix(check.Message, notToMerge) && !strings.HasPrefix(check.Message, outdatedWarning) {
		return ""
	}
	req, _, err := e.PrepareWriteBack(ctx, t, atelier, live, logger)
	if err != nil {
		return check.Message
	}
	if writeback.OpenTooLow(req, CloseLowPercent(atelier)) {
		return ""
	}
	err = e.GitLog.Read(ctx, func() error {
		p, err := e.GitProvider(ctx, atelier)
		if err != nil {
			return err
		}
		return writeback.WithdrawWarning(ctx, p, req)
	})
	if err != nil {
		return fmt.Sprintf("%s %s says that its values are too low, which isn't so any more, and it could not be changed: %v",
			outdatedWarning, provider.WordingFor(req.Provider).Numbered(t.Status.PRNumber), err)
	}
	e.setNeedsCheck(t, "")
	return ""
}

func (e *Engine) recordNotAllowed(t *autoscalingv1alpha1.Tailoring, err error) bool {
	var refused *NotAllowedError
	if !errors.As(err, &refused) {
		return false
	}
	if refused.Compared {
		e.setKept(t, refused.Kept)
	}
	e.setCondition(t, ConditionTypeReady, metav1.ConditionTrue, refused.Reason, refused.Message+KeptText(refused.Kept))
	return true
}

// RecordsOf returns what the containers of updates have, and what they get.
func RecordsOf(
	updates []writer.ResourceUpdate, live map[string]autoscalingv1alpha1.ResourceRequirements,
) (before, written []autoscalingv1alpha1.ContainerResourcesRecord) {
	before = make([]autoscalingv1alpha1.ContainerResourcesRecord, 0, len(updates))
	written = make([]autoscalingv1alpha1.ContainerResourcesRecord, 0, len(updates))
	for _, u := range updates {
		had := live[u.ContainerName]
		before = append(before, autoscalingv1alpha1.ContainerResourcesRecord{Name: u.ContainerName, ResourceRequirements: *had.DeepCopy()})
		written = append(written, autoscalingv1alpha1.ContainerResourcesRecord{
			Name: u.ContainerName, ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
				Requests: mergeWritten(nil, u.Requests), Limits: mergeWritten(nil, u.Limits),
			},
		})
	}
	return before, written
}

// ProposedChange returns the record of a change of t that wasn't applied yet. It has the
// signals from before the change as well: when the server is killed, nothing else keeps them.
func ProposedChange(t *autoscalingv1alpha1.Tailoring, req writeback.Request, now time.Time) autoscalingv1alpha1.ChangeRecord {
	r := autoscalingv1alpha1.ChangeRecord{
		Target: req.Workload.DeepCopy(), Provider: req.Provider, CreatedAt: metav1.NewTime(now),
	}
	if req.Agent != nil {
		r.Applied = &autoscalingv1alpha1.ChangeApplied{}
	}
	r.Before, r.Written = RecordsOf(req.Updates, req.Live)
	addFix(&r, req)
	if req.Autoscaler != nil {
		r.Autoscaling = req.Autoscaler.Converted.DeepCopy()
	}
	r.Trigger = changedTrigger(&r, req.Trigger)
	if SameTarget(r.Target, t.Status.ObservedTarget) {
		setPodCount(&r, t.Status.LastAnalysis)
		setBaseline(&r, t.Status.LastAnalysis)
	}
	return r
}

const (
	// maxBranch leaves room for the prefix. Git keeps branches in files, whose names
	// can't be longer than 255 characters.
	maxBranch  = 180
	branchHash = 10
)

var (
	notInBranch = regexp.MustCompile(`[^a-z0-9._-]+`)
	badInBranch = regexp.MustCompile(`^[.-]|\.\.|\.lock$|\.$`)
)

// branchOf returns the branch for the workload t in a cluster, without the prefix
// of the Atelier. No two workloads have the same one, also where upper and lower case
// are the same. What isn't clear or would be refused by Git gets a hash.
func branchOf(cluster string, t writer.TargetName) string {
	parts := []string{cluster, t.Namespace, strings.ToLower(t.Kind), t.Name}
	if t.Component != "" {
		parts = append(parts, t.Component)
	}
	whole := strings.Join(parts, "_")
	name := notInBranch.ReplaceAllString(strings.ToLower(whole), "-")
	if name == whole && len(name) <= maxBranch && !badInBranch.MatchString(name) && strings.Count(name, "_") == len(parts)-1 {
		return name
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	name = strings.ReplaceAll(name[:min(len(name), maxBranch-branchHash-1)], "..", "-")
	name = strings.TrimLeft(name, ".-")
	return name + "-" + hex.EncodeToString(sum[:])[:branchHash]
}
