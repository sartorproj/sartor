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
	"cmp"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// addFix records what a request raises because of an alert.
func addFix(record *autoscalingv1alpha1.ChangeRecord, req writeback.Request) {
	if req.Raise == nil {
		return
	}
	if record.Fix == nil {
		record.Fix = &autoscalingv1alpha1.ChangeFix{}
	}
	record.Fix.Why = req.Raise.Why
	for _, u := range req.Updates {
		has := containerRecord(record.Fix.Values, u.ContainerName)
		if has == nil {
			record.Fix.Values = append(record.Fix.Values, autoscalingv1alpha1.ContainerResourcesRecord{Name: u.ContainerName})
			has = &record.Fix.Values[len(record.Fix.Values)-1]
		}
		requests, limits := copyValues(u.Requests), copyValues(u.Limits)
		atLeast(requests, has.Requests)
		atLeast(limits, has.Limits)
		has.Requests, has.Limits = mergeWritten(has.Requests, requests), mergeWritten(has.Limits, limits)
	}
}

func openFix(t *autoscalingv1alpha1.Tailoring) *autoscalingv1alpha1.ChangeFix {
	if c := openChange(&t.Status); c != nil {
		return c.Fix
	}
	return nil
}

// fixReason is the part of the description that explains the fix in the open pull request, which
// has the values of plan by now.
func fixReason(t *autoscalingv1alpha1.Tailoring, plan writeback.Plan) string {
	fix := openFix(t)
	if fix == nil {
		return ""
	}
	return withHigher(fix.Why, fix.Values, plan)
}

// withHigher returns why with what plan has higher than the fix.
func withHigher(why string, fix []autoscalingv1alpha1.ContainerResourcesRecord, plan writeback.Plan) string {
	_, now := RecordsOf(plan.Updates, nil)
	before := make([]autoscalingv1alpha1.ContainerResourcesRecord, 0, len(now))
	for _, r := range now {
		before = append(before, autoscalingv1alpha1.ContainerResourcesRecord{Name: r.Name, ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
			Requests: mergeWritten(nil, plan.Current[r.Name]), Limits: mergeWritten(nil, plan.CurrentLimits[r.Name]),
		}})
	}
	more := Higher(fix, before, now)
	if more == "" {
		return why
	}
	return strings.TrimRight(why, "\n") + "\n- " + more + "\n\n"
}

// Higher says what the pull request of a fix has higher than the fix, or "", also of what that isn't
// about. Sartor can have raised it later, or it was there before. before is what ran before it.
func Higher(fix, before, now []autoscalingv1alpha1.ContainerResourcesRecord) string {
	var all []string
	record := func(list []autoscalingv1alpha1.ContainerResourcesRecord, name string) autoscalingv1alpha1.ContainerResourcesRecord {
		return *cmp.Or(containerRecord(list, name), &autoscalingv1alpha1.ContainerResourcesRecord{})
	}
	for _, has := range now {
		asked, had := record(fix, has.Name), record(before, has.Name)
		for _, v := range []struct {
			what            string
			asked, had, now *resource.Quantity
		}{
			{"memory request", memoryIn(asked.Requests), memoryIn(had.Requests), memoryIn(has.Requests)},
			{"memory limit", memoryIn(asked.Limits), memoryIn(had.Limits), memoryIn(has.Limits)},
			{"CPU request", cpuIn(asked.Requests), cpuIn(had.Requests), cpuIn(has.Requests)},
			{"CPU limit", cpuIn(asked.Limits), cpuIn(had.Limits), cpuIn(has.Limits)},
		} {
			switch {
			case v.now == nil:
			case v.asked != nil && v.now.Cmp(*v.asked) > 0:
				all = append(all, fmt.Sprintf("a %s of %s instead of %s for the container %s", v.what, v.now, v.asked, has.Name))
			case v.asked == nil && v.had == nil && strings.HasSuffix(v.what, "request"):
				all = append(all, fmt.Sprintf("a %s of %s, which wasn't set, for the container %s", v.what, v.now, has.Name))
			case v.asked == nil && v.had != nil && v.now.Cmp(*v.had) > 0:
				all = append(all, fmt.Sprintf("a %s of %s, up from %s, for the container %s", v.what, v.now, v.had, has.Name))
			}
		}
	}
	if len(all) == 0 {
		return ""
	}
	return "The pull request has more than this fix asked for by now: " + strings.Join(all, " and ")
}

// keepFix raises what plan would write lower than the fix in the open pull request.
// Somebody asked for that, and only they can take it back. shared is whether all containers
// have the same values in Git.
func keepFix(t *autoscalingv1alpha1.Tailoring, plan *writeback.Plan, shared bool) {
	fix := openFix(t)
	if fix == nil {
		return
	}
	for i := range plan.Updates {
		u := &plan.Updates[i]
		// The recommendation has the same values.
		requests, limits := copyValues(u.Requests), copyValues(u.Limits)
		kept := false
		for j := range fix.Values {
			if v := &fix.Values[j]; v.Name == u.ContainerName || shared {
				kept = atLeast(requests, v.Requests) || kept
				kept = atLeast(limits, v.Limits) || kept
			}
		}
		if !kept {
			continue
		}
		u.Requests, u.Limits = requests, limits
		if plan.Notes == nil {
			plan.Notes = map[string][]string{}
		}
		plan.Notes[u.ContainerName] = append(plan.Notes[u.ContainerName], fmt.Sprintf(
			"The fix for an alert in this %s stays, although less is recommended by now.", PullRequestWording(&t.Status).Name))
	}
}

// holdForFix keeps plan from lowering anything while the open pull request has a fix. That waits
// until it is merged or closed. hold is the one that there is anyway, or nil.
func holdForFix(t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, hold *writeback.Hold) *writeback.Hold {
	if openFix(t) == nil {
		return hold
	}
	return &writeback.Hold{
		Why:              fmt.Sprintf("the open %s has a fix for an alert. Sartor lowers values again once it is merged or closed", PullRequestWording(&t.Status).Name),
		MinChangePercent: MinChangePercent(atelier),
	}
}

func copyValues(v *writer.ResourceValues) *writer.ResourceValues {
	if v == nil {
		return nil
	}
	return &writer.ResourceValues{CPU: v.CPU, Memory: v.Memory}
}

// atLeast raises the values that are set in v to those of least, and tells whether it did.
func atLeast(v *writer.ResourceValues, least *autoscalingv1alpha1.ResourceValues) bool {
	if v == nil || least == nil {
		return false
	}
	raise := func(v **resource.Quantity, least *resource.Quantity) bool {
		if *v == nil || least == nil || (*v).Cmp(*least) >= 0 {
			return false
		}
		*v = least
		return true
	}
	cpu, memory := raise(&v.CPU, least.CPU), raise(&v.Memory, least.Memory)
	return cpu || memory
}
