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
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// recordWrittenChange records that the open pull request of result holds the
// values of req. A pull request without a record gets one: it is still open,
// so the live values are those from before it. Later writes to the same pull
// request change what was written, never what was live before.
func recordWrittenChange(s *autoscalingv1alpha1.TailoringStatus, req writeback.Request, result *writeback.Result, now time.Time) {
	if result.PR == nil {
		return
	}
	record := findChange(s.Changes, result.PR.Number, result.PR.URL)
	if record == nil {
		record = addChange(s, autoscalingv1alpha1.ChangeRecord{
			ID:        result.ChangeID,
			Target:    req.Workload.DeepCopy(),
			Provider:  req.Provider,
			PRNumber:  result.PR.Number,
			PRUrl:     result.PR.URL,
			CreatedAt: metav1.NewTime(now),
		})
		if SameTarget(record.Target, s.ObservedTarget) {
			setPodCount(record, s.LastAnalysis)
		}
	}
	record.State = provider.StateOpen
	if result.Partial || result.Autoscaler != nil {
		req.Autoscaler = result.Autoscaler
	}
	if req.Autoscaler != nil {
		record.Autoscaling = req.Autoscaler.Converted.DeepCopy()
	}
	record.Trigger = changedTrigger(record, req.Trigger)

	updates := req.Updates
	addFix(record, req)
	if result.Shortfall != nil {
		writeback.Restore(record, result.Shortfall.Restored)
	}
	if req.Raise != nil || result.OnlyRaised || result.Partial {
		updates = result.Raised
	}
	if result.Shortfall != nil {
		updates = slices.Concat(updates, result.Shortfall.Found, result.Shortfall.Corrections)
	}
	for _, u := range updates {
		if slices.Contains(result.Skipped, u.ContainerName) {
			continue
		}
		if containerRecord(record.Before, u.ContainerName) == nil {
			before := req.Live[u.ContainerName]
			record.Before = append(record.Before, autoscalingv1alpha1.ContainerResourcesRecord{
				Name: u.ContainerName, ResourceRequirements: *before.DeepCopy(),
			})
		}
		written := containerRecord(record.Written, u.ContainerName)
		if written == nil {
			record.Written = append(record.Written, autoscalingv1alpha1.ContainerResourcesRecord{Name: u.ContainerName})
			written = &record.Written[len(record.Written)-1]
		}
		// Values an earlier commit wrote are still in the pull request.
		written.Requests = mergeWritten(written.Requests, u.Requests)
		written.Limits = mergeWritten(written.Limits, u.Limits)
	}
	if SameTarget(record.Target, s.ObservedTarget) {
		setBaseline(record, s.LastAnalysis)
	}
}

// changedTrigger returns what record does to the trigger for the forecast once edit
// is part of it.
func changedTrigger(record *autoscalingv1alpha1.ChangeRecord, edit *writeback.TriggerEdit) *autoscalingv1alpha1.ChangeTrigger {
	before := record.Trigger
	if edit == nil {
		return before
	}
	after := &autoscalingv1alpha1.ChangeTrigger{ScaledObject: edit.Name, URL: edit.Change.URL}
	switch {
	case edit.Change.URL == "":
		after.Action = autoscalingv1alpha1.ChangeTriggerRemoved
		if before != nil && before.Action == autoscalingv1alpha1.ChangeTriggerAdded && len(record.Written) > 0 {
			return nil // It never was on the base branch, so nothing is left of it.
		}
	case edit.New || before != nil && before.Action == autoscalingv1alpha1.ChangeTriggerAdded:
		after.Action = autoscalingv1alpha1.ChangeTriggerAdded
	default:
		after.Action = autoscalingv1alpha1.ChangeTriggerUpdated
	}
	switch {
	case after.Action == autoscalingv1alpha1.ChangeTriggerRemoved:
	case edit.Change.Fallback != nil:
		after.FallbackReplicas = new(*edit.Change.Fallback)
	case edit.Change.RemoveFallback:
		after.FallbackReplicas = new(int32(0))
	case before != nil:
		after.FallbackReplicas = before.FallbackReplicas // An earlier commit wrote it.
	}
	return after
}

// setBaseline records the signals of the last analysis for the written
// containers. It must be from before the merge. What was known before stays
// when the analysis has no signals.
func setBaseline(record *autoscalingv1alpha1.ChangeRecord, last *autoscalingv1alpha1.AnalysisResult) {
	if last == nil {
		return
	}
	if signals := writtenSignals(record, last.Signals); len(signals) > 0 {
		record.Baseline, record.BaselineWindow = signals, last.AnalysisWindow.DeepCopy()
	}
}

// writtenSignals returns copies of the signals of the written containers.
func writtenSignals(record *autoscalingv1alpha1.ChangeRecord, signals []autoscalingv1alpha1.ContainerSignals) []autoscalingv1alpha1.ContainerSignals {
	var out []autoscalingv1alpha1.ContainerSignals
	for i := range signals {
		if containerRecord(record.Written, signals[i].Name) != nil {
			out = append(out, *signals[i].DeepCopy())
		}
	}
	return out
}

// RecordPullRequestState copies the provider's view of a pull request to its
// record. The current pull request gets a record without values when it was
// merged before records were kept, so that the merge itself is not lost.
func RecordPullRequestState(s *autoscalingv1alpha1.TailoringStatus, pr *provider.PullRequest, providerName string) {
	mergedAt := mergeTime(pr)
	record := findChange(s.Changes, pr.Number, pr.URL)
	if record == nil {
		if pr.Number != s.PRNumber || pr.State != provider.StateMerged {
			return
		}
		createdAt := s.LastPRUpdateTime
		if createdAt == nil {
			createdAt = mergedAt
		}
		if createdAt == nil {
			return
		}
		record = addChange(s, autoscalingv1alpha1.ChangeRecord{
			Provider: providerName, PRNumber: pr.Number, PRUrl: pr.URL, CreatedAt: *createdAt,
		})
	}
	if pr.State == provider.StateMerged && record.State != provider.StateMerged {
		if SameTarget(record.Target, s.ObservedTarget) {
			setPodCount(record, s.LastAnalysis)
			if s.LastAnalysis != nil && mergedAt != nil && s.LastAnalysis.Timestamp.Before(mergedAt) {
				setBaseline(record, s.LastAnalysis)
			}
		}
		if !record.OnlyTrigger() {
			record.Verification = &autoscalingv1alpha1.ChangeVerification{
				Phase: autoscalingv1alpha1.VerificationAwaitingRollout, Message: "Merged. The next analysis checks whether the values are live.",
			}
		}
	}
	if pr.State == provider.StateOpen && record.Fix != nil {
		record.Fix.ClosedBecause = "" // Somebody has opened it again.
	}
	record.State, record.MergedAt, record.MergeCommitSHA = pr.State, mergedAt, pr.MergeCommitSHA
}

// addChange puts record first, drops the oldest above MaxChangeRecords and
// returns the stored record. The value lists are required, so they must not
// be null.
func addChange(s *autoscalingv1alpha1.TailoringStatus, record autoscalingv1alpha1.ChangeRecord) *autoscalingv1alpha1.ChangeRecord {
	record.Before = []autoscalingv1alpha1.ContainerResourcesRecord{}
	record.Written = []autoscalingv1alpha1.ContainerResourcesRecord{}
	return insertChange(s, record)
}

func insertChange(s *autoscalingv1alpha1.TailoringStatus, record autoscalingv1alpha1.ChangeRecord) *autoscalingv1alpha1.ChangeRecord {
	s.Changes = slices.Insert(s.Changes, 0, record)
	s.Changes = s.Changes[:min(len(s.Changes), autoscalingv1alpha1.MaxChangeRecords)]
	return &s.Changes[0]
}

// isPullRequest reports whether c is about the pull request. Numbers are per
// repository, so known URLs must match too.
func isPullRequest(c *autoscalingv1alpha1.ChangeRecord, number int, url string) bool {
	return c.Applied == nil && c.PRNumber == number && (c.PRUrl == "" || url == "" || strings.EqualFold(c.PRUrl, url))
}

// findChange returns the record of a pull request, or nil.
func findChange(changes []autoscalingv1alpha1.ChangeRecord, number int, url string) *autoscalingv1alpha1.ChangeRecord {
	for i := range changes {
		if isPullRequest(&changes[i], number, url) {
			return &changes[i]
		}
	}
	return nil
}

// needsMergeRecord reports whether the current pull request was merged but its
// record does not say so.
func needsMergeRecord(s *autoscalingv1alpha1.TailoringStatus) bool {
	if s.PRState != autoscalingv1alpha1.PRStateMerged {
		return false
	}
	record := findChange(s.Changes, s.PRNumber, s.PRUrl)
	return record == nil || record.State != provider.StateMerged
}

// OpenEarlierChanges returns the records of earlier pull requests whose
// outcome is unknown: Sartor opened the current one before it saw what became
// of them.
func OpenEarlierChanges(s *autoscalingv1alpha1.TailoringStatus) []autoscalingv1alpha1.ChangeRecord {
	var open []autoscalingv1alpha1.ChangeRecord
	for i := range s.Changes {
		if c := &s.Changes[i]; c.State == provider.StateOpen && c.Applied == nil && !isPullRequest(c, s.PRNumber, s.PRUrl) {
			open = append(open, *c)
		}
	}
	return open
}

func containerRecord(records []autoscalingv1alpha1.ContainerResourcesRecord, name string) *autoscalingv1alpha1.ContainerResourcesRecord {
	for i := range records {
		if records[i].Name == name {
			return &records[i]
		}
	}
	return nil
}

// mergeWritten returns values with the ones of update that are set.
func mergeWritten(values *autoscalingv1alpha1.ResourceValues, update *writer.ResourceValues) *autoscalingv1alpha1.ResourceValues {
	if update == nil || (update.CPU == nil && update.Memory == nil) {
		return values
	}
	merged := autoscalingv1alpha1.ResourceValues{CPU: update.CPU, Memory: update.Memory}
	if values != nil {
		if merged.CPU == nil {
			merged.CPU = values.CPU
		}
		if merged.Memory == nil {
			merged.Memory = values.Memory
		}
	}
	return merged.DeepCopy()
}

// setPodCount records how many pods the last analysis found, if it knows.
func setPodCount(record *autoscalingv1alpha1.ChangeRecord, last *autoscalingv1alpha1.AnalysisResult) {
	if last == nil || last.Replicas == nil && last.PodSecondsPerDay == nil {
		return
	}
	last = last.DeepCopy()
	record.Replicas, record.PodSecondsPerDay = last.Replicas, last.PodSecondsPerDay
}

// mergeTime returns when pr was merged, in the whole seconds the API server
// keeps, or nil.
func mergeTime(pr *provider.PullRequest) *metav1.Time {
	if pr.State != provider.StateMerged || pr.MergedAt == nil {
		return nil
	}
	return &metav1.Time{Time: pr.MergedAt.UTC().Truncate(time.Second)}
}
