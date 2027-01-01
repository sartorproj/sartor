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

package apiv2

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/alertfix"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/troubleshoot"
)

// What is known about an alert, and what would fix it.

func (h *handler) GetAlertEvidence(ctx context.Context, r GetAlertEvidenceRequestObject) (GetAlertEvidenceResponseObject, error) {
	if h.Database == nil {
		return nil, needsDatabase("Evidence for alerts")
	}
	e, found, err := h.troubleshooter.Evidence(ctx, permitted(ctx), r.Alert)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, notFound("There is no such alert, or this API key can't see it")
	}
	return GetAlertEvidence200JSONResponse(h.evidenceOf(e)), nil
}

func (h *handler) evidenceOf(e *troubleshoot.Evidence) AlertEvidence {
	c := e.Cause
	out := AlertEvidence{
		Generation: e.Generation, StartsAt: utcOf(e.StartsAt), Complete: e.Complete,
		Cause: AlertCause{
			Confidence: AlertCauseConfidence(c.Confidence), Summary: c.Summary, Reasons: append([]string{}, c.Reasons...),
			Missing: append([]string{}, c.Missing...), Change: optional(c.Change), SartorChange: optional(c.SartorChange),
		},
		Changes:       ChangeEvidence{Status: EvidenceStatus(e.Changes.Status), Message: optional(e.Changes.Message), CollectedAt: utcOf(e.Changes.CollectedAt), Items: []ClusterChange{}},
		Usage:         UsageEvidence{Status: EvidenceStatus(e.Usage.Status), Message: optional(e.Usage.Message), CollectedAt: utcOf(e.Usage.CollectedAt), Containers: []EvidenceUsage{}},
		Sizing:        SizingEvidence{Status: EvidenceStatus(e.Sizing.Status), Message: optional(e.Sizing.Message), CollectedAt: utcOf(e.Sizing.CollectedAt), Containers: []EvidenceSizing{}},
		SartorChanges: SartorChangeEvidence{Status: EvidenceStatus(e.Sartor.Status), Message: optional(e.Sartor.Message), CollectedAt: utcOf(e.Sartor.CollectedAt), Items: []Change{}},
		Promotions:    PromotionEvidence{Status: EvidenceStatus(e.Promotions.Status), Message: optional(e.Promotions.Message), CollectedAt: utcOf(e.Promotions.CollectedAt), Items: []Promotion{}},
		Logs:          LogEvidence{Status: EvidenceStatus(e.Logs.Status), Message: optional(e.Logs.Message), CollectedAt: utcOf(e.Logs.CollectedAt), ExpiresAt: utcOf(e.Logs.ExpiresAt)},
	}
	if e.Logs.Lines > 0 {
		out.Logs.Lines = &e.Logs.Lines
	}
	if c.Kind != "" {
		out.Cause.Kind = new(AlertCauseKind(c.Kind))
	}
	for i := range e.Changes.Items {
		out.Changes.Items = append(out.Changes.Items, clusterChangeOf(&e.Changes.Items[i]))
	}
	gaps := make([]RecorderGap, 0, len(e.Changes.Gaps))
	for _, g := range e.Changes.Gaps {
		gaps = append(gaps, recorderGapOf(g))
	}
	out.Changes.Gaps = filled(gaps)
	for i := range e.Usage.Containers {
		out.Usage.Containers = append(out.Usage.Containers, usageEvidenceOf(&e.Usage, &e.Usage.Containers[i]))
	}
	for _, c := range e.Sizing.Containers {
		out.Sizing.Containers = append(out.Sizing.Containers, EvidenceSizing{Container: c.Container, Current: &c.Current, Recommended: &c.Recommended, Signals: c.Signals})
	}
	for _, c := range e.Sartor.Items {
		out.SartorChanges.Items = append(out.SartorChanges.Items, h.changeOf(c))
	}
	for i := range e.Promotions.Items {
		p := &e.Promotions.Items[i]
		out.Promotions.Items = append(out.Promotions.Items, *promotionOf(p))
	}
	return out
}

func usageEvidenceOf(u *troubleshoot.Usage, c *troubleshoot.ContainerUsage) EvidenceUsage {
	points := func(all []troubleshoot.Point, unit float64) *[]EvidencePoint {
		out := make([]EvidencePoint, 0, len(all))
		for _, p := range all {
			point := EvidencePoint{At: p.At.UTC()}
			if p.Value != nil {
				point.Value = new(*p.Value / unit)
			}
			out = append(out, point)
		}
		return filled(out)
	}
	// The sources only tell one number for the whole time.
	total := func(v *float64) *[]EvidencePoint {
		if v == nil {
			return nil
		}
		return &[]EvidencePoint{{At: u.From.UTC()}, {At: u.Until.UTC(), Value: v}}
	}
	out := EvidenceUsage{Container: c.Container, CPU: points(c.CPU, 1), Memory: points(c.Memory, 1<<30), ThrottledPercent: total(c.Throttled)}
	if c.Restarts != nil {
		out.Restarts = total(new(float64(*c.Restarts)))
	}
	return out
}

// noFixes says why this server can't work out what would fix an alert.
const noFixes = "Sartor only proposes fixes for alerts in clusters that this server analyzes itself, and it has none"

func (h *handler) fixOf(ctx context.Context, d *alerts.Detail) (AlertFix, error) {
	if h.fixer == nil {
		return AlertFix{State: FixNotPossible, Reason: optional("NotSupported"), Message: optional(noFixes)}, nil
	}
	x, err := h.fixer.Fix(ctx, permitted(ctx), d.ID)
	if err != nil {
		return AlertFix{}, err
	}
	if x == nil {
		return AlertFix{}, notFound("There is no such alert, or this API key can't see it")
	}
	out := AlertFix{
		State: AlertFixState(x.State), Version: optional(x.Version), Reason: optional(x.Reason), Message: optional(x.Message),
		Before: filled(x.Before), After: filled(x.After), Change: optional(x.Change), ComputedAt: utcOf(x.ComputedAt),
	}
	if x.Outcome != "" {
		out.Outcome = new(AlertFixOutcome(x.Outcome))
	}
	if c := x.Cost; c != nil {
		out.CostPerMonth = &AlertFixCost{Difference: float32(c.Difference), Currency: optional(c.Currency)}
	}
	if t := x.Target; t != nil {
		out.Target = &AlertFixTarget{Repository: t.Repository, Branch: optional(t.Branch), Path: t.Path}
	}
	if d.Name != "" && (x.State == alertfix.NotPossible || x.State == alertfix.Blocked) {
		all, err := h.tailorings(ctx, access.Exactly([]string{d.Cluster}))
		if err != nil {
			return AlertFix{}, err
		}
		for i := range all {
			w := history.In(cmp.Or(store.ClusterOf(&all[i]), h.Cluster), all[i].TargetIdentity())
			if w.Cluster != d.Cluster || w.Namespace != d.Namespace || w.Group != d.Group || w.Kind != d.Kind || w.Name != d.Name || all[i].Status.LastAnalysis == nil {
				continue
			}
			path := auth.PathV2 + "/clusters/" + url.PathEscape(w.Cluster) + "/namespaces/" + url.PathEscape(w.Namespace) + "/workloads/" + url.PathEscape(w.Kind) + "/" +
				url.PathEscape(w.Name) + "/recommendation"
			if w.Component != "" {
				path += "?component=" + url.QueryEscape(w.Component)
			}
			out.Recommendation = &path
			break
		}
	}
	return out, nil
}

func (h *handler) ProposeAlertFix(ctx context.Context, r ProposeAlertFixRequestObject) (ProposeAlertFixResponseObject, error) {
	if h.Database == nil {
		return nil, needsDatabase("Fixes for alerts")
	}
	// Without any API keys, everybody has the role admin.
	if !auth.CallerOf(ctx).Authenticated {
		return nil, &auth.Problem{Status: http.StatusUnauthorized, Code: auth.CodeKeyRequired,
			Detail: `Proposing a fix always needs an API key with the role operator, and this server has no API keys yet. "server keys create" makes one`}
	}
	// Only alerts of workloads that the caller may write for are found.
	_, found, err := h.troubleshooter.Evidence(ctx, permitted(ctx), r.Alert)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, notFound("There is no such alert, or this API key can't change its workload")
	}
	if h.fixer == nil {
		return nil, &auth.Problem{Status: http.StatusConflict, Code: auth.CodeFixNotPossible, Detail: noFixes}
	}
	c, err := h.fixer.Propose(ctx, permitted(ctx), r.Alert, r.Body.Version)
	var not *alertfix.NotPossibleError
	switch {
	case errors.As(err, &not):
		return nil, &auth.Problem{Status: http.StatusConflict, Code: auth.CodeFixNotPossible, Detail: not.Message}
	case errors.Is(err, alertfix.ErrChanged):
		return nil, &auth.Problem{Status: http.StatusConflict, Code: auth.CodeFixChanged, Detail: "The fix is another one by now. Read the alert again"}
	case errors.Is(err, alertfix.ErrBusy):
		return nil, &auth.Problem{Status: http.StatusServiceUnavailable, Code: auth.CodeTimeout, Detail: "Sartor is still sending the fix to Git. Look at the alert again in a minute"}
	case errors.Is(err, pgx.ErrNoRows):
		return nil, notFound("There is no such alert, or this API key can't change its workload")
	case err != nil:
		return nil, err
	}
	return ProposeAlertFix202JSONResponse(h.changeOf(*c)), nil
}
