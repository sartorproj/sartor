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
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	// before is how long before the start other changes speak against more resources.
	before = 2 * time.Hour
	// Kills from killedBefore before the start to killedAfter after it belong to the alert.
	// An older one is only a hint in the evidence too.
	killedBefore = 10 * time.Minute
	killedAfter  = time.Hour
	// late is how inexact clocks are.
	late = 15 * time.Second
	// throttled is the share of time, in percent, from which on more cpu is worth it.
	throttled = 25.0
	// sameChange is how far apart a merge of Sartor and what it changed in the cluster can be.
	sameChange = 30 * time.Minute
	// counted is how long after the start the metrics have surely counted a kill.
	counted = 6 * time.Minute

	maxChanges = 1000

	memoryLimit = "memory limit"

	notRecorded    = "ChangesNotRecorded"
	tooManyChanges = "TooManyChanges"
	usageUnknown   = "UsageUnknown"
)

// ran is what a container ran short of.
type ran struct {
	container string
	// killed is when it was killed, and patched the limit from before the agent raised it.
	killed  time.Time
	patched *resource.Quantity
	// throttled is the share of time in percent, or 0.
	throttled float64
}

// shortage is why more resources would help.
type shortage struct {
	reason     string
	containers []ran
	// until is when they ran short: what changed later isn't why.
	until time.Time
}

// no says why there is no fix.
func no(reason, format string, args ...any) error {
	return &engine.NoRaise{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// judge returns what the containers ran short of. A *engine.NoRaise says why more
// resources aren't known to help.
func (f *Fixer) judge(ctx context.Context, a *alert, e *troubleshoot.Evidence) (*shortage, error) {
	changes, err := clusterchanges.List(ctx, f.DB, clusterchanges.Query{
		Scope: visible.Exactly([]string{a.Cluster}), Clusters: []string{a.Cluster}, Namespace: a.Namespace, Kind: a.Kind, Name: a.Name, Group: &a.Group,
		Types: []clusterchanges.Kind{clusterchanges.Rollout, clusterchanges.Spec, clusterchanges.Config, clusterchanges.OOMPatch},
		Since: a.started.Add(-before), Before: a.now, Limit: maxChanges,
	})
	if err != nil {
		return nil, err
	}
	s := shortOf(a, e, changes)
	if s == nil {
		return nil, noShortage(a, e)
	}
	if s.reason == "CPUThrottled" && tooEarly(a, e) {
		return nil, no("TooEarly", "The workload is slowed down by its CPU limit, but the metrics can't show yet whether a container was killed for its memory as well. Sartor looks again in a few minutes")
	}
	shared, err := clusterchanges.List(ctx, f.DB, clusterchanges.Query{
		Scope: visible.Exactly([]string{a.Cluster}), Clusters: []string{a.Cluster}, Namespace: a.Namespace, Types: []clusterchanges.Kind{clusterchanges.Config},
		Since: a.started.Add(-before), Before: s.until.Add(late), Limit: maxChanges,
	})
	if err != nil {
		return nil, err
	}
	if len(changes) >= maxChanges || len(shared) >= maxChanges {
		return nil, no(tooManyChanges, "The workload was changed so often around the alert that Sartor can't tell what made it run short")
	}
	for i := range changes {
		if why := s.explains(&changes[i], e.Sartor.Items); why != "" {
			if changes[i].At.After(s.until.Add(late)) {
				return nil, no("ChangedSince", "%s after it ran short, so it isn't known whether it still needs more", why)
			}
			return nil, no("OtherChange", "%s, %s. That can be why it ran short, so more resources could hide the problem", why, ago(changes[i].At, s.until))
		}
	}
	for i := range shared {
		c := &shared[i]
		if c.Workload.Kind != "" {
			continue // It is among the changes of its workload.
		}
		switch used, others := usedBy(c.Message, a.Kind+" "+a.Name); {
		case used:
			return nil, no("OtherChange", "%s, %s. That can be why it ran short, so more resources could hide the problem", s.explains(c, nil), ago(c.At, s.until))
		case others:
			return nil, no("OtherChange", "%s, %s. So many workloads use it that Sartor doesn't know whether this one does", s.explains(c, nil), ago(c.At, s.until))
		}
	}
	gaps, err := clusterchanges.Gaps(ctx, f.DB, clusterchanges.Query{
		Scope: visible.Everything(), Clusters: []string{a.Cluster}, Types: []clusterchanges.Kind{clusterchanges.Rollout, clusterchanges.Spec, clusterchanges.Config},
		Since: a.started.Add(-before), Before: s.until,
	}, "", a.now)
	if err != nil {
		return nil, err
	}
	if len(gaps) > 0 {
		return nil, no(notRecorded, "Sartor can't tell whether something else was changed shortly before, because %s. %s", gapText(gaps[0]), howToRecord(gaps[0]))
	}
	return s, nil
}

// usedBy reads the message of a ConfigMap that several workloads use, "Used by Deployment a,
// Deployment b and 2 others", and tells whether there are such others.
func usedBy(message, name string) (used, others bool) {
	names, ok := strings.CutPrefix(message, "Used by ")
	names, _, others = strings.Cut(names, " and ")
	return ok && slices.Contains(strings.Split(names, ", "), name), ok && others
}

// tooEarly tells whether the metrics were read before they had counted what happened around
// the start of the alert. They are read again later.
func tooEarly(a *alert, e *troubleshoot.Evidence) bool {
	at := e.Usage.CollectedAt
	return at != nil && at.Sub(a.started) < counted && slices.ContainsFunc(e.Usage.Containers, func(c troubleshoot.ContainerUsage) bool {
		// One that was killed long before can have been killed again.
		return c.OOMKills == nil || *c.OOMKills > 0 && !a.near(c.LastOOMKill) && !a.near(c.KilledBefore)
	})
}

// near tells whether a kill at that time belongs to the alert.
func (a *alert) near(at *time.Time) bool {
	return at != nil && !at.Before(a.started.Add(-killedBefore)) && !at.After(a.started.Add(killedAfter))
}

func noShortage(a *alert, e *troubleshoot.Evidence) error {
	c := e.Cause
	if tooEarly(a, e) && c.Kind != troubleshoot.OutOfMemory && c.Confidence != troubleshoot.Likely {
		return no("TooEarly", "The metrics can't show yet whether a container was killed for its memory. Sartor looks again in a few minutes")
	}
	switch c.Kind {
	case "":
		if e.Usage.Status != troubleshoot.Ready && e.Usage.Status != troubleshoot.Partial {
			return no(usageUnknown, "Sartor can't tell whether the workload ran short of memory or CPU: %s", cmp.Or(e.Usage.Message, "its usage isn't known"))
		}
		return no("CauseUnknown", "Nothing shows that the workload ran short of memory or CPU")
	case troubleshoot.OutOfMemory:
		if tooEarly(a, e) {
			return no("TooEarly", "A container was killed for its memory before, but the metrics can't show yet whether that also happened at the start of the alert. Sartor looks again in a few minutes")
		}
		return no("CauseUnclear", "A container was killed for its memory, but not close enough to the start of the alert, so something else can be the cause")
	default:
		return no("OtherCause", "More memory or CPU isn't known to help: %s", c.Summary)
	}
}

// shortOf returns nil when the cause is another one.
func shortOf(a *alert, e *troubleshoot.Evidence, changes []clusterchanges.Change) *shortage {
	found := map[string]*ran{}
	of := func(name string) *ran {
		if found[name] == nil {
			found[name] = &ran{container: name}
		}
		return found[name]
	}
	s := &shortage{}
	switch e.Cause.Kind {
	case troubleshoot.OutOfMemory:
		if e.Cause.Confidence != troubleshoot.Likely {
			return nil
		}
		s.reason = "OOMKilled"
		killed := func(name string, at *time.Time) {
			if name == "" || !a.near(at) {
				return
			}
			if r := of(name); at.After(r.killed) {
				r.killed = *at
			}
		}
		for _, c := range e.Usage.Containers {
			killed(c.Container, c.LastOOMKill)
			killed(c.Container, c.KilledBefore)
		}
		for _, c := range e.Sizing.Containers {
			if c.Signals != nil && c.Signals.LastOOMKill != nil {
				killed(c.Container, &c.Signals.LastOOMKill.Time)
			}
		}
		patches := func(do func(container string, at time.Time, before *string)) {
			for _, c := range changes {
				if c.Kind != clusterchanges.OOMPatch {
					continue
				}
				for _, field := range c.Fields {
					if name, what := fieldOf(field.Path); what == "resources.limits.memory" {
						do(name, c.At, field.Before)
					}
				}
			}
		}
		patches(func(name string, at time.Time, _ *string) { killed(name, &at) })
		// Git can have what an earlier patch wrote. Of those for this kill, the oldest has the
		// limit that Git still has, so it comes last here.
		patches(func(name string, at time.Time, before *string) {
			r := found[name]
			if r == nil || before == nil || at.Sub(r.killed).Abs() > killedBefore {
				return
			}
			if q, err := resource.ParseQuantity(*before); err == nil {
				r.patched = &q
			}
		})
		for _, r := range found {
			if r.killed.After(s.until) {
				s.until = r.killed
			}
		}
	case troubleshoot.CPUThrottling:
		s.reason, s.until = "CPUThrottled", a.started
		for _, c := range e.Usage.Containers {
			if c.Throttled != nil && *c.Throttled >= throttled {
				of(c.Container).throttled = *c.Throttled
			}
		}
	}
	for _, r := range found {
		s.containers = append(s.containers, *r)
	}
	slices.SortFunc(s.containers, func(x, y ran) int { return cmp.Compare(x.container, y.container) })
	if len(s.containers) == 0 {
		return nil
	}
	return s
}

func (s *shortage) short() []engine.Short {
	out := make([]engine.Short, 0, len(s.containers))
	for _, c := range s.containers {
		out = append(out, engine.Short{Container: c.container, Memory: !c.killed.IsZero(), CPU: c.throttled > 0, Patched: c.patched})
	}
	return out
}

func (s *shortage) concerns(container string) bool {
	return slices.ContainsFunc(s.containers, func(r ran) bool { return r.container == container })
}

// explains says what c changed that can be why the containers ran short, or "".
func (s *shortage) explains(c *clusterchanges.Change, own []history.Change) string {
	name := c.Object.Kind + " " + c.Object.Name
	if c.Kind == clusterchanges.Rollout {
		if c.Reason != "Started" || c.Revision == "1" {
			return ""
		}
		for _, f := range c.Fields {
			if _, what := fieldOf(f.Path); what != "image" {
				continue
			}
			// What was added by a rollout isn't there before, and then the images are unknown too.
			if f.Before == nil || f.After == nil {
				return name + " was rolled out, maybe with another image"
			}
			if *f.Before != *f.After {
				return name + " was rolled out with another image"
			}
		}
		return ""
	}
	if c.At.After(s.until.Add(late)) {
		return "" // Later than that, only another image makes the analysis worthless.
	}
	switch c.Kind {
	case clusterchanges.Config:
		return name + " was changed"
	case clusterchanges.Spec:
	default:
		return ""
	}
	if c.Object.Kind == "HorizontalPodAutoscaler" || c.Object.Kind == "ScaledObject" || c.Reason == "Deleted" {
		return name + " was changed"
	}
	if c.Reason == "Created" {
		return ""
	}
	for _, f := range c.Fields {
		container, what := fieldOf(f.Path)
		switch {
		case f.Path == "spec.replicas", strings.HasPrefix(f.Path, "spec.template.metadata."), f.Before != nil && f.After != nil && *f.Before == *f.After:
			continue
		case container == "" || !strings.HasPrefix(what, "resources."):
			return name + " got other settings"
		case !s.concerns(container) || !lowers(what, f) || bySartor(c, own):
			continue
		}
		return "The " + strings.TrimPrefix(strings.ReplaceAll(what, ".", " "), "resources ") + " of the container " + container + " were lowered"
	}
	return ""
}

// lowers tells whether a container can use less than before.
func lowers(what string, f clusterchanges.Field) bool {
	if !strings.HasPrefix(what, "resources.limits") || f.After == nil {
		return false
	}
	if f.Before == nil {
		return true
	}
	was, err := resource.ParseQuantity(*f.Before)
	is, err2 := resource.ParseQuantity(*f.After)
	return err != nil || err2 != nil || is.Cmp(was) < 0
}

// bySartor tells whether c comes from a pull request of Sartor.
func bySartor(c *clusterchanges.Change, own []history.Change) bool {
	return slices.ContainsFunc(own, func(p history.Change) bool {
		r := &p.Record
		if r.Applied != nil || r.MergedAt == nil || c.At.Before(r.MergedAt.Time) {
			return false // One without Git doesn't change the workload itself.
		}
		live := r.MergedAt.Time
		if r.RolledOutAt != nil {
			live = r.RolledOutAt.Time
		}
		return c.At.Sub(live).Abs() < sameChange
	})
}

// fieldOf splits the path of a field of a container.
func fieldOf(path string) (container, field string) {
	if _, rest, ok := strings.Cut(path, "ontainers[name="); ok { // also initContainers
		if name, field, ok := strings.Cut(rest, "]."); ok {
			return name, field
		}
	}
	return "", path
}

// configOff tells whether only the recording of ConfigMaps is turned off, as it is by default.
func configOff(g clusterchanges.Gap) bool {
	return g.Reason == clusterchanges.Off && slices.Equal(g.Kinds, []clusterchanges.Kind{clusterchanges.Config})
}

func gapText(g clusterchanges.Gap) string {
	switch g.Reason {
	case clusterchanges.Off:
		if configOff(g) && g.To != nil {
			return "the agent of the cluster didn't record changes of ConfigMaps then"
		}
		if configOff(g) {
			return "the agent of the cluster doesn't record changes of ConfigMaps"
		}
		if g.To != nil {
			return "the agent of the cluster didn't record changes then"
		}
		return "the agent of the cluster doesn't record changes"
	case clusterchanges.NoAgent:
		return "the cluster has no agent that records changes"
	case clusterchanges.AgentTooOld:
		return "the agent of the cluster is too old to record changes"
	case clusterchanges.AgentAway:
		return "the agent of the cluster wasn't connected"
	case clusterchanges.BufferFull:
		return "the agent couldn't keep all changes while it was away"
	case "forbidden":
		return "the agent may not read them"
	}
	return "some changes weren't recorded"
}

// howToRecord says what somebody can do, so that the next alert can have a fix.
func howToRecord(g clusterchanges.Gap) string {
	const permissions = "the permissions in config/agent/recorder_role.yaml"
	if g.To == nil {
		switch g.Reason {
		case clusterchanges.Off:
			if configOff(g) {
				return "To turn that on, start the agent with --record-config as well and give it the permissions in config/agent/config_role.yaml"
			}
			return "To turn that on, start the agent with --record-changes and give it " + permissions
		case clusterchanges.NoAgent:
			return "To turn that on, install the agent there with --record-changes and give it " + permissions
		case clusterchanges.AgentTooOld:
			return "To turn that on, update the agent, start it with --record-changes and give it " + permissions
		case "forbidden":
			return "To turn that on, give it " + permissions
		case clusterchanges.AgentAway:
			return "Alerts can have a fix again once it is connected"
		}
	}
	return "This is only about that time, so later alerts can have a fix"
}

func ago(at, until time.Time) string {
	d := until.Sub(at)
	switch {
	case d < 2*time.Minute:
		return "at about the same time"
	}
	return strconv.Itoa(int(d.Minutes())) + " minutes before"
}

// explain says where the values come from, by how much they are higher, and why that is
// enough, or may not be. The parts are for people to read.
// back are the values that the fix only sets back to what Git has.
func explain(s *shortage, b *engine.Basis, r *engine.Raised, back []autoscalingv1alpha1.ContainerResourcesRecord) []string {
	var out []string
	for i := range r.After {
		after, was := &r.After[i], &r.Before[i]
		has := autoscalingv1alpha1.ContainerResourcesRecord{}
		if i := slices.IndexFunc(back, func(b autoscalingv1alpha1.ContainerResourcesRecord) bool { return b.Name == after.Name }); i >= 0 {
			has = back[i]
		}
		for _, c := range s.containers {
			if c.container != after.Name {
				continue
			}
			if !c.killed.IsZero() {
				out = append(out, explainMemory(&c, b, was, after, &has)...)
			}
			if c.throttled > 0 {
				out = append(out, explainCPU(&c, b, after, &has)...)
			}
		}
		out = append(out, r.Notes[after.Name]...)
	}
	return out
}

// inGit says which values of all a fix leaves alone, because Git has as much already.
func inGit(all, changes []autoscalingv1alpha1.ContainerResourcesRecord) (out []string) {
	for _, r := range all {
		has := autoscalingv1alpha1.ContainerResourcesRecord{}
		for _, c := range changes {
			if c.Name == r.Name {
				has = c
			}
		}
		for _, v := range []struct {
			what      string
			all, some *resource.Quantity
		}{
			{memoryLimit, memory(r.Limits), memory(has.Limits)}, {"memory request", memory(r.Requests), memory(has.Requests)},
			{"CPU limit", cpu(r.Limits), cpu(has.Limits)}, {"CPU request", cpu(r.Requests), cpu(has.Requests)},
		} {
			if v.all != nil && v.some == nil {
				out = append(out, fmt.Sprintf("The %s of the container %s is high enough in Git already, and isn't live yet, so the fix doesn't change it", v.what, r.Name))
			}
		}
	}
	return out
}

func explainMemory(c *ran, b *engine.Basis, was, after, back *autoscalingv1alpha1.ContainerResourcesRecord) []string {
	at := b.KilledAt[c.container]
	text := "The container " + c.container + " was killed around " + c.killed.UTC().Format("2006-01-02 15:04 UTC") + ", because it needed more memory than it was allowed"
	if at != nil {
		text += " (" + at.String() + ")"
	}
	out := []string{text}
	to, what, inGit := memory(after.Limits), memoryLimit, memory(back.Limits)
	if to == nil {
		to, what, inGit = memory(after.Requests), "memory request", memory(back.Requests)
	}
	if to == nil {
		return out
	}
	if inGit != nil {
		return append(out, fmt.Sprintf("The fix sets the %s back to %s, which Git has", what, to))
	}
	more := what + " of " + to.String()
	if at != nil && at.Sign() > 0 {
		more += fmt.Sprintf(", which is %.0f%% more than when it was killed", (to.AsApproximateFloat64()/at.AsApproximateFloat64()-1)*100)
	}
	out = append(out, "The fix gives it a "+more)
	if c.patched != nil && was.Limits != nil && was.Limits.Memory != nil {
		out = append(out, "The agent has raised the limit in the cluster already. The fix makes Git agree with that, so that the next deployment doesn't take it back")
	}
	if want := recommended(b.Analysis, c.container); want != nil && memory(want.Limits) != nil && what == memoryLimit && memory(want.Limits).Cmp(*to) > 0 {
		return append(out, "Sartor recommends "+memory(want.Limits).String()+", but the settings limit how far one change can go, so this may not be enough")
	}
	return append(out, "Its usage can't show how much it needs, because it was stopped before it could use more. The value is based on what it had when it was killed. "+
		"If that isn't enough either, it is killed again, and Sartor proposes more")
}

func explainCPU(c *ran, b *engine.Basis, after, back *autoscalingv1alpha1.ContainerResourcesRecord) []string {
	at := b.ThrottledAt[c.container]
	text := fmt.Sprintf("The container %s was slowed down in %.0f%% of the time around the alert", c.container, c.throttled)
	if at != nil {
		text += ", at a CPU limit of " + at.String()
	}
	out := []string{text}
	if after.Limits == nil || after.Limits.CPU == nil {
		return out
	}
	to := after.Limits.CPU
	if cpu(back.Limits) != nil {
		return append(out, fmt.Sprintf("The fix sets the CPU limit back to %s, which Git has", to))
	}
	more := "The fix raises the CPU limit to " + to.String()
	if at != nil && at.Sign() > 0 {
		more += fmt.Sprintf(", which is %.0f%% more", (to.AsApproximateFloat64()/at.AsApproximateFloat64()-1)*100)
	}
	out = append(out, more+". The CPU request stays the same")
	if want := recommended(b.Analysis, c.container); want != nil && want.Limits != nil && want.Limits.CPU != nil && want.Limits.CPU.Cmp(*to) > 0 {
		return append(out, "Sartor recommends "+want.Limits.CPU.String()+", but the settings limit how far one change can go, so this may not be enough")
	}
	return append(out, "That leaves room for the peaks that the limit cut off. If it is still slowed down, Sartor proposes more")
}

func recommended(a *autoscalingv1alpha1.AnalysisResult, container string) *autoscalingv1alpha1.ResourceRequirements {
	for i := range a.Containers {
		if a.Containers[i].Name == container {
			return &a.Containers[i].Recommended
		}
	}
	return nil
}

func memory(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	if v == nil {
		return nil
	}
	return v.Memory
}

func cpu(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity {
	if v == nil {
		return nil
	}
	return v.CPU
}
