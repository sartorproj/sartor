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
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/forwarding"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

// Where the settings of an integration are.
const (
	byEnvironment = "environment"
	byAtelier     = "atelier"
	byAgent       = "agent"
)

func (h *handler) ListIntegrations(ctx context.Context, _ ListIntegrationsRequestObject) (ListIntegrationsResponseObject, error) {
	entries, err := h.integrations(ctx)
	if err != nil {
		return nil, err
	}
	all := make([]IntegrationStatus, 0, len(entries))
	for _, e := range entries {
		all = append(all, e.status())
	}
	return ListIntegrations200JSONResponse{Items: all}, nil
}

func (h *handler) GetIntegration(ctx context.Context, r GetIntegrationRequestObject) (GetIntegrationResponseObject, error) {
	e, err := h.integration(ctx, r.Integration)
	if err != nil {
		return nil, err
	}
	return GetIntegration200JSONResponse(e.status()), nil
}

func (h *handler) TestIntegration(ctx context.Context, r TestIntegrationRequestObject) (TestIntegrationResponseObject, error) {
	e, err := h.integration(ctx, r.Integration)
	if err != nil {
		return nil, err
	}
	if !e.status().Testable {
		return nil, &auth.Problem{
			Status: http.StatusConflict, Code: auth.CodeNotTestable, Detail: "The integration is not set up, or can't be checked from here",
		}
	}
	// Both at once, because the server ends an answer that takes too long.
	var both errgroup.Group
	if e.own != nil && e.own.Testable {
		both.Go(func() error {
			result, err := h.Integrations.Check(ctx, e.own.ID)
			if err == nil {
				show(e.own, result, true)
			}
			return err
		})
	}
	if e.metrics != nil && e.metrics.Testable {
		both.Go(func() error { return h.checkMetrics(ctx, e.metrics) })
	}
	if err := both.Wait(); err != nil {
		return nil, err
	}
	i := e.status()
	event := audit.Event{Action: audit.IntegrationTest, Object: audit.Object{Type: audit.TypeIntegration, ID: i.ID, Name: i.Name}}
	if i.State == IntegrationFailed {
		event.Result, event.Reason = audit.Failed, value(i.Message, "")
	}
	h.Audit.After(ctx, event)
	return TestIntegration200JSONResponse(i), nil
}

// integrationEntry is one of the integrations. A service that is a source of metrics and
// more has both parts.
type integrationEntry struct {
	own *IntegrationStatus
	// metrics is what the Atelier says about it.
	metrics *IntegrationStatus
}

// states are from the best to the worst. The worst part is the state of all.
var states = []IntegrationState{IntegrationNotConfigured, IntegrationConnected, IntegrationNotChecked, IntegrationFailed}

func worst(a, b IntegrationState) IntegrationState {
	return states[max(slices.Index(states, a), slices.Index(states, b))]
}

func (e integrationEntry) status() IntegrationStatus {
	switch {
	case e.metrics == nil:
		return *e.own
	case e.own == nil:
		return *e.metrics
	}
	i, m := *e.own, *e.metrics
	i.Kinds = append(slices.Clone(i.Kinds), m.Kinds...)
	if m.State == IntegrationNotConfigured {
		return i // the fields of the Atelier are only for those who use them
	}
	i.Settings = append(slices.Clone(i.Settings), m.Settings...)
	if i.State == IntegrationNotConfigured {
		i.State, i.Message, i.CheckedAt, i.Testable, i.ConfiguredBy = m.State, m.Message, m.CheckedAt, m.Testable, m.ConfiguredBy
		return i
	}
	i.State, i.Testable = worst(i.State, m.State), i.Testable || m.Testable
	if m.Message != nil {
		message := "Metrics: " + *m.Message
		if i.Message != nil {
			message = *i.Message + ". " + message
		}
		i.Message = &message
	}
	switch {
	case i.CheckedAt == nil || m.CheckedAt == nil:
		i.CheckedAt = nil
	case m.CheckedAt.Before(*i.CheckedAt):
		i.CheckedAt = m.CheckedAt
	}
	return i
}

func (h *handler) integration(ctx context.Context, id string) (integrationEntry, error) {
	all, err := h.integrations(ctx)
	if err != nil {
		return integrationEntry{}, err
	}
	i := slices.IndexFunc(all, func(e integrationEntry) bool { return e.status().ID == id })
	if i < 0 {
		return integrationEntry{}, notFound("There is no such integration")
	}
	return all[i], nil
}

// integrations returns all of them, sorted by name.
func (h *handler) integrations(ctx context.Context) ([]integrationEntry, error) {
	results, err := h.Integrations.Results(ctx)
	if err != nil {
		return nil, err
	}
	forwards := map[string]forwarding.Status{}
	if h.Database != nil {
		if forwards, err = forwarding.Statuses(ctx, h.Database); err != nil {
			return nil, err
		}
	}
	var all []integrationEntry
	for _, c := range h.Integrations.All() {
		i := configured(c, results[c.Descriptor.ID])
		if err := h.checkReceiver(ctx, &i); err != nil {
			return nil, err
		}
		if _, ok := c.Instance.(integration.Forwarder); ok {
			i.Forwarding = forwardingOf(forwards[i.ID], h.Database != nil)
			if h.Database == nil {
				i.State, i.Message = IntegrationFailed, optional("Alerts are only sent on with a database")
			}
		}
		all = append(all, integrationEntry{own: &i})
	}

	atelier, err := h.Service.Atelier(ctx)
	var missing *service.NotFoundError
	if err != nil && !errors.As(err, &missing) {
		return nil, err
	}
	var source service.MetricsSourceSummary
	if atelier != nil {
		if source, err = h.metricsSource(ctx, atelier); err != nil {
			return nil, err
		}
	}
	for _, b := range factory.Backends() {
		m := metricsSource(b, atelier, source)
		if i := slices.IndexFunc(all, func(e integrationEntry) bool { return e.own != nil && e.own.ID == m.ID }); i >= 0 {
			all[i].metrics = &m
		} else {
			all = append(all, integrationEntry{metrics: &m})
		}
	}

	kargo, err := h.kargo(ctx)
	if err != nil {
		return nil, err
	}
	all = append(all, integrationEntry{own: &kargo})
	slices.SortFunc(all, func(a, b integrationEntry) int {
		x, y := a.status(), b.status()
		return cmp.Or(strings.Compare(strings.ToLower(x.Name), strings.ToLower(y.Name)), strings.Compare(x.ID, y.ID))
	})
	return all, nil
}

func forwardingOf(s forwarding.Status, known bool) *ForwardingStatus {
	if !known {
		return nil
	}
	return &ForwardingStatus{
		Waiting: s.Waiting, Failed: s.Failed, LastSentAt: utcOf(s.LastSentAt), LastError: optional(s.LastError), LastErrorAt: utcOf(s.LastErrorAt),
		PausedUntil: utcOf(s.PausedUntil),
	}
}

// checkReceiver adds what only the database knows about the settings of a receiver.
func (h *handler) checkReceiver(ctx context.Context, i *IntegrationStatus) error {
	if h.Alerts == nil || i.State == IntegrationFailed {
		return nil
	}
	problem, err := h.Alerts.Problem(ctx, i.ID)
	if err == nil && problem != "" {
		i.State, i.Message = IntegrationFailed, &problem
	}
	return err
}

func configured(c integration.Configured, r checks.Result) IntegrationStatus {
	d := c.Descriptor
	i := IntegrationStatus{
		ID: d.ID, Name: d.Name, DocsURL: d.DocsURL, ConfiguredBy: byEnvironment, State: IntegrationNotConfigured,
		Kinds: []IntegrationKind{}, Settings: []IntegrationSetting{}, LastSignalAt: utcOf(r.LastSignalAt),
	}
	for _, k := range d.Kinds {
		i.Kinds = append(i.Kinds, IntegrationKind(k))
	}
	if len(d.Rights) > 0 {
		i.Rights = &d.Rights
	}
	for _, s := range d.Settings {
		i.Settings = append(i.Settings, IntegrationSetting{
			Name: s.Variable, Secret: s.Secret, Required: s.Required, Set: c.Set[s.Variable], Default: optional(s.Default), Help: optional(s.Help),
			Alternative: s.Alternative,
		})
	}
	switch {
	case c.Err != nil:
		i.State, i.Message = IntegrationFailed, optional(c.Err.Error())
	case c.Instance != nil:
		i.Testable = integration.CanCheck(c.Instance)
		show(&i, r, i.Testable)
	}
	return i
}

// show adds what is known about an integration that is configured.
func show(i *IntegrationStatus, r checks.Result, checkable bool) {
	i.State, i.Message, i.CheckedAt, i.LastSignalAt, i.LastPollAt = IntegrationNotChecked, nil, nil, utcOf(r.LastSignalAt), utcOf(r.LastPollAt)
	defer func() {
		// The check says more about why, because it looks at the rights.
		if r.PollCode != "" && i.State != IntegrationFailed {
			i.State, i.Message = IntegrationFailed, optional(r.PollMessage)
		}
		if i.State == IntegrationConnected && i.Message == nil {
			i.Message = optional(r.PollMessage)
		}
	}()
	switch {
	case r.CheckedAt != nil:
		i.State, i.CheckedAt, i.Message = IntegrationConnected, utcOf(r.CheckedAt), optional(r.Message)
		if r.Code != "" {
			i.State = IntegrationFailed
		}
	case r.LastPollAt != nil:
		i.State = IntegrationConnected
	case checkable:
	case r.LastSignalAt != nil:
		i.State = IntegrationConnected
	case slices.Contains(i.Kinds, IntegrationForwarding):
		i.Message = optional("Nothing was sent yet")
	case !slices.Contains(i.Kinds, IntegrationMessaging):
		i.Message = optional("Nothing was received yet")
	case !slices.Contains(i.Kinds, IntegrationAlerts):
		i.Message = optional("Nothing was sent yet")
	default:
		i.Message = optional("Nothing was sent or received yet")
	}
}

// metricsSource says what is known about the source of metrics in the Atelier. A controller
// writes that to its status, and without one it's what the server and the agents found.
func (h *handler) metricsSource(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (service.MetricsSourceSummary, error) {
	if h.Fleet != nil {
		return h.Fleet.MetricsSource(ctx, atelier, permitted(ctx))
	}
	return service.MetricsSourceSummaryOf(atelier), nil
}

// metricsSource describes a kind of metrics source. atelier is nil without one, and
// otherwise summary is what is known about its source.
func metricsSource(b *factory.Backend, atelier *autoscalingv1alpha1.Atelier, summary service.MetricsSourceSummary) IntegrationStatus {
	i := IntegrationStatus{
		ID: string(b.Type), Name: b.Name, DocsURL: b.DocsURL, ConfiguredBy: byAtelier, Kinds: []IntegrationKind{IntegrationMetrics},
		State: IntegrationNotConfigured, Settings: []IntegrationSetting{},
	}
	for _, f := range b.Fields {
		i.Settings = append(i.Settings, IntegrationSetting{
			Name: f.Path, Secret: f.Secret, Required: f.Required, Help: optional(f.Help), Set: atelier != nil && f.Set(&atelier.Spec),
		})
	}
	if atelier == nil || atelier.Spec.MetricsSourceType() != b.Type {
		return i
	}
	// What only agents read doesn't have to be there for this server.
	i.Testable = summary.CheckedBy != service.CheckedByAgents
	status, at := atelier.Status, summary.CheckedAt
	if summary.CheckedBy == "" {
		switch {
		case status.LastMetricsSourceCheck != nil:
			at = &status.LastMetricsSourceCheck.Time
		case b.Type == autoscalingv1alpha1.MetricsSourcePrometheus && status.LastPrometheusCheck != nil:
			at = &status.LastPrometheusCheck.Time
		}
	}
	switch {
	case value(summary.Connected, false):
		i.State = IntegrationConnected
	case summary.Message != "":
		i.State, i.Message = IntegrationFailed, &summary.Message
	default:
		i.State = IntegrationNotChecked
		return i
	}
	if at != nil {
		i.CheckedAt = utc(*at)
	}
	return i
}

func (h *handler) checkMetrics(ctx context.Context, i *IntegrationStatus) error {
	atelier, err := h.Service.Atelier(ctx)
	if err != nil {
		return err
	}
	if h.Fleet != nil {
		problem, err := h.Fleet.CheckSource(ctx, atelier)
		if err != nil {
			return err
		}
		i.State, i.Message, i.CheckedAt = IntegrationConnected, optional(problem), utc(time.Now())
		if problem != "" {
			i.State = IntegrationFailed
		}
		return nil
	}
	// The controller, which saves what it finds, may reach something else than this server.
	asking, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	source, err := h.Service.MetricsSource(asking, atelier)
	if err == nil {
		err = source.CheckConnection(asking)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	i.State, i.Message, i.CheckedAt = IntegrationConnected, nil, utc(time.Now())
	if err != nil {
		i.State, i.Message = IntegrationFailed, optional(service.WithoutCredentials(err.Error()))
	}
	return nil
}

// kargo is what the agents say about Kargo in the clusters that the caller can see.
func (h *handler) kargo(ctx context.Context) (IntegrationStatus, error) {
	i := IntegrationStatus{
		ID: "kargo", Name: "Kargo", DocsURL: "https://docs.kargo.io", ConfiguredBy: byAgent, Kinds: []IntegrationKind{IntegrationPromotions},
		State: IntegrationNotConfigured, Settings: []IntegrationSetting{}, Clusters: &[]IntegrationCluster{},
	}
	if h.Agents == nil {
		return i, nil
	}
	scope := permitted(ctx)
	all, err := h.Agents.List(ctx, scope)
	if err != nil {
		return i, err
	}
	for _, c := range all {
		if !slices.Contains(c.Capabilities, agentlink.CapabilityKargo) {
			continue
		}
		state := kargoIn(c, time.Now())
		if !scope.Includes(c.Name, "") && state.State == IntegrationFailed {
			state.Message = optional("Ask somebody who can see the whole cluster")
		}
		*i.Clusters = append(*i.Clusters, state)
		i.State = worst(i.State, state.State)
	}
	return i, nil
}

func kargoIn(c clusters.Cluster, now time.Time) IntegrationCluster {
	out := IntegrationCluster{Cluster: c.Name, State: IntegrationNotChecked, LastContactAt: utcOf(c.LastSeenAt)}
	if s := c.State(now); s != clusters.StateConnected && s != clusters.StateDisconnected {
		out.Message = optional("The agent of the cluster isn't connected")
		return out
	}
	// Without any, the agent didn't report yet.
	if len(c.Collectors) > 0 && !slices.ContainsFunc(c.Collectors, func(k clusters.Collector) bool { return k.Capability == agentlink.CapabilityKargo }) {
		out.State, out.Message = IntegrationNotConfigured, optional("Not turned on in the agent")
		return out
	}
	for _, k := range c.Collectors {
		if k.Capability != agentlink.CapabilityKargo {
			continue
		}
		switch k.State {
		case clusters.CollectorActive:
			if out.State != IntegrationFailed {
				out.State = IntegrationConnected
			}
		case clusters.CollectorNotInstalled:
			if out.State == IntegrationNotChecked {
				out.State = IntegrationNotConfigured
			}
		default:
			out.State, out.Message = IntegrationFailed, optional(k.Message)
		}
	}
	return out
}
