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

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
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
	all, err := h.integrations(ctx)
	if err != nil {
		return nil, err
	}
	return ListIntegrations200JSONResponse{Items: all}, nil
}

func (h *handler) GetIntegration(ctx context.Context, r GetIntegrationRequestObject) (GetIntegrationResponseObject, error) {
	i, err := h.integration(ctx, r.Integration)
	if err != nil {
		return nil, err
	}
	return GetIntegration200JSONResponse(i), nil
}

func (h *handler) TestIntegration(ctx context.Context, r TestIntegrationRequestObject) (TestIntegrationResponseObject, error) {
	// Integrations are for all clusters, so a key for some of them isn't enough.
	switch limited, err := administrator(ctx); {
	case err != nil:
		return nil, err
	case limited != nil:
		return nil, &auth.Problem{Status: http.StatusForbidden, Code: auth.CodeForbidden, Detail: "This needs the role admin for all clusters"}
	}
	i, err := h.integration(ctx, r.Integration)
	if err != nil {
		return nil, err
	}
	if !i.Testable {
		return nil, notTestable
	}
	if i.ConfiguredBy == byAtelier {
		err = h.checkMetrics(ctx, &i)
	} else {
		var result checks.Result
		if result, err = h.Integrations.Check(ctx, i.ID); err == nil {
			show(&i, result, true)
		}
	}
	switch {
	case errors.Is(err, checks.ErrNotTestable):
		return nil, notTestable
	case err != nil:
		return nil, err
	}
	event := audit.Event{Action: audit.IntegrationTest, Object: audit.Object{Type: audit.TypeIntegration, ID: i.ID, Name: i.Name}}
	if i.State == IntegrationFailed {
		event.Result, event.Reason = audit.Failed, value(i.Message, "")
	}
	h.Audit.After(ctx, event)
	return TestIntegration200JSONResponse(i), nil
}

var notTestable = &auth.Problem{
	Status: http.StatusConflict, Code: auth.CodeNotTestable, Detail: "The integration is not set up, or can't be checked from here",
}

func (h *handler) integration(ctx context.Context, id string) (IntegrationStatus, error) {
	all, err := h.integrations(ctx)
	if err != nil {
		return IntegrationStatus{}, err
	}
	i := slices.IndexFunc(all, func(i IntegrationStatus) bool { return i.ID == id })
	if i < 0 {
		return IntegrationStatus{}, notFound("There is no such integration")
	}
	return all[i], nil
}

// integrations returns all of them, sorted by name.
func (h *handler) integrations(ctx context.Context) ([]IntegrationStatus, error) {
	results, err := h.Integrations.Results(ctx)
	if err != nil {
		return nil, err
	}
	all := []IntegrationStatus{}
	for _, c := range h.Integrations.All() {
		i := configured(c, results[c.Descriptor.ID])
		if h.Alerts != nil && i.State != IntegrationFailed {
			problem, err := h.Alerts.Problem(ctx, i.ID)
			if err != nil {
				return nil, err
			}
			if problem != "" {
				i.State, i.Message = IntegrationFailed, &problem
			}
		}
		all = append(all, i)
	}

	atelier, err := h.Service.Atelier(ctx)
	var missing *service.NotFoundError
	if err != nil && !errors.As(err, &missing) {
		return nil, err
	}
	for _, b := range factory.Backends() {
		// A service that also has other uses has one entry, which says so itself.
		if _, ok := h.Integrations.Get(string(b.Type)); !ok {
			all = append(all, metricsSource(b, atelier))
		}
	}

	kargo, err := h.kargo(ctx)
	if err != nil {
		return nil, err
	}
	all = append(all, kargo)
	slices.SortFunc(all, func(a, b IntegrationStatus) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.ID, b.ID))
	})
	return all, nil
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
	i.State, i.Message, i.CheckedAt, i.LastSignalAt = IntegrationNotChecked, nil, nil, utcOf(r.LastSignalAt)
	switch {
	case !checkable && r.LastSignalAt != nil:
		i.State = IntegrationConnected
	case !checkable:
		i.Message = optional("Nothing was received yet")
	case r.CheckedAt != nil:
		i.State, i.CheckedAt, i.Message = IntegrationConnected, utcOf(r.CheckedAt), optional(r.Message)
		if r.Code != "" {
			i.State = IntegrationFailed
		}
	}
}

// metricsSource describes a kind of metrics source. atelier is nil without one.
func metricsSource(b *factory.Backend, atelier *autoscalingv1alpha1.Atelier) IntegrationStatus {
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
	i.Testable = true
	summary, status := service.MetricsSourceSummaryOf(atelier), atelier.Status
	at := status.LastMetricsSourceCheck
	if at == nil && b.Type == autoscalingv1alpha1.MetricsSourcePrometheus {
		at = status.LastPrometheusCheck
	}
	switch {
	case summary.Connected:
		i.State = IntegrationConnected
	case summary.Message != "":
		i.State, i.Message = IntegrationFailed, &summary.Message
	default:
		i.State = IntegrationNotChecked
		return i
	}
	if at != nil {
		i.CheckedAt = utc(at.Time)
	}
	return i
}

func (h *handler) checkMetrics(ctx context.Context, i *IntegrationStatus) error {
	atelier, err := h.Service.Atelier(ctx)
	if err != nil {
		return err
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
	all, err := h.Agents.List(ctx)
	if err != nil {
		return i, err
	}
	scope := visibleTo(auth.CallerOf(ctx))
	// The worst of them is the state of all.
	order := []IntegrationState{IntegrationNotConfigured, IntegrationConnected, IntegrationNotChecked, IntegrationFailed}
	for _, c := range all {
		if !scope.Some(c.Name) || !slices.Contains(c.Capabilities, agentlink.CapabilityKargo) {
			continue
		}
		state := kargoIn(c, time.Now())
		*i.Clusters = append(*i.Clusters, state)
		if slices.Index(order, state.State) > slices.Index(order, i.State) {
			i.State = state.State
		}
	}
	return i, nil
}

func kargoIn(c clusters.Cluster, now time.Time) IntegrationCluster {
	out := IntegrationCluster{Cluster: c.Name, State: IntegrationNotChecked, LastContactAt: utcOf(c.LastSeenAt)}
	if s := c.State(now); s != clusters.StateConnected && s != clusters.StateDisconnected {
		out.Message = optional("The agent of the cluster isn't connected")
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
