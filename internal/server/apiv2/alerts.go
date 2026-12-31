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
	"context"
	"errors"

	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func (h *handler) ListAlerts(ctx context.Context, r ListAlertsRequestObject) (ListAlertsResponseObject, error) {
	if h.Alerts == nil {
		return nil, needsDatabase("Alerts")
	}
	p := r.Params
	f := alerts.Filter{
		Namespace: value(p.Namespace, ""), Name: value(p.Name, ""), Since: p.Since, Before: p.Before,
		States: texts(p.State), Severities: texts(p.Severity),
	}
	if p.Kind != nil {
		kind := parseKind(*p.Kind)
		f.Kind, f.Group = kind.kind, kind.group
	}
	size, token := p.PageSize, p.PageToken
	p.PageSize, p.PageToken = nil, nil
	page, err := pageIn(&f, "alerts", p, size, token)
	if err != nil {
		return nil, err
	}
	if f.Clusters, err = clustersOf(ctx, p.Cluster); err != nil {
		return nil, err
	}
	all, total, err := h.Alerts.List(ctx, visibleTo(auth.CallerOf(ctx)), f)
	if err != nil {
		return nil, err
	}
	list := ListAlerts200JSONResponse{Items: []Alert{}, Total: total}
	for _, a := range all[:min(len(all), page.size)] {
		list.Items = append(list.Items, alertOf(a))
	}
	if len(all) > page.size {
		last := all[page.size-1]
		list.NextPageToken, err = encodePageToken(page.query, alerts.Position{Time: last.OpenedAt, ID: last.ID})
	}
	return list, err
}

func (h *handler) GetAlert(ctx context.Context, r GetAlertRequestObject) (GetAlertResponseObject, error) {
	if h.Alerts == nil {
		return nil, needsDatabase("Alerts")
	}
	caller := auth.CallerOf(ctx)
	d, err := h.Alerts.Get(ctx, visibleTo(caller), r.Alert)
	if errors.Is(err, alerts.ErrNotFound) {
		return nil, notFound("There is no such alert, or this API key can't see it")
	}
	if err != nil {
		return nil, err
	}
	a := alertOf(d.Alert)
	out := AlertDetail{
		ID: a.ID, Receiver: a.Receiver, State: a.State, Severity: a.Severity, Title: a.Title, Description: optional(d.Description),
		Cluster: a.Cluster, Workload: a.Workload, Unmatched: a.Unmatched, Generation: a.Generation, OpenedAt: a.OpenedAt, EndedAt: a.EndedAt,
		LastSeenAt: a.LastSeenAt, SignalCount: a.SignalCount, SourceURL: a.SourceURL,
		Signals: []AlertSignal{}, Messages: []AlertMessage{},
		ProposedFix: AlertFix{
			State: FixNotPossible, Reason: optional("NotSupported"), Message: optional("This version of Sartor doesn't work out what would fix an alert"),
		},
	}
	for _, s := range d.Signals {
		out.Signals = append(out.Signals, AlertSignal{
			Fingerprint: s.Fingerprint, State: AlertState(s.State), Severity: AlertSeverity(s.Severity), Title: s.Title,
			Description: optional(s.Description), Labels: s.Labels, SourceURL: optional(s.SourceURL),
			StartsAt: utcOf(s.StartsAt), EndsAt: utcOf(s.EndsAt), LastSeenAt: s.LastSeenAt.UTC(), SeenCount: s.SeenCount,
		})
	}
	admin := caller.May(auth.Administer, auth.Object{Cluster: d.Cluster})
	for _, m := range d.Messages {
		message := AlertMessage{Integration: m.Integration, Destination: optional(m.Destination), State: MessageState(m.State), At: m.At.UTC()}
		if admin {
			message.Error = optional(m.Error)
		}
		out.Messages = append(out.Messages, message)
	}
	return GetAlert200JSONResponse(out), nil
}

func (h *handler) ListIncidents(ctx context.Context, r ListIncidentsRequestObject) (ListIncidentsResponseObject, error) {
	if h.Alerts == nil {
		return nil, needsDatabase("Incidents")
	}
	p := r.Params
	f := alerts.Filter{Since: p.Since, Before: p.Before, States: texts(p.State)}
	size, token := p.PageSize, p.PageToken
	p.PageSize, p.PageToken = nil, nil
	page, err := pageIn(&f, "incidents", p, size, token)
	if err != nil {
		return nil, err
	}
	all, total, err := h.Alerts.Incidents(ctx, visibleTo(auth.CallerOf(ctx)), f)
	if err != nil {
		return nil, err
	}
	list := ListIncidents200JSONResponse{Items: []Incident{}, Total: total}
	for _, i := range all[:min(len(all), page.size)] {
		list.Items = append(list.Items, incidentOf(i))
	}
	if len(all) > page.size {
		last := all[page.size-1]
		list.NextPageToken, err = encodePageToken(page.query, alerts.Position{Time: last.StartedAt, ID: last.ID})
	}
	return list, err
}

func (h *handler) GetIncident(ctx context.Context, r GetIncidentRequestObject) (GetIncidentResponseObject, error) {
	if h.Alerts == nil {
		return nil, needsDatabase("Incidents")
	}
	i, err := h.Alerts.Incident(ctx, visibleTo(auth.CallerOf(ctx)), r.Incident)
	if errors.Is(err, alerts.ErrNotFound) {
		return nil, notFound("There is no such incident, or this API key can't see it")
	}
	if err != nil {
		return nil, err
	}
	return GetIncident200JSONResponse(incidentOf(*i)), nil
}

type page struct {
	size  int
	query string
}

// pageIn sets the page in f. It asks for one more than there is room for, which says
// whether there is another page.
func pageIn(f *alerts.Filter, operation string, params any, asked *PageSize, token *PageToken) (p page, err error) {
	if p.size, err = pageSize(asked); err != nil {
		return p, err
	}
	p.query = queryHash(operation, params)
	f.Limit = p.size + 1
	f.After, err = decodePageToken[alerts.Position](token, p.query)
	return p, err
}

func texts[T ~string](values *[]T) (out []string) {
	for _, v := range value(values, nil) {
		out = append(out, string(v))
	}
	return out
}

func alertOf(a alerts.Alert) Alert {
	out := Alert{
		ID: a.ID, Receiver: a.Receiver, State: AlertState(a.State), Severity: AlertSeverity(a.Severity), Title: a.Title,
		Cluster: optional(a.Cluster), Unmatched: optional(a.Unmatched), Generation: a.Generation, OpenedAt: a.OpenedAt.UTC(), EndedAt: utcOf(a.EndedAt),
		LastSeenAt: a.LastSeenAt.UTC(), SignalCount: a.SignalCount, SourceURL: optional(a.SourceURL),
	}
	if a.Name != "" {
		out.Workload = &WorkloadIdentity{Cluster: a.Cluster, Namespace: a.Namespace, Group: a.Group, Kind: a.Kind, Name: a.Name}
	}
	return out
}

func incidentOf(i alerts.Incident) Incident {
	out := Incident{
		ID: i.ID, Receiver: i.Receiver, ExternalID: optional(i.ExternalID), State: IncidentState(i.State), Severity: AlertSeverity(i.Severity),
		Title: i.Title, Restricted: i.Restricted, SourceURL: optional(i.SourceURL),
		StartedAt: i.StartedAt.UTC(), EndedAt: utcOf(i.EndedAt), LastSeenAt: i.LastSeenAt.UTC(),
	}
	return out
}
