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

package troubleshoot

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/redact"
)

// Confidence is how much speaks for a cause. No cause is certain.
type Confidence string

// Likely needs something that went wrong in the workload itself, and what came before it.
// Possible is only near in time, or a hint.
const (
	Likely   Confidence = "likely"
	Possible Confidence = "possible"
	Unknown  Confidence = "unknown"
)

// CauseKind is what a cause is about.
type CauseKind string

// The kinds of causes.
const (
	OutOfMemory   CauseKind = "outOfMemory"
	Rollout       CauseKind = "rollout"
	Settings      CauseKind = "settings"
	PodsFail      CauseKind = "podsFail"
	CPUThrottling CauseKind = "cpuThrottling"
	SartorChange  CauseKind = "sartorChange"
)

// Cause is what fixed rules make of the evidence.
type Cause struct {
	Confidence Confidence
	// Kind is empty when the cause is unknown.
	Kind    CauseKind
	Summary string
	// Reasons say what speaks for it, and Missing what couldn't be looked at.
	Reasons, Missing []string
	// Change is the id of the recorded change that it is about, and SartorChange that of the
	// change that Sartor made without Git. They can be empty.
	Change, SartorChange string
}

const (
	// near is how long before the start a change is close enough to matter.
	near = 30 * time.Minute
	// late is how much later than the start a change can be, because no clock is exact.
	// More than that, and what people do about the alert would look like its cause.
	late = 15 * time.Second
	// stale is how long before the start an OOM kill is too old to be more than a hint.
	stale = 10 * time.Minute
	// rounded is how much later than an OOM kill the time can be that metrics have for it,
	// if they only know the interval.
	rounded = 5 * time.Minute
	// startsWithin is how much later than the start something can still belong to it.
	startsWithin = time.Minute
	// rightAfter is how long after a rollout a failure still clearly belongs to it.
	rightAfter = 5 * time.Minute
	// throttled is the share of time from which on throttling is worth a mention.
	throttled = 25.0
	// maxFailures is how many kinds of failures are reasons for a cause.
	maxFailures = 3
)

// completed is the reason of a rollout that came to its end.
const completed = "Completed"

// firstRevision is that of a workload that was just created.
const firstRevision = "1"

const (
	backOff          = "BackOff"
	crashLoop        = "CrashLoopBackOff"
	failedScheduling = "FailedScheduling"
)

// failures are the reasons of warnings that say that pods don't run as they should.
var failures = map[string]string{
	backOff: "containers fail again and again", crashLoop: "containers fail again and again",
	"Failed": "containers can't start", "ErrImagePull": "an image can't be pulled", "ImagePullBackOff": "an image can't be pulled",
	"InspectFailed": "an image can't be used", "ErrImageNeverPull": "an image isn't there",
	"Unhealthy": "probes fail", "ProbeError": "probes fail", failedScheduling: "pods have no node to run on",
	"FailedMount": "a volume can't be mounted", "FailedAttachVolume": "a volume can't be attached",
	"FailedCreate": "pods can't be created", "FailedCreatePodSandBox": "pods can't be started", "Evicted": "pods were evicted",
	"FailedPostStartHook": "containers can't start", "ProgressDeadlineExceeded": "a rollout doesn't come to an end",
}

// failsAgain tells whether a warning says that a container didn't stay up.
func failsAgain(c *clusterchanges.Change) bool {
	return c.Reason == backOff || c.Reason == crashLoop
}

type rules struct {
	a *subject
	e *Evidence
	// all are the changes that can be the cause, and what failed.
	all []*clusterchanges.Change
	// trigger is the change that can be the cause, and failing what went wrong after it.
	trigger *clusterchanges.Change
	failing []clusterchanges.Change
	// during is a change that came when pods already failed.
	during *clusterchanges.Change
	// twice is true when pods also failed after a later change than trigger.
	twice bool
	// throttled is the container that was slowed down most, once throttling was asked.
	throttled string
}

// causes tells whether something at that time can have caused the alert, and isn't too old.
func (a *subject) causes(at time.Time) bool {
	return !at.Before(a.started.Add(-stale)) && !at.After(a.started.Add(startsWithin))
}

// isRounded tells whether a time from metrics is only the end of an interval. Those end at
// full 5 minutes, and an exact time is hardly ever one of these.
func isRounded(at time.Time) bool { return at.Equal(at.Truncate(rounded)) }

// causesRounded is causes for a time from metrics, which can be too late.
func (a *subject) causesRounded(at time.Time) bool {
	return a.causes(at) || isRounded(at) && at.After(a.started) && a.causes(at.Add(-rounded))
}

// assess returns the likely cause of an alert. It never says that all is well.
func assess(a *subject, e *Evidence) Cause {
	r := &rules{a: a, e: e, all: everything(a, e)}
	r.failing = r.failures()
	// before returns the change nearest before a time.
	before := func(at time.Time) (t *clusterchanges.Change) {
		for _, c := range r.all {
			if since := c.At.Sub(a.started); since >= -near && since <= late && !c.At.After(at) && r.triggers(c) && (t == nil || better(c, t)) {
				t = c
			}
		}
		return t
	}
	last := before(a.started.Add(late))
	r.trigger = last
	if len(r.failing) > 0 {
		wentOn := last != nil && r.failing[len(r.failing)-1].At.After(last.At)
		// What failed before a change doesn't come from it.
		switch first := before(r.failing[0].At); {
		case first != nil:
			r.trigger, r.twice = first, wentOn && last.At.Sub(first.At) > time.Minute && last.ChangeID != first.ChangeID
		case wentOn:
			r.trigger, r.during = nil, last
		case last != nil:
			r.failing = nil
		}
	}
	var best *Cause
	for _, rule := range []func() *Cause{r.memory, r.failed, r.near, r.throttling, r.ownChange} {
		if c := rule(); c != nil && (best == nil || best.Confidence != Likely && c.Confidence == Likely) {
			best = c
		}
	}
	if best != nil {
		if best.Kind != OutOfMemory && r.a.aboutKill() {
			best.Reasons = append(best.Reasons, saysKill)
		}
		if a.aroundEnd {
			best.Confidence = Possible // Nobody knows what was before the alert.
		}
		best.Missing = r.missing()
		return *best
	}
	c := Cause{Confidence: Unknown, Summary: "Sartor found nothing that explains it", Missing: r.missing()}
	switch {
	case a.name == "":
		c.Summary, c.Missing = "The alert isn't about a workload that Sartor knows, so it didn't look for a cause", nil
	case e.Changes.Status == Pending:
		c.Summary = "Sartor is still looking for a cause"
	}
	return c
}

// failures returns what went wrong, in its order. A rollout that was completed later ended it.
func (r *rules) failures() (out []clusterchanges.Change) {
	var well time.Time
	for i := range r.e.Changes.Items {
		c := &r.e.Changes.Items[i]
		if c.Kind == clusterchanges.Rollout && c.Reason == completed && !c.At.After(r.a.started) && c.At.After(well) {
			well = c.At
		}
	}
	recent := false
	for i := range r.e.Changes.Items {
		c := &r.e.Changes.Items[i]
		if failures[c.Reason] != "" && (c.Kind == clusterchanges.KubernetesEvent || c.Kind == clusterchanges.Rollout) && c.At.After(well) {
			out, recent = append(out, *c), recent || c.At.Sub(r.a.started) >= -near
		}
	}
	if !recent {
		return nil
	}
	slices.SortStableFunc(out, func(x, y clusterchanges.Change) int { return x.At.Compare(y.At) })
	return out
}

// triggers tells whether a change can make a workload behave in another way.
func (r *rules) triggers(c *clusterchanges.Change) bool {
	switch c.Kind {
	case clusterchanges.Rollout:
		return c.Reason != completed && failures[c.Reason] == ""
	case clusterchanges.Spec, clusterchanges.Config, clusterchanges.OOMPatch:
		return true
	case appliedStep:
		return r.appliedCan(c) && r.byItself(c)
	}
	return false
}

// better prefers the settings that were changed to the rollout that they started, because
// they say more, and else the later change.
func better(c, than *clusterchanges.Change) bool {
	if apart := c.At.Sub(than.At); apart.Abs() < time.Minute {
		return len(c.Fields) > 0 && c.Kind == clusterchanges.Spec && !onlyReplicas(c) && than.Kind != clusterchanges.Spec
	}
	return c.At.After(than.At)
}

func onlyReplicas(c *clusterchanges.Change) bool {
	return !slices.ContainsFunc(c.Fields, func(f clusterchanges.Field) bool { return f.Path != "spec.replicas" })
}

// onlyScales tells whether a change is only about the number of pods.
func onlyScales(c *clusterchanges.Change) bool {
	return c.Object.Kind == "HorizontalPodAutoscaler" || c.Object.Kind == "ScaledObject" || onlyReplicas(c) && len(c.Fields) > 0 && c.Kind == clusterchanges.Spec
}

// killed finds the container that was killed because of its memory nearest to the start.
// exact is false when metrics only know the interval. patched is the recorded change with which
// the agent raised its memory.
func (r *rules) killed() (name string, at time.Time, exact bool, patched string) {
	consider := func(container string, when *time.Time) {
		if when == nil || when.Before(r.a.started.Add(-near)) || when.After(r.a.started.Add(around)) {
			return
		}
		can, could := r.a.causesRounded(*when), r.a.causesRounded(at)
		if at.IsZero() || can && !could || can == could && when.Sub(r.a.started).Abs() < at.Sub(r.a.started).Abs() {
			name, at = container, *when
		}
	}
	for _, c := range r.e.Usage.Containers {
		consider(c.Container, c.LastOOMKill)
		consider(c.Container, c.KilledBefore)
	}
	for _, c := range r.e.Sizing.Containers {
		if c.Signals != nil && c.Signals.LastOOMKill != nil {
			consider(c.Container, &c.Signals.LastOOMKill.Time)
		}
	}
	for i := range r.e.Changes.Items {
		if c := &r.e.Changes.Items[i]; c.Kind == clusterchanges.OOMPatch && c.At.Sub(r.a.started) >= -near && len(c.Fields) > 0 {
			container, _ := fieldOf(c.Fields[0].Path)
			consider(container, &c.At)
			exact = exact || at.Equal(c.At)
			patched = c.ChangeID
		}
	}
	exact = exact || !isRounded(at)
	if warned := r.warnedOf(at); !exact && !at.IsZero() && warned != nil {
		at, exact = *warned, true
	}
	return name, at, exact, patched
}

// memory is about a container that was killed because it had no more memory.
func (r *rules) memory() *Cause {
	name, at, exact, patched := r.killed()
	old := at.Before(r.a.started.Add(-stale))
	if at.IsZero() || old && r.trigger != nil && r.trigger.At.After(at) {
		return r.toldMemory()
	}
	when, can := r.a.aroundTime(at), r.a.causesRounded(at)
	if exact {
		when, can = r.a.apart(at), r.a.causes(at)
	}
	if told := r.toldMemory(); (old || !can) && told != nil && told.Confidence == Likely {
		return told // Metrics only have the last kill, and this is about an earlier one.
	}
	c := &Cause{
		Confidence: Likely, Kind: OutOfMemory,
		Summary: "The container " + name + " needed more memory than its limit and was killed",
		Reasons: []string{"It was killed " + when}, Change: patched,
	}
	if old {
		c.Confidence = Possible
		c.Reasons = append(c.Reasons, "That is a while before, so the alert can have another cause")
	} else if !can {
		c.Confidence = Possible
		c.Reasons = append(c.Reasons, "That is after the "+r.a.edge()+", so the alert can have another cause")
	}
	if r.a.aboutKill() {
		c.Reasons = append(c.Reasons, saysKill)
	}
	c.Reasons = append(c.Reasons, r.kills(name)...)
	r.addLimits(c, name, at)
	return c
}

// warnedOf returns when Kubernetes warned about the kill that metrics have at a rounded time.
func (r *rules) warnedOf(at time.Time) (found *time.Time) {
	for i := range r.e.Changes.Items {
		x := &r.e.Changes.Items[i]
		if !warnsOfKill(x) || x.At.Before(at.Add(-rounded-time.Minute)) || x.At.After(at.Add(time.Minute)) {
			continue
		}
		if found == nil || x.At.Sub(r.a.started).Abs() < found.Sub(r.a.started).Abs() {
			found = &x.At
		}
	}
	return found
}

func warnsOfKill(c *clusterchanges.Change) bool {
	return c.Kind == clusterchanges.KubernetesEvent && killRE.MatchString(c.Reason+" "+c.Message)
}

// aroundTime is apart for a rounded time, and doesn't tell more than is known.
func (a *subject) aroundTime(at time.Time) string {
	first, last := a.started.Sub(at), a.started.Sub(at.Add(-rounded))
	switch {
	case first >= time.Minute:
		return fmt.Sprintf("about %d to %d minutes before %s", int(first.Minutes()), int(last.Minutes()), a.point())
	case last >= -startsWithin:
		return "around the " + a.edge() + " of the alert. The metrics know the time only to within " + plural(int(rounded.Minutes()), "minute")
	}
	return fmt.Sprintf("about %d to %d minutes after %s", int(-last.Minutes()), int(-first.Minutes()), a.point())
}

// saysKill is a reason for a cause when the alert itself is about such a kill.
const saysKill = "The alert itself says that a container was killed because it ran out of memory"

// killRE finds the words for such a kill. That memory is only short isn't one.
var killRE = regexp.MustCompile(`(?:OOM|Oom|\b[Oo]om)[ _-]?[Kk]ill|(?i:\bran out of memory|out[ _-]?of[ _-]?memory[ _-]?kill)`)

// aboutKill tells whether the name of the alert or its title says that a container was
// killed because of its memory.
func (a *subject) aboutKill() bool {
	return killRE.MatchString(a.title) || slices.ContainsFunc(a.rules, killRE.MatchString)
}

// toldMemory is about such a kill that the metrics don't have, but the alert or a recorded
// warning does.
func (r *rules) toldMemory() *Cause {
	var reasons []string
	if r.a.aboutKill() {
		reasons = append(reasons, saysKill)
	}
	failing, warned := "", false
	for i := range r.e.Changes.Items {
		x := &r.e.Changes.Items[i]
		if x.Kind != clusterchanges.KubernetesEvent || !r.a.causes(x.At) {
			continue
		}
		switch text := describe(x) + ", " + r.a.apart(x.At); {
		case warnsOfKill(x):
			if !warned {
				reasons, warned = append(reasons, "Kubernetes warned about it: "+text), true
			}
		case failing == "" && failsAgain(x):
			failing = text
		}
	}
	if len(reasons) == 0 {
		return nil
	}
	none := len(r.e.Usage.Containers) > 0
	for _, c := range r.e.Usage.Containers {
		none = none && c.OOMKills != nil && *c.OOMKills == 0
	}
	c := &Cause{Confidence: Possible, Kind: OutOfMemory, Summary: "A container needed more memory than its limit and was killed", Reasons: reasons}
	name := r.container()
	if name != "" {
		c.Summary = "The container " + name + " needed more memory than its limit and was killed"
	}
	if failing != "" {
		c.Reasons = append(c.Reasons, failing)
	}
	c.Reasons = append(c.Reasons, r.kills(name)...)
	if n := r.restarts(); n > 0 {
		c.Reasons = append(c.Reasons, r.restartedText(n))
	}
	switch {
	case none:
		c.Reasons = append(c.Reasons, "The metrics have no such kill in the hour before "+r.a.point()+", so it can be older")
	case failing != "" || warned:
		c.Confidence = Likely
	default:
		c.Reasons = append(c.Reasons, "It isn't known when that was")
	}
	if t := r.trigger; t != nil {
		c.refer(t)
		c.Reasons = append(c.Reasons, describe(t)+" "+r.a.apart(t.At)+r.bySartor(t))
	}
	r.addLimits(c, name, r.a.started)
	return c
}

// kills says how often a container was killed, or all of them when the name is empty.
func (r *rules) kills(name string) []string {
	n, atLeast := int32(0), false
	for _, c := range r.e.Usage.Containers {
		if c.OOMKills != nil && (name == "" || c.Container == name) {
			n, atLeast = n+*c.OOMKills, atLeast || c.OOMKillsAtLeast
		}
	}
	if n == 0 || n == 1 && !atLeast {
		return nil // The kill itself is a reason already.
	}
	return []string{"The metrics have " + killsText(n, atLeast) + " around " + r.a.point()}
}

func killsText(n int32, atLeast bool) string {
	if atLeast {
		return "at least " + plural(int(n), "such kill")
	}
	return plural(int(n), "such kill")
}

// container is the one that the alert is about, or empty. Labels can also name the exporter
// that the numbers come from, so it has to be one of the workload.
func (r *rules) container() string {
	var found []string
	for _, name := range r.a.containers {
		if slices.ContainsFunc(r.e.Usage.Containers, func(c ContainerUsage) bool { return c.Container == name }) ||
			slices.ContainsFunc(r.e.Sizing.Containers, func(c ContainerSizing) bool { return c.Container == name }) {
			found = append(found, name)
		}
	}
	if len(found) != 1 {
		return ""
	}
	return found[0]
}

// addLimits says what the memory limit of a container is, and whether it was lowered before.
func (r *rules) addLimits(c *Cause, name string, at time.Time) {
	if name == "" {
		return
	}
	c.Reasons = append(c.Reasons, r.limits(name)...)
	var last *clusterchanges.Change
	for _, x := range r.all {
		if x.At.After(at) || !changes(x, name, memoryLimit) || x.Kind == appliedStep && r.endedBefore(x, at) {
			continue
		}
		if last == nil || x.At.After(last.At) {
			last = x
		}
	}
	if last == nil || !givesLessOf(last, name, memoryLimit) {
		return
	}
	by := r.bySartor(last)
	if last.Kind == appliedStep {
		by = ", by Sartor without Git"
	}
	c.refer(last)
	c.Reasons = append(c.Reasons, "Its memory limit was lowered "+r.a.apart(last.At)+by)
}

// limits says what the memory limit of a container is, and what it should be.
func (r *rules) limits(name string) (reasons []string) {
	for _, s := range r.e.Sizing.Containers {
		if s.Container != name {
			continue
		}
		limit := s.Current.Limits
		if limit != nil && limit.Memory != nil {
			reasons = append(reasons, "Its memory limit was "+limit.Memory.String()+" at the last analysis")
		}
		if more := s.Recommended.Limits; more != nil && more.Memory != nil && limit != nil && limit.Memory != nil && more.Memory.Cmp(*limit.Memory) > 0 {
			reasons = append(reasons, "Sartor recommends a memory limit of "+more.Memory.String())
		}
	}
	return reasons
}

// changes tells whether a container had something else of something before.
func changes(c *clusterchanges.Change, container, what string) bool {
	return slices.ContainsFunc(c.Fields, func(f clusterchanges.Field) bool {
		of, field := fieldOf(f.Path)
		return of == container && field == what && f.Before != nil && (f.After == nil || *f.After != *f.Before)
	})
}

// givesLessOf tells whether a container got less of something that it had before.
func givesLessOf(c *clusterchanges.Change, container, what string) bool {
	return slices.ContainsFunc(c.Fields, func(f clusterchanges.Field) bool {
		of, field := fieldOf(f.Path)
		return of == container && field == what && f.Before != nil && f.After != nil && lessOf(&f)
	})
}

// restarts is how often containers were started again around the alert, as far as that is known.
func (r *rules) restarts() (n int) {
	for _, c := range r.e.Usage.Containers {
		if c.Restarts != nil {
			n += int(*c.Restarts)
		}
	}
	return n
}

func (r *rules) restartedText(n int) string {
	return "Containers were restarted at least " + times(n) + " around " + r.a.point()
}

// failed is about pods that don't run, with the change before that if there is one.
func (r *rules) failed() *Cause {
	restarts := r.restarts()
	if len(r.failing) == 0 && (restarts == 0 || r.trigger == nil) {
		return nil
	}
	var reasons []string
	told := map[string]bool{}
	for i := range r.failing {
		f := &r.failing[i]
		what := failures[f.Reason]
		if told[what] {
			continue
		}
		if told[what] = true; len(told) > maxFailures {
			continue
		}
		text := upper(what) + ", first seen " + r.a.apart(f.At)
		if m := firstLine(f.Message); m != "" {
			text += ": " + m
		}
		reasons = append(reasons, text)
	}
	if more := len(told) - maxFailures; more > 0 {
		reasons = append(reasons, plural(more, "other thing")+" went wrong as well")
	}
	if restarts > 0 {
		reasons = append(reasons, r.restartedText(restarts))
	}
	t := r.trigger
	if t == nil {
		if r.during != nil {
			reasons = append(reasons, describe(r.during)+" "+r.a.apart(r.during.At)+", but pods already failed before that")
		}
		return &Cause{
			Confidence: Possible, Kind: PodsFail, Summary: "Pods of the workload don't run as they should: " + failures[r.failing[0].Reason],
			Reasons: reasons, Change: r.failing[0].ChangeID,
		}
	}
	c := r.about(t)
	c.Reasons = append(c.Reasons, reasons...)
	switch {
	case len(r.failing) == 0:
		// Restarts are counted from an hour before, so some can be older than the change.
		c.Reasons = append(c.Reasons, "It isn't known whether they came after the change")
	case r.failing[0].At.After(r.a.started.Add(startsWithin)):
		c.Reasons = append(c.Reasons, "That began only after "+r.a.point())
	case r.twice:
		c.Reasons = append(c.Reasons, "Something else was changed later, and pods also failed after that")
	case r.gapAfter(t):
		c.Reasons = append(c.Reasons, "Between the change and the failure something else can have changed, which wasn't recorded")
	case t.Kind == appliedStep && r.endedBefore(t, r.failing[0].At):
		c.Reasons = append(c.Reasons, "That was before anything failed")
	case r.besides(t) != nil:
		// That is a reason already, and nothing tells which of them it was.
	case t.Kind == clusterchanges.Config && !r.restarted(t):
		c.Reasons = append(c.Reasons, "Most containers read a ConfigMap only when they start, and nothing shows that one was started in between")
	case onlyScales(t):
		// More pods hardly fail.
	default:
		c.Confidence = Likely
	}
	return c
}

// restarted tells whether containers were started between a change and the first failure.
func (r *rules) restarted(t *clusterchanges.Change) bool {
	first := &r.failing[0]
	return failsAgain(first) || slices.ContainsFunc(r.e.Changes.Items, func(c clusterchanges.Change) bool {
		return first.Reason != failedScheduling && c.Kind == clusterchanges.Rollout && c.At.After(t.At) && c.At.Before(first.At)
	})
}

// gapAfter tells whether something other than warnings and nodes can be missing between a
// change and the first failure.
func (r *rules) gapAfter(t *clusterchanges.Change) bool {
	until, brokeItself := r.failing[0].At, r.brokeItself(t)
	return slices.ContainsFunc(r.e.Changes.Gaps, func(g clusterchanges.Gap) bool {
		if g.From != nil && !g.From.Before(until) || g.To != nil && !g.To.After(t.At) {
			return false
		}
		// ConfigMaps aren't recorded by default, so without this nothing would ever be likely.
		if g.Reason == clusterchanges.Off && len(g.Kinds) == 1 && g.Kinds[0] == clusterchanges.Config && brokeItself {
			return false
		}
		return len(g.Kinds) == 0 || slices.ContainsFunc(g.Kinds, func(k clusterchanges.Kind) bool {
			return k == clusterchanges.Spec || k == clusterchanges.Rollout || k == clusterchanges.Config
		})
	})
}

// brokeItself tells whether a change of the containers of the workload was rolled out, and the
// first failure came right after that. A restart alone isn't such a change, because it is also
// how containers get another ConfigMap.
func (r *rules) brokeItself(t *clusterchanges.Change) bool {
	first := r.failing[0].At
	own := func(c *clusterchanges.Change) bool {
		w := r.a.workload()
		return c.Object == agentlink.Key{Group: w.Group, Kind: w.Kind, Namespace: w.Namespace, Name: w.Name}
	}
	if since := first.Sub(t.At); t.Kind == appliedStep {
		return since <= rightAfter // Running pods get it without a rollout.
	}
	return own(t) && slices.ContainsFunc(t.Fields, func(f clusterchanges.Field) bool {
		if !strings.HasPrefix(f.Path, "spec.template.spec.") {
			return false
		}
		if t.Kind == clusterchanges.Rollout {
			// It has all images, also those that stay, and what was before isn't always known.
			return f.Before != nil && f.After != nil && *f.Before != *f.After
		}
		return true
	}) && slices.ContainsFunc(r.e.Changes.Items, func(c clusterchanges.Change) bool {
		since := first.Sub(c.At)
		// Only the rollout of this change counts, and not that of a later restart.
		return c.Kind == clusterchanges.Rollout && r.triggers(&c) && own(&c) && c.At.Sub(t.At).Abs() < time.Minute && since >= -time.Minute && since <= rightAfter
	})
}

// near is about a change shortly before, without anything that shows what it did.
func (r *rules) near() *Cause {
	if r.trigger == nil {
		return nil
	}
	c := r.about(r.trigger)
	if t := r.throttling(); t != nil && givesLessOf(r.trigger, r.throttled, cpuLimit) {
		c.Reasons = append(c.Reasons, t.Summary)
		c.Reasons = append(c.Reasons, t.Reasons...)
		return c
	}
	c.Reasons = append(c.Reasons, "Nothing else shows that the alert comes from it")
	return c
}

// about returns a possible cause for a change.
func (r *rules) about(t *clusterchanges.Change) *Cause {
	c := &Cause{Confidence: Possible, Kind: Settings, Summary: describe(t) + " " + r.a.apart(t.At) + r.bySartor(t)}
	c.refer(t)
	if t.Kind == appliedStep {
		c.Kind = SartorChange
		if u := r.undone(t); u != nil && u != t {
			c.Reasons = append(c.Reasons, "It was undone "+r.a.apart(u.At))
		} else if end, ok := r.e.Sartor.Ended[t.ChangeID]; ok {
			c.Reasons = append(c.Reasons, "The workload itself got other values "+r.a.apart(end))
		}
	} else if t.Kind == clusterchanges.Rollout || slices.ContainsFunc(t.Fields, func(f clusterchanges.Field) bool { _, field := fieldOf(f.Path); return field == "image" }) {
		c.Kind = Rollout
	}
	if n := len(r.others(t)); n > 0 {
		c.Reasons = append(c.Reasons, plural(n, "other change")+" in the "+strconv.Itoa(int(near.Minutes()))+" minutes before "+r.a.point())
	}
	if x := r.besides(t); x != nil {
		c.refer(x)
		c.Reasons = append(c.Reasons, "It can come from this as well: "+describe(x)+" "+r.a.apart(x.At))
	}
	return c
}

// others are more changes that could be the cause as well.
func (r *rules) others(t *clusterchanges.Change) (out []*clusterchanges.Change) {
	for _, c := range r.all {
		since := c.At.Sub(r.a.started)
		if c.ChangeID == t.ChangeID || !r.triggers(c) || since < -near || since > late {
			continue
		}
		// The settings and the rollout that they start are one change, and so are the steps of one
		// without Git.
		if (c.Kind == appliedStep) == (t.Kind == appliedStep) && c.At.Sub(t.At).Abs() <= time.Minute ||
			slices.ContainsFunc(out, func(o *clusterchanges.Change) bool {
				return o.ChangeID == c.ChangeID || c.Kind != appliedStep && o.Object == c.Object && o.Kind != c.Kind && c.At.Sub(o.At).Abs() <= time.Minute
			}) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// bySartor names the pull request that a change comes from, if it is that.
func (r *rules) bySartor(c *clusterchanges.Change) string {
	resources := c.Kind != appliedStep && slices.ContainsFunc(c.Fields, func(f clusterchanges.Field) bool {
		_, field := fieldOf(f.Path)
		return strings.HasPrefix(field, "resources.")
	})
	if !resources {
		return ""
	}
	for i := range r.e.Sartor.Items {
		p := &r.e.Sartor.Items[i]
		at := liveAt(p)
		if p.Record.Applied == nil && !at.IsZero() && p.Record.MergedAt != nil && !c.At.Before(p.Record.MergedAt.Time) && c.At.Sub(at).Abs() < near {
			return ", from Sartor's pull request #" + strconv.Itoa(p.Record.PRNumber)
		}
	}
	return ""
}

func (r *rules) throttling() *Cause {
	most, name := 0.0, ""
	for _, c := range r.e.Usage.Containers {
		if c.Throttled != nil && *c.Throttled >= max(throttled, most) {
			most, name = *c.Throttled, c.Container
		}
	}
	if name == "" {
		return nil
	}
	r.throttled = name
	return &Cause{
		Confidence: Possible, Kind: CPUThrottling, Summary: "The container " + name + " needs more CPU than its limit",
		Reasons: []string{fmt.Sprintf("It was slowed down in %.0f%% of the time around %s", most, r.a.point())},
	}
}

func (r *rules) ownChange() *Cause {
	is := func(at time.Time) bool { s := at.Sub(r.a.started); return s >= -before && s <= late }
	var step *clusterchanges.Change
	for _, c := range r.all {
		if c.Kind == appliedStep && is(c.At) && (c.Reason == stepUndone || !r.endedBefore(c, r.a.started)) {
			step = c
			break
		}
	}
	for i := range r.e.Sartor.Items {
		p := &r.e.Sartor.Items[i]
		if at := liveAt(p); p.Record.Applied == nil && is(at) && (step == nil || at.After(step.At)) {
			return &Cause{
				Confidence: Possible, Kind: SartorChange, Summary: "Sartor's pull request #" + strconv.Itoa(p.Record.PRNumber) + " went live " + r.a.apart(at),
				Reasons: []string{"Nothing else shows that the alert comes from it"},
			}
		}
	}
	if step != nil {
		c := r.about(step)
		c.Reasons = append(c.Reasons, "Nothing else shows that the alert comes from it")
		return c
	}
	return nil
}

// missing says what a cause could be hidden in.
func (r *rules) missing() (out []string) {
	if r.a.aroundEnd && !r.a.missed {
		out = append(out, "When the alert began isn't known, so this is about the time around its end")
	}
	for _, p := range []struct {
		part *Part
		name string
	}{{&r.e.Changes.Part, "Changes in the cluster"}, {&r.e.Usage.Part, "Usage and restarts"}, {&r.e.Sartor.Part, "Changes of Sartor"}} {
		switch {
		case p.part.complete() || p.part.Status == NoWorkload:
		case p.part.Status == Pending:
			out = append(out, p.name+": not read yet")
		default:
			out = append(out, p.name+": "+cmp.Or(p.part.Message, "incomplete"))
		}
	}
	return out
}

// edge is the one of the alert that times are compared with.
func (a *subject) edge() string {
	if a.aroundEnd {
		return "end"
	}
	return "start"
}

// point is edge in a sentence. The start is simply the alert.
func (a *subject) point() string {
	if a.aroundEnd {
		return "the end of the alert"
	}
	return "the alert"
}

// apart says how long something was before or after the alert.
func (a *subject) apart(at time.Time) string {
	d := a.started.Sub(at)
	switch {
	case d.Abs() < time.Minute:
		return "within a minute of " + a.point()
	case d > 0:
		return length(d) + " before " + a.point()
	}
	return length(-d) + " after " + a.point()
}

func length(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < 2*time.Hour:
		return plural(int(d.Minutes()), "minute")
	case d < 48*time.Hour:
		return plural(int(d.Hours()), "hour")
	}
	return plural(int(d.Hours()/24), "day")
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

func times(n int) string {
	if n == 1 {
		return "once"
	}
	return strconv.Itoa(n) + " times"
}

// fieldOf splits the path of a field of a container.
func fieldOf(path string) (container, field string) {
	// Of containers and of initContainers.
	if _, rest, ok := strings.Cut(path, "ontainers[name="); ok {
		if name, field, ok := strings.Cut(rest, "]."); ok {
			return name, field
		}
	}
	return "", path
}

// describe says what changed. Only the values of a few fields are in it, although the agent
// already leaves out those that can be secret.
func describe(c *clusterchanges.Change) string {
	name := c.Object.Kind + " " + c.Object.Name
	switch {
	case c.Kind == appliedStep:
		return describeStep(c)
	case c.Kind == clusterchanges.Rollout && c.Reason == completed:
		return "The rollout of " + name + " was completed"
	case c.Kind == clusterchanges.Rollout && c.Reason != "Started":
		return "The rollout of " + name + " doesn't come to an end"
	case c.Kind == clusterchanges.Rollout && c.Revision == firstRevision:
		return name + " was created" + details(c)
	case c.Kind == clusterchanges.Rollout:
		return name + " was rolled out" + details(c)
	case c.Kind == clusterchanges.OOMPatch:
		return "The agent raised the memory of " + name + details(c)
	case c.Kind == clusterchanges.KubernetesEvent:
		text := cmp.Or(failures[c.Reason], c.Reason)
		if m := firstLine(c.Message); m != "" {
			text += ": " + m
		}
		if c.Count > 1 {
			text += " (" + times(int(c.Count)) + ")"
		}
		return upper(text)
	case c.Reason == "Created", c.Reason == "Deleted":
		return name + " was " + strings.ToLower(c.Reason)
	}
	return name + " was changed" + details(c)
}

// details names up to three fields, those that changed.
func details(c *clusterchanges.Change) string {
	var out []string
	more := 0
	for _, f := range c.Fields {
		if f.Before != nil && f.After != nil && *f.Before == *f.After {
			continue // It is only there to say what it is.
		}
		if len(out) == 3 {
			more++
			continue
		}
		container, field := fieldOf(f.Path)
		what := strings.TrimPrefix(strings.TrimPrefix(field, "spec.template."), "spec.")
		if container != "" {
			what += " of " + container
		}
		shown := field == "image" || field == "spec.replicas" || strings.HasPrefix(field, "resources.")
		switch {
		case !shown || f.Withheld || f.Before == nil && f.After == nil:
		case c.Kind == clusterchanges.Rollout && f.Before == nil:
			what += " " + valueOf(f.After) // What was before isn't known, or there was nothing.
		default:
			what += " " + valueOf(f.Before) + " → " + valueOf(f.After)
		}
		out = append(out, what)
	}
	if len(out) == 0 {
		return ""
	}
	if more > 0 {
		out = append(out, plural(more, "more field"))
	}
	return " (" + strings.Join(out, ", ") + ")"
}

func valueOf(v *string) string {
	if v == nil || *v == "" {
		return "none"
	}
	return short(*v, 120)
}

// podRE is how the kubelet names a pod: with its namespace and UID, which nobody needs.
var podRE = regexp.MustCompile(`_[a-z0-9-]+\([0-9a-f-]{36}\)`)

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(redact.Text(s)), "\n")
	if line == "(details left out)" {
		return "" // The agent has nothing else of it.
	}
	return short(strings.TrimRight(podRE.ReplaceAllString(line, ""), ": "), 160)
}

func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// short also leaves out what can't be seen, or turns the direction of the text around it.
func short(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > limit {
		return string(r[:limit-1]) + "…"
	}
	return s
}

// openPullRequest returns the one that is open, if any.
func openPullRequest(items []history.Change) *history.Change {
	for i := range items {
		if c := &items[i]; c.Record.Applied == nil && !c.Proposed && c.Withdrawn == nil && c.Record.State == "open" {
			return c
		}
	}
	return nil
}
