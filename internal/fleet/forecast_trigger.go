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

package fleet

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/policies"
)

// forecastWish decides about the trigger of t in Git, from its mode, its
// forecast and its ScaledObject in the cluster. home is the cluster of a Tailoring that
// names none. An empty mode is for another Tailoring than the one that is analyzed: its
// mode is the one of its last forecast, which knows its cluster and its policies.
func (f *Fleet) forecastWish(
	ctx context.Context, home string, t *autoscalingv1alpha1.Tailoring, mode autoscalingv1alpha1.ForecastMode,
) (*engine.TriggerWish, error) {
	workload := workloadOf(t, home)
	made, err := f.forecastOf(ctx, workload)
	if err != nil {
		return nil, err
	}
	name := ""
	if made != nil {
		name = made.data.ScaledObject
		mode = cmp.Or(mode, made.report.Mode)
	}
	if name == "" {
		for _, a := range t.Status.Autoscalers {
			if a.Kind == autoscalingv1alpha1.AutoscalerKindScaledObject {
				name = a.Name
			}
		}
	}
	wish := &engine.TriggerWish{ScaledObject: name}
	fillWish(wish, made, f.Now())
	live, liveFound, keda, address, err := f.liveScaled(ctx, workload, name)
	if err != nil {
		return nil, err
	}
	wish.LiveHas, wish.LiveOnly, wish.MinReplicas = live.Reads, live.Only, live.Min
	wish.NoFallback, wish.DropFallback = !agentlink.FallsBackLate(keda), agentlink.FallsBackEarly(keda)
	wish.LiveFallback, wish.FallbackProblem = live.Fallback, oldKedaMessage(keda)
	wish.Address = address
	if liveFound && address != "" {
		wish.URL = agentlink.ForecastURL(address, live.Workload.Namespace, name)
	}

	nothing := func(reason, message string) (*engine.TriggerWish, error) {
		wish.Reason, wish.Message = reason, message
		return wish, nil
	}
	if mode != autoscalingv1alpha1.ForecastWrite {
		if live.Reads || t.Status.ForecastTrigger != nil {
			wish.Want = engine.TriggerRemove
			return wish, nil
		}
		return nothing("ModeOff", "The forecast isn't written, so KEDA doesn't need the trigger")
	}
	switch {
	case name == "":
		return nothing("NoScaledObject", "No ScaledObject scales the workload, so there is no trigger to add")
	case !liveFound:
		return nothing("ScaledObjectGone", "The ScaledObject "+name+" isn't there any more")
	case address == "":
		if live.Reads {
			wish.Want = engine.TriggerKeep
			return wish, nil
		}
		return nothing("NoAddress", "The agent of the cluster doesn't answer KEDA with forecasts. "+
			"Turn on --forecast-bind-address in the agent, with its permissions and service")
	}
	if made == nil || made.current(f.Now()).State != forecast.StateReady {
		if live.Reads {
			wish.Want = engine.TriggerKeep
			return wish, nil
		}
		reason, message := "NotReady", "The forecast of the load isn't ready yet, so the trigger isn't added"
		if made != nil {
			report := made.current(f.Now())
			if len(report.Reasons) > 0 {
				reason = string(report.Reasons[0].Code)
				message = report.Reasons[0].Message
			}
		}
		return nothing(reason, message)
	}
	if !live.Reads && live.Fallback && wish.NoFallback {
		return nothing(engine.ReasonKedaTooOld, wish.FallbackProblem)
	}
	wish.Want = engine.TriggerAdd
	return wish, nil
}

// oldKedaMessage is about ScaledObjects that have a fallback already.
func oldKedaMessage(keda string) string {
	which := "it is " + keda + " here"
	if !agentlink.FallsBackEarly(keda) {
		which = "Sartor can't tell which one runs here"
	}
	return "The ScaledObject has a fallback. KEDA before 2.17 would scale to it as soon as the agent doesn't answer once, " +
		"however much load there is, and " + which + ". Sartor adds the trigger with a newer KEDA, or without the fallback"
}

// fillWish copies what the pull request text says about the forecast.
func fillWish(wish *engine.TriggerWish, made *madeForecast, now time.Time) {
	if made == nil {
		return
	}
	report := made.current(now)
	if report.Lead != nil {
		wish.LeadMinutes = report.Lead.Minutes
	}
	wish.ErrorPercent = report.ErrorPercent
	if report.Replay != nil {
		wish.BadMinutesBefore, wish.BadMinutesAfter = report.Replay.BadMinutesBefore, report.Replay.BadMinutesAfter
		wish.PodHoursBefore, wish.PodHoursAfter = report.Replay.PodHoursBefore, report.Replay.PodHoursAfter
		extra := report.Replay.ExtraPodHoursPercent
		wish.ExtraPodHoursPercent = &extra
	}
}

// liveScaled returns the ScaledObject as the agent sent it, the version of its KEDA and
// the address where its agent answers KEDA.
func (f *Fleet) liveScaled(
	ctx context.Context, w policies.Workload, name string,
) (live agentlink.Scaled, found bool, keda, address string, err error) {
	if name != "" {
		content, err := f.scaledObjectContent(ctx, w, name)
		if err != nil {
			return live, false, "", "", err
		}
		if content != nil {
			if live, err = agentlink.ScaledOf(w.Namespace, content); err != nil {
				return live, false, "", "", err
			}
			found = true
		}
	}
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return live, found, "", "", err
	}
	for _, p := range places {
		if p.Name == w.Cluster {
			address = p.ForecastAddress
		}
	}
	versions, err := f.kedaVersions(ctx, []string{w.Cluster})
	return live, found, versions[w.Cluster], address, err
}

// triggerSeen returns what the agent last sent about a ScaledObject and its answers.
func (f *Fleet) triggerSeen(ctx context.Context, w policies.Workload, name string) (engine.TriggerSeen, error) {
	var seen engine.TriggerSeen
	content, err := f.scaledObjectContent(ctx, w, name)
	if err != nil || content == nil {
		return seen, err
	}
	live, err := agentlink.ScaledOf(w.Namespace, content)
	if err != nil {
		return seen, err
	}
	seen.Has, seen.URL, seen.Fallback = live.Reads, live.URL, live.FallbackReplicas
	key := agentlink.ForecastAnswerKey(w.Namespace, name)
	var sent []byte
	err = f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&sent) },
		`SELECT o.content FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id
		WHERE c.name = $1 AND o.api_group = $2 AND o.kind = $3 AND o.namespace = $4 AND o.name = $5`,
		w.Cluster, key.Group, key.Kind, key.Namespace, key.Name)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return seen, err
	}
	if sent != nil {
		var answer agentlink.ForecastAnswer
		if err := json.Unmarshal(sent, &answer); err != nil {
			return seen, fmt.Errorf("the answer of an agent can't be read: %w", err)
		}
		seen.LastReadAt = answer.LastReadAt
	}
	return seen, nil
}

// kedaVersions returns the version of KEDA in each of these clusters, the oldest when
// there are several. KEDA notes it on the autoscalers that it makes, but the labels of
// a ScaledObject replace that, so those with an own version don't count.
func (f *Fleet) kedaVersions(ctx context.Context, clusters []string) (map[string]string, error) {
	out := map[string]string{}
	err := f.DB.Query(ctx, func(rows pgx.Rows) error {
		var cluster, keda string
		if err := rows.Scan(&cluster, &keda); err != nil {
			return err
		}
		if before, ok := out[cluster]; !ok || agentlink.FallsBackLate(before) {
			out[cluster] = keda
		}
		return nil
	}, `SELECT DISTINCT c.name, h.content->'metadata'->'labels'->>'app.kubernetes.io/version'
		FROM clusters c
		JOIN cluster_objects so ON so.cluster_id = c.id AND so.api_group = 'keda.sh' AND so.kind = 'ScaledObject'
		JOIN cluster_objects h ON h.cluster_id = c.id AND h.api_group = 'autoscaling' AND h.kind = 'HorizontalPodAutoscaler'
			AND h.namespace = so.namespace
			AND h.name = COALESCE(NULLIF(so.content->'status'->>'hpaName', ''), 'keda-hpa-' || so.name)
		WHERE c.name = ANY($1) AND so.content->'metadata'->'labels'->>'app.kubernetes.io/version' IS NULL
			AND h.content->'metadata'->'labels'->>'app.kubernetes.io/version' IS NOT NULL`, clusters)
	return out, err
}

// scaledObjectContent returns the ScaledObject as the agent sent it, or nil.
func (f *Fleet) scaledObjectContent(ctx context.Context, w policies.Workload, name string) (content []byte, err error) {
	err = f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&content) },
		`SELECT so.content FROM cluster_objects so JOIN clusters c ON c.id = so.cluster_id
		WHERE c.name = $1 AND so.api_group = 'keda.sh' AND so.kind = 'ScaledObject' AND so.namespace = $2 AND so.name = $3`,
		w.Cluster, w.Namespace, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return content, err
}

const (
	// triggerReadWithin is how long a read of KEDA still counts as read.
	triggerReadWithin = 10 * time.Minute
	// triggerStartingWithin is how long a ScaledObject with the trigger, that KEDA
	// hasn't read yet, counts as starting. cluster_objects.updated_at is when its
	// content last changed, which is at the earliest when the trigger appeared in it.
	triggerStartingWithin = 10 * time.Minute
)

// triggerFacts is what Forecasts knows about the trigger besides the forecast itself:
// what the last analysis recorded, the ScaledObject and the answer of the agent in
// the cluster, and the address where the agent answers KEDA.
type triggerFacts struct {
	record          *autoscalingv1alpha1.ForecastTrigger
	address         string
	scaled          *agentlink.Scaled
	scaledUpdatedAt *time.Time
	answer          *agentlink.ForecastAnswer
	keda            string
	prState         autoscalingv1alpha1.PRState
}

func triggerFactsOf(w policies.Workload, status, scaledContent, answerContent []byte, address, keda string,
	scaledUpdatedAt *time.Time,
) (triggerFacts, error) {
	facts := triggerFacts{address: address, keda: keda, scaledUpdatedAt: scaledUpdatedAt}
	if status != nil {
		var s autoscalingv1alpha1.TailoringStatus
		if err := json.Unmarshal(status, &s); err != nil {
			return facts, fmt.Errorf("the status of a Tailoring can't be read: %w", err)
		}
		facts.record = s.ForecastTrigger
		if s.ForecastTrigger != nil && s.ForecastTrigger.PRNumber == s.PRNumber {
			facts.prState = s.PRState
		}
	}
	if scaledContent != nil {
		scaled, err := agentlink.ScaledOf(w.Namespace, scaledContent)
		if err != nil {
			return facts, err
		}
		facts.scaled = &scaled
	}
	if answerContent != nil {
		var answer agentlink.ForecastAnswer
		if err := json.Unmarshal(answerContent, &answer); err != nil {
			return facts, fmt.Errorf("the answer of an agent can't be read: %w", err)
		}
		facts.answer = &answer
	}
	return facts, nil
}

// trigger derives what the API says about the trigger that lets KEDA scale on this
// forecast. It is nil while the mode isn't write and nothing of it is left over.
func (m *madeForecast) trigger(w policies.Workload, report forecast.Report, facts triggerFacts,
	now time.Time,
) *forecast.Trigger {
	rec := facts.record
	liveHas := facts.scaled != nil && facts.scaled.Reads
	recordHas := rec != nil && (rec.State == autoscalingv1alpha1.ForecastTriggerProposed ||
		rec.State == autoscalingv1alpha1.ForecastTriggerInGit || rec.State == "" && rec.PRNumber != 0)
	url := facts.url(w, m.scaledObjectName(rec))
	out := &forecast.Trigger{URL: url}
	if facts.scaled != nil {
		out.Fallback = new(facts.scaled.Fallback)
	}
	if late := agentlink.FallsBackLate(facts.keda); late || agentlink.FallsBackEarly(facts.keda) {
		out.FallbackSupported = &late
	}
	if facts.answer != nil {
		out.LastReadAt = facts.answer.LastReadAt
	}
	out.Answer = m.triggerAnswer(report, facts, url, now)
	switch {
	case report.Mode != autoscalingv1alpha1.ForecastWrite && (liveHas || recordHas):
		out.State, out.Reason = forecast.TriggerLeftOver, leftOverReason(facts)
		return out
	case report.Mode != autoscalingv1alpha1.ForecastWrite:
		return nil
	case rec != nil && rec.State == autoscalingv1alpha1.ForecastTriggerRemoved:
		out.State = forecast.TriggerRemoved
		out.Reason = recordReason(rec, forecast.Code("RemovedByHand"),
			"Somebody took the trigger out of Git. Sartor doesn't add it again until autoscaling.forecast "+
				"goes through off or show and back to write")
		return out
	case liveHas:
		out.State, out.Reason = liveTriggerState(facts, now)
		// An old KEDA scales to the fallback exactly when it can't read the trigger.
		if problem := liveProblem(facts); problem != nil && (out.Reason == nil || problem.Code == forecast.KedaTooOld) {
			out.Reason = problem
		}
		return out
	case rec != nil && rec.State == autoscalingv1alpha1.ForecastTriggerProposed:
		out.State = forecast.TriggerProposed
		if rec.Reason != "" {
			out.Reason = recordReason(rec, forecast.ForecastNotReady, "")
		}
		return out
	case rec != nil && rec.State == autoscalingv1alpha1.ForecastTriggerInGit && facts.scaled != nil:
		// Only an analysis reads Git, so only it can say that somebody took the trigger out.
		out.State = forecast.TriggerStarting
		out.Reason = &forecast.Reason{Code: forecast.NotDeployed, Message: "Git has the trigger, but the " +
			"ScaledObject in the cluster doesn't have it yet. It comes when the change is deployed"}
		return out
	}
	out.State = forecast.TriggerNotAdded
	out.Reason = notAddedReason(report, facts)
	if rec != nil && rec.Reason != "" {
		out.Reason = recordReason(rec, out.Reason.Code, out.Reason.Message)
	}
	return out
}

func (m *madeForecast) scaledObjectName(rec *autoscalingv1alpha1.ForecastTrigger) string {
	if m.served != nil && m.served.ScaledObject != "" {
		return m.served.ScaledObject
	}
	if m.data.ScaledObject != "" {
		return m.data.ScaledObject
	}
	if rec != nil {
		return rec.ScaledObject
	}
	return ""
}

func (f triggerFacts) url(w policies.Workload, name string) string {
	switch {
	case f.scaled != nil && f.scaled.URL != "":
		return f.scaled.URL
	case f.record != nil && f.record.URL != "":
		return f.record.URL
	case f.address != "" && name != "":
		return agentlink.ForecastURL(f.address, w.Namespace, name)
	}
	return ""
}

// liveProblem is about a trigger that KEDA reads, or will.
func liveProblem(facts triggerFacts) *forecast.Reason {
	rec := facts.record
	switch {
	case facts.scaled.Fallback && agentlink.FallsBackEarly(facts.keda):
		msg := "The ScaledObject has a fallback. KEDA " + facts.keda +
			" scales to it as soon as the agent doesn't answer once, however much load there is. Update KEDA to 2.17 or " +
			"newer, or take the fallback out"
		if rec != nil && rec.Reason == engine.ReasonNeedsApproval {
			msg += ". A policy requires an approval for this workload, so Sartor doesn't take the fallback out itself; take it out in Git by hand"
		}
		return &forecast.Reason{Code: forecast.KedaTooOld, Message: msg}
	case rec != nil && (rec.Reason == string(forecast.SharedFile) || rec.Reason == string(forecast.KedaTooOld)):
		return recordReason(rec, "", "")
	}
	return nil
}

// leftOverReason says why a trigger that has to go is still there.
func leftOverReason(facts triggerFacts) *forecast.Reason {
	rec := facts.record
	if rec != nil && rec.Reason == engine.ReasonRemovalProposed {
		switch facts.prState {
		case autoscalingv1alpha1.PRStateMerged:
			return &forecast.Reason{Code: forecast.NotDeployed, Message: "The change that takes the trigger out is merged. " +
				"The trigger goes when that is deployed"}
		case autoscalingv1alpha1.PRStateClosed:
			return &forecast.Reason{Code: forecast.PullRequestClosed, Message: "The change that takes the trigger out was closed " +
				"without merging. Sartor proposes it again after the cooldown"}
		}
	}
	return recordReason(rec, forecast.NotAnalyzed, "No analysis has proposed taking the trigger out yet. The next one does, "+
		"unless Sartor may not write to Git for this workload")
}

// liveTriggerState says whether KEDA reads the trigger that the ScaledObject has.
func liveTriggerState(facts triggerFacts, now time.Time) (forecast.TriggerState, *forecast.Reason) {
	if facts.answer != nil && facts.answer.LastReadAt != nil &&
		!facts.answer.LastReadAt.Before(now.Add(-triggerReadWithin)) {
		return forecast.TriggerRead, nil
	}
	readBefore := facts.answer != nil && facts.answer.LastReadAt != nil
	if !readBefore && facts.scaledUpdatedAt != nil &&
		!facts.scaledUpdatedAt.Before(now.Add(-triggerStartingWithin)) {
		return forecast.TriggerStarting, nil
	}
	code, message := forecast.NeverRead,
		"KEDA hasn't read the trigger yet. Check the address in the ScaledObject, the sartor-forecast service "+
			"of the agent, and the network rules between KEDA and the agent"
	if readBefore {
		code, message = forecast.NotReadAnyMore,
			"KEDA hasn't read the trigger for over 10 minutes. Check the address in the ScaledObject, the "+
				"sartor-forecast service of the agent, and the network rules between KEDA and the agent"
	}
	return forecast.TriggerNotRead, &forecast.Reason{Code: code, Message: message}
}

// notAddedReason says why no analysis has put the trigger into Git yet.
func notAddedReason(report forecast.Report, facts triggerFacts) *forecast.Reason {
	switch {
	case facts.scaled == nil && report.State == forecast.StateNotCovered && len(report.Reasons) > 0:
		return new(report.Reasons[0])
	case facts.address == "" && facts.scaled != nil && !facts.scaled.Reads:
		return &forecast.Reason{Code: forecast.NoAddress, Message: "The agent of the cluster doesn't answer KEDA " +
			"with forecasts. Turn on --forecast-bind-address in the agent, with its permissions and service"}
	case report.State != forecast.StateReady:
		message := "The forecast of the load isn't ready yet, so the trigger isn't added"
		if len(report.Reasons) > 0 {
			message = report.Reasons[0].Message
		}
		return &forecast.Reason{Code: forecast.ForecastNotReady, Message: message}
	}
	if facts.scaled != nil && facts.scaled.Fallback && !agentlink.FallsBackLate(facts.keda) {
		return &forecast.Reason{Code: forecast.KedaTooOld, Message: oldKedaMessage(facts.keda)}
	}
	return &forecast.Reason{Code: forecast.NotAnalyzed,
		Message: "No analysis has proposed the trigger yet. It comes with the next one"}
}

// recordReason maps what an analysis recorded about the trigger to a reason of the API.
func recordReason(rec *autoscalingv1alpha1.ForecastTrigger, fallback forecast.Code,
	message string,
) *forecast.Reason {
	code, text := fallback, message
	if rec == nil {
		return &forecast.Reason{Code: code, Message: text}
	}
	if rec.Message != "" {
		text = rec.Message
	}
	if rec.Reason == "" {
		return &forecast.Reason{Code: code, Message: text}
	}
	code = forecast.Code(rec.Reason)
	switch rec.Reason {
	case "NotReady":
		code = forecast.ForecastNotReady
	case "NoScaledObject", "ScaledObjectGone":
		code = forecast.NoKeda
	case "AutoscalerNotInGit":
		code = forecast.NotInGit
	case "ListNotInFile", "GitUnavailable", "WriteFailed":
		code = forecast.NotEditable
	case "GitPaused":
		code = forecast.WriteBackOff
	}
	return &forecast.Reason{Code: code, Message: text}
}

// triggerAnswer derives what the agent answers KEDA now, as far as the server knows:
// the reason is the agent's own, and the pods are the ones of the forecast it sent.
func (m *madeForecast) triggerAnswer(report forecast.Report, facts triggerFacts, url string,
	now time.Time,
) *forecast.Answer {
	if url == "" {
		return nil
	}
	reason := ""
	if facts.answer != nil && facts.answer.Reason != "" {
		reason = facts.answer.Reason
	} else if m.served != nil {
		reason = string(m.served.Withheld)
		if reason == "" {
			reason = string(forecast.AnswerForecast)
		}
	} else if report.Mode != autoscalingv1alpha1.ForecastWrite {
		reason = string(forecast.AnswerOff)
	} else {
		return nil
	}
	out := &forecast.Answer{Pods: forecast.NoForecastPods, Reason: forecast.AnswerReason(reason)}
	if reason != string(forecast.AnswerForecast) {
		return out
	}
	if m.served == nil {
		return nil
	}
	pods, ok := m.servedPods(now)
	if !ok {
		out.Reason = forecast.AnswerExpired
		return out
	}
	if facts.scaled != nil && facts.scaled.Max > 0 {
		pods = min(pods, facts.scaled.Max)
	}
	out.Pods = max(pods, forecast.NoForecastPods)
	validUntil := m.served.ValidUntil.UTC()
	out.ValidUntil = &validUntil
	return out
}

// servedPods is what the agent answers for the forecast the server sent, at now.
func (m *madeForecast) servedPods(now time.Time) (int32, bool) {
	if m.served == nil || m.served.Withheld != "" || len(m.served.Runs) == 0 {
		return 0, false
	}
	since := now.Sub(m.served.Start)
	if since < 0 {
		// The clocks can differ a little.
		return m.served.Runs[0].Pods, since > -15*time.Minute
	}
	step := int64(since / forecast.Step)
	for _, run := range m.served.Runs {
		if step -= int64(run.Steps); step < 0 {
			return run.Pods, true
		}
	}
	return 0, false
}
