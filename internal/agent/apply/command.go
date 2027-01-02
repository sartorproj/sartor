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

package apply

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/podvalues"
)

const (
	maxClockDifference = 5 * time.Minute
	maxStartBefore     = 24 * time.Hour
	maxContainers      = 50
	maxWorkloads       = 200
	// maxRecord keeps a record small enough for Kubernetes and for the server.
	maxRecord  = 512 * 1024
	maxName    = 200
	maxMessage = 500
)

var (
	idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
	// patience is how often a record is written again that somebody else has changed. A
	// stop has to get through.
	patience = wait.Backoff{Steps: 30, Duration: 10 * time.Millisecond, Factor: 1.3, Jitter: 0.5, Cap: time.Second}
)

// Refusal is an answer of the agent that says that it has done nothing, and that asking
// again doesn't help. With any other error, nobody knows.
type Refusal struct{ error }

func (r Refusal) Unwrap() error { return r.error }

// Refuse returns a Refusal.
func Refuse(format string, args ...any) error { return Refusal{fmt.Errorf(format, args...)} }

// refusal returns err as one, or nil.
func refusal(err error) error {
	if err == nil {
		return nil
	}
	return Refusal{err}
}

// Refused reports whether err is a Refusal as a whole.
func Refused(err error) bool {
	if all, ok := err.(interface{ Unwrap() []error }); ok {
		return !slices.ContainsFunc(all.Unwrap(), func(err error) bool { return !Refused(err) })
	}
	return errors.As(err, new(Refusal))
}

// modify changes a record, and starts again if somebody else was faster.
func (a *Applier) modify(ctx context.Context, namespace string, change func(*autoscalingv1alpha1.AppliedResources) error) error {
	err := retry.RetryOnConflict(patience, func() error {
		record, err := a.record(ctx, namespace)
		if err != nil {
			return err
		}
		if err := change(record); err != nil {
			return err
		}
		if data, err := json.Marshal(record); err != nil || len(data) > maxRecord {
			return cmp.Or(refusal(err), Refuse("the namespace has too many changes"))
		}
		return a.save(ctx, record)
	})
	a.nudge()
	return err
}

func (a *Applier) forUs(clusterUID, namespace string) error {
	switch {
	case clusterUID != a.ClusterUID:
		return errors.New("the message is for another cluster")
	case !slices.Contains(a.Namespaces, namespace):
		return fmt.Errorf("the agent doesn't change pods in the namespace %.64q", namespace)
	}
	return nil
}

func checkRef(r *agentv1.WorkloadRef) error {
	switch {
	case !slices.Contains([]string{kindDeployment, kindStatefulSet, kindDaemonSet}, r.GetKind()):
		return fmt.Errorf("workloads of the kind %.64q can't be changed", r.GetKind())
	case len(r.GetName()) > maxName || len(validation.IsDNS1123Subdomain(r.GetName())) > 0:
		return errors.New("the name of the workload isn't valid, or too long")
	case r.GetUid() == "" || len(r.GetUid()) > 64:
		return errors.New("the message has no valid uid of the workload")
	}
	return nil
}

// errOtherValues means that a change can't be the one that is there with the same id.
var errOtherValues = errors.New("the change is there already, with other values")

// Apply stores a change, and answers before anything happens. When the answer got lost, the
// server asks again. An error then would say that the agent doesn't have the change, so there is
// none, whatever has happened since.
func (a *Applier) Apply(ctx context.Context, m *agentv1.ApplyChange) error {
	err := a.apply(ctx, m)
	if err == nil || errors.Is(err, errOtherValues) || a.forUs(m.GetClusterUid(), m.GetWorkload().GetNamespace()) != nil {
		return err
	}
	ref := m.GetWorkload()
	record, failed := a.record(ctx, ref.GetNamespace())
	if failed != nil {
		return fmt.Errorf("%s, and the agent can't find out if it has the change: %w", err, failed)
	}
	if e := record.Workloads[key(ref.GetKind(), ref.GetName())]; e.UID == ref.GetUid() && e.Change == m.GetChange() && e.Revision == m.GetRevision() && e.Change != "" {
		return nil
	}
	return err
}

// apply is Apply for a change that is new. The server isn't trusted more than necessary: all
// that can be checked here is checked again.
func (a *Applier) apply(ctx context.Context, m *agentv1.ApplyChange) error {
	ref := m.GetWorkload()
	if err := errors.Join(a.forUs(m.GetClusterUid(), ref.GetNamespace()), checkRef(ref)); err != nil {
		return refusal(err)
	}
	if p := a.problem(ref.GetNamespace()); p != nil && p.Reason == reasonUnknown {
		return errors.New(p.Message)
	} else if p != nil {
		return Refuse("%s", p.Message)
	}
	now := a.now()
	if err := checkTimes(m, now); err != nil {
		return refusal(err)
	}
	if !idPattern.MatchString(m.GetChange()) || m.GetRevision() <= 0 {
		return Refuse("the change has no valid id or revision")
	}
	w, err := a.workload(ctx, ref.GetKind(), ref.GetNamespace(), ref.GetName())
	if err != nil {
		return err
	}
	if w == nil || string(w.uid) != ref.GetUid() {
		return Refuse("the workload doesn't exist any more")
	}
	cs, err := a.containers(w, m.GetContainers())
	if err != nil {
		return refusal(err)
	}
	entry := autoscalingv1alpha1.AppliedWorkload{
		UID: ref.GetUid(), Change: m.GetChange(), Revision: m.GetRevision(),
		Phase: autoscalingv1alpha1.AppliedChecking, Since: metav1.NewTime(now), StartBefore: metav1.NewTime(m.GetStartBefore().AsTime()),
		Containers: cs, Automatic: m.GetAutomatic(), Untried: true,
	}
	if o, err := a.readObstacle(ctx, w, &entry); err != nil {
		return err
	} else if o != nil {
		return Refuse("%s", o.message)
	}
	if why := w.needsNewPods(cs); why != "" && a.onlyRunning() {
		return Refuse("%s", why)
	}
	return a.modify(ctx, ref.GetNamespace(), func(r *autoscalingv1alpha1.AppliedResources) error {
		switch {
		case r.Stopped:
			return Refuse("all changes in this namespace are stopped")
		case r.Paused:
			return Refuse("all changes in this namespace are paused")
		}
		old, exists := r.Workloads[w.key()]
		switch {
		case !exists && len(r.Workloads) >= maxWorkloads:
			return Refuse("the namespace already has %d changed workloads", maxWorkloads)
		case !exists:
		case old.Change == entry.Change && old.Revision == entry.Revision:
			return refusal(repeated(&old, &entry))
		default:
			if err := replace(&old, &entry, a.timing.watch); err != nil {
				return refusal(err)
			}
		}
		if r.Workloads == nil {
			r.Workloads = map[string]autoscalingv1alpha1.AppliedWorkload{}
		}
		r.Workloads[w.key()] = *entry.DeepCopy()
		return nil
	})
}

func checkTimes(m *agentv1.ApplyChange, now time.Time) error {
	if m.GetSentAt().CheckValid() != nil || m.GetStartBefore().CheckValid() != nil {
		return errors.New("the message has no valid times")
	}
	before := m.GetStartBefore().AsTime()
	switch d := now.Sub(m.GetSentAt().AsTime()); {
	case d.Abs() > maxClockDifference:
		return fmt.Errorf("the message is from %s ago: it is too old, or a clock is wrong", d.Round(time.Second))
	case !before.After(now):
		return errors.New("the time in which the change could begin is over")
	case before.Sub(now) > maxStartBefore+maxClockDifference:
		return fmt.Errorf("a change has to begin within %s", maxStartBefore)
	}
	return nil
}

// containers checks the values of a change against the workload and the limits.
func (a *Applier) containers(w *workload, changes []*agentv1.ContainerChange) (containers, error) {
	if len(changes) == 0 || len(changes) > maxContainers {
		return nil, fmt.Errorf("a change has to be for 1 to %d containers", maxContainers)
	}
	out := containers{}
	var errs []error
	for _, c := range changes {
		name := c.GetName()
		live, ok := templateValues(&w.template, name)
		if _, twice := out[name]; !ok || twice {
			return nil, fmt.Errorf("the workload has no container %.64q, or it is there twice", name)
		}
		template, err1 := parse(c.GetTemplate())
		from, err2 := parse(c.GetFrom())
		to, err3 := parse(c.GetTo())
		if err := errors.Join(err1, err2, err3); err != nil {
			errs = append(errs, fmt.Errorf("container %s: %w", name, err))
			continue
		}
		if !equal(template, live) {
			errs = append(errs, fmt.Errorf("container %s: the workload has other values now: %s", name, text(live)))
			continue
		}
		template = podvalues.Defaulted(live, w.ranges)
		// Nobody has approved what isn't in the message, so nothing is added to it.
		if missing := podvalues.Missing(to, template); len(missing) > 0 {
			errs = append(errs, fmt.Errorf("container %s: pods get a value that the change doesn't name: %s", name, strings.Join(missing, ", ")))
			continue
		}
		if err := a.Limits.Check(from, to); err != nil {
			errs = append(errs, fmt.Errorf("container %s: %w", name, err))
		}
		out[name] = autoscalingv1alpha1.AppliedContainer{Template: template, From: from, To: to}
	}
	return out, errors.Join(errs...)
}

// repeated is the answer to a change that is there already.
func repeated(old, entry *autoscalingv1alpha1.AppliedWorkload) error {
	if old.Phase != autoscalingv1alpha1.AppliedUndoing && old.Phase != autoscalingv1alpha1.AppliedUndone && !sameContainers(old.Containers, entry.Containers) {
		return errOtherValues
	}
	return nil
}

// replace prepares a change that comes after another one of the same workload. New pods
// keep getting the values from before until the new ones have been tried, and what goes
// wrong with those still counts for as long as it would have.
func replace(old, entry *autoscalingv1alpha1.AppliedWorkload, watch time.Duration) error {
	switch {
	case entry.Revision <= old.Revision:
		return fmt.Errorf("the workload has a change with the revision %d already", old.Revision)
	case !final(old.Phase) && old.Phase != autoscalingv1alpha1.AppliedWaiting && old.Phase != autoscalingv1alpha1.AppliedWatching:
		return fmt.Errorf("the change %s of the workload isn't finished", old.Change)
	case old.UID != entry.UID:
		return nil
	}
	carry := old.Active
	for name, o := range old.Containers {
		c, ok := entry.Containers[name]
		if !ok {
			if old.Active {
				return fmt.Errorf("the change has to include the container %s, which has other values than the workload", name)
			}
			continue
		}
		carry = carry && equal(c.Template, o.Template)
		c.Earlier = remember(o.Earlier, o.From, o.To)
		entry.Containers[name] = c
	}
	if !carry {
		return nil
	}
	entry.Active, entry.PodRevision = true, old.PodRevision
	entry.EarlierChange, entry.EarlierUntil = old.EarlierChange, watchedUntil(old, entry.Since.Time, watch)
	if old.ActiveAt != nil && old.Phase != autoscalingv1alpha1.AppliedUndone {
		entry.EarlierChange = old.Change
	}
	for name, c := range entry.Containers {
		c.NewPods = cmp.Or(old.Containers[name].NewPods, &c.Template).DeepCopy()
		entry.Containers[name] = c
	}
	return nil
}

// watchedUntil is how long anything that goes wrong counts against the values of a change.
func watchedUntil(e *autoscalingv1alpha1.AppliedWorkload, now time.Time, watch time.Duration) *metav1.Time {
	until := now
	switch {
	case e.EarlierUntil != nil && e.EarlierUntil.After(until):
		until = e.EarlierUntil.Time
	case e.StartedAt == nil || e.Phase == autoscalingv1alpha1.AppliedUndone:
		return nil
	}
	if e.StartedAt != nil && e.Phase != autoscalingv1alpha1.AppliedUndone {
		from := now // Not all pods have the values yet.
		if e.RolledOutAt != nil {
			from = e.RolledOutAt.Time
		}
		until = latest(until, from.Add(watch))
	}
	return new(metav1.NewTime(until))
}

// Undo takes a change back.
func (a *Applier) Undo(ctx context.Context, m *agentv1.UndoChange) error {
	ref := m.GetWorkload()
	if err := errors.Join(a.forUs(m.GetClusterUid(), ref.GetNamespace()), checkRef(ref)); err != nil {
		return refusal(err)
	}
	return a.modify(ctx, ref.GetNamespace(), func(r *autoscalingv1alpha1.AppliedResources) error {
		k := key(ref.GetKind(), ref.GetName())
		e, ok := r.Workloads[k]
		if !ok || m.GetChange() == "" || e.Change != m.GetChange() && e.EarlierChange != m.GetChange() || e.UID != ref.GetUid() {
			return Refuse("the workload has no such change")
		}
		undo(&e, m.GetOnlyMore(), cmp.Or(short(m.GetMessage()), "The change was undone."), a.now())
		r.Workloads[k] = e
		return nil
	})
}

func short(s string) string {
	if r := []rune(s); len(r) > maxMessage {
		return string(r[:maxMessage])
	}
	return s
}

func undo(e *autoscalingv1alpha1.AppliedWorkload, onlyMore bool, message string, now time.Time) {
	switch e.Phase {
	case autoscalingv1alpha1.AppliedSuperseded:
		return // The workload has its own values.
	case autoscalingv1alpha1.AppliedUndoing, autoscalingv1alpha1.AppliedUndone:
		if !e.OnlyMore || onlyMore && !hasLess(e) {
			return // It is done, or going on.
		}
	}
	reason := reasonPersonUndo
	if onlyMore {
		reason = reasonServerUndo
	}
	// Without a pod that has other values than the workload, there is nothing to do.
	began := e.StartedAt != nil || e.Active
	takeBack(e, onlyMore, true, false)
	e.Phase, e.Since, e.Reason, e.Message = autoscalingv1alpha1.AppliedUndoing, metav1.NewTime(now), reason, message
	if !began {
		e.Phase = autoscalingv1alpha1.AppliedUndone
	}
}

// hasLess reports whether new pods still get less than the workload has.
func hasLess(e *autoscalingv1alpha1.AppliedWorkload) bool {
	for _, c := range e.Containers {
		if c.NewPods != nil && lower(*c.NewPods, c.Template) {
			return true
		}
	}
	return false
}

// Brake pauses, stops, or lets changes go on.
func (a *Applier) Brake(ctx context.Context, m *agentv1.SetBrake) error {
	namespaces := []string{m.GetNamespace()}
	if m.GetNamespace() == "" {
		namespaces = a.Namespaces
	}
	if err := a.forUs(m.GetClusterUid(), namespaces[0]); err != nil {
		return refusal(err)
	}
	if !idPattern.MatchString(m.GetBrakeId()) || m.GetBrakeId() == pausedByAgent {
		return Refuse("the message has no valid id")
	}
	set := map[agentv1.Brake]func(*autoscalingv1alpha1.AppliedResources){
		agentv1.Brake_BRAKE_NONE: func(r *autoscalingv1alpha1.AppliedResources) {
			r.Paused, r.PausedBy, r.AgentPaused, r.UndoneAt = false, "", false, nil
		},
		agentv1.Brake_BRAKE_PAUSE: func(r *autoscalingv1alpha1.AppliedResources) {
			// One that was ended in the cluster can have left it there.
			r.Paused, r.PausedBy, r.AgentPaused = true, m.GetBrakeId(), r.Paused && r.AgentPaused
		},
		agentv1.Brake_BRAKE_STOP: func(r *autoscalingv1alpha1.AppliedResources) {
			if !r.Stopped {
				r.Stopped, r.StoppedBy = true, m.GetBrakeId()
			}
		},
	}[m.GetBrake()]
	if set == nil {
		return Refuse("the agent doesn't know what to do")
	}
	errs := make([]error, len(namespaces))
	var wg sync.WaitGroup
	for i, namespace := range namespaces {
		wg.Go(func() {
			err := a.modify(ctx, namespace, func(r *autoscalingv1alpha1.AppliedResources) error {
				if m.GetRevision() < r.BrakeRevision {
					return Refuse("the server has decided something else since")
				}
				r.BrakeRevision, errs[i] = m.GetRevision(), nil
				if m.GetBrake() != agentv1.Brake_BRAKE_STOP && r.StoppedBy != "" {
					r.Stopped, r.StoppedBy = false, ""
				}
				set(r)
				if m.GetBrake() != agentv1.Brake_BRAKE_STOP && r.Stopped {
					errs[i] = Refuse("%s: somebody has stopped the changes in the cluster, and only they can end that", namespace)
				}
				return nil
			})
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", namespace, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
