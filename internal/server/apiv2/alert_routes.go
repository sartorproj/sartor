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
	"crypto/rand"
	"errors"
	"net/http"
	"strings"

	"github.com/sartorproj/sartor/internal/messages"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/troubleshoot"
)

const onlyEverything = "Routes are for all clusters, so this needs an API key for all of them"

// routeReader checks that the caller can see everything, because a route tells of
// clusters and namespaces.
func (h *handler) routeReader(ctx context.Context) error {
	if h.alertRoutes == nil {
		return needsDatabase("Routes for alerts")
	}
	if !visibleTo(auth.CallerOf(ctx)).All() {
		return &auth.Problem{Status: http.StatusForbidden, Code: auth.CodeForbidden, Detail: onlyEverything}
	}
	return nil
}

func (h *handler) routeWriter(ctx context.Context) error {
	if h.alertRoutes == nil {
		return needsDatabase("Routes for alerts")
	}
	switch limited, err := administrator(ctx); {
	case err != nil:
		return err
	case limited != nil:
		return &auth.Problem{Status: http.StatusForbidden, Code: auth.CodeForbidden, Detail: onlyEverything}
	}
	return h.routeReader(ctx)
}

func routeProblem(err error) error {
	var wrong *troubleshoot.InvalidError
	if errors.As(err, &wrong) {
		return invalid(strings.ToUpper(err.Error()[:1]) + err.Error()[1:])
	}
	return knownProblem(err, []known{
		{troubleshoot.ErrNoRoute, http.StatusNotFound, auth.CodeNotFound},
		{troubleshoot.ErrTooManyRoutes, http.StatusConflict, auth.CodeTooManyRoutes},
		{troubleshoot.ErrPositionTaken, http.StatusConflict, auth.CodePositionTaken},
		{troubleshoot.ErrNoRevision, http.StatusPreconditionRequired, auth.CodeRevisionRequired},
		{troubleshoot.ErrRevision, http.StatusPreconditionFailed, auth.CodeRevisionMismatch},
	})
}

func (h *handler) ListAlertRoutes(ctx context.Context, _ ListAlertRoutesRequestObject) (ListAlertRoutesResponseObject, error) {
	if err := h.routeReader(ctx); err != nil {
		return nil, err
	}
	all, err := h.alertRoutes.List(ctx)
	if err != nil {
		return nil, err
	}
	list := ListAlertRoutes200JSONResponse{Items: []AlertRoute{}}
	for _, r := range all {
		list.Items = append(list.Items, routeOf(r))
	}
	return list, nil
}

func (h *handler) GetAlertRoute(ctx context.Context, r GetAlertRouteRequestObject) (GetAlertRouteResponseObject, error) {
	if err := h.routeReader(ctx); err != nil {
		return nil, err
	}
	route, err := h.alertRoutes.Get(ctx, r.Route)
	if err != nil {
		return nil, routeProblem(err)
	}
	return GetAlertRoute200JSONResponse{Body: routeOf(route), Headers: GetAlertRoute200ResponseHeaders{ETag: etag(route.Revision)}}, nil
}

func (h *handler) PutAlertRoute(ctx context.Context, r PutAlertRouteRequestObject) (PutAlertRouteResponseObject, error) {
	if err := h.routeWriter(ctx); err != nil {
		return nil, err
	}
	condition, err := conditionIn(r.Params.IfMatch, r.Params.IfNoneMatch)
	if err != nil {
		return nil, policyProblem(err)
	}
	b := r.Body
	content := troubleshoot.Content{
		Description: value(b.Description, ""), Position: b.Position, Enabled: value(b.Enabled, true), Continue: value(b.Continue, false),
	}
	if m := b.Match; m != nil {
		content.Match = troubleshoot.Match{
			Receivers: value(m.Receivers, nil), Clusters: value(m.Clusters, nil), Namespaces: value(m.Namespaces, nil),
			Severities: texts(m.Severities), Labels: value(m.Labels, nil),
		}
	}
	for _, d := range b.Destinations {
		content.Destinations = append(content.Destinations, troubleshoot.Destination{Integration: d.Integration, Channel: value(d.Channel, "")})
	}
	if f := b.Fallback; f != nil {
		content.Fallback = &troubleshoot.Destination{Integration: f.Integration, Channel: value(f.Channel, "")}
	}
	route, created, err := h.alertRoutes.Put(ctx, r.Route, troubleshoot.Condition(condition), content)
	if err != nil {
		return nil, routeProblem(err)
	}
	if created {
		return PutAlertRoute201JSONResponse{Body: routeOf(route), Headers: PutAlertRoute201ResponseHeaders{ETag: etag(route.Revision)}}, nil
	}
	return PutAlertRoute200JSONResponse{Body: routeOf(route), Headers: PutAlertRoute200ResponseHeaders{ETag: etag(route.Revision)}}, nil
}

func (h *handler) DeleteAlertRoute(ctx context.Context, r DeleteAlertRouteRequestObject) (DeleteAlertRouteResponseObject, error) {
	if err := h.routeWriter(ctx); err != nil {
		return nil, err
	}
	revision, err := revisionIn(r.Params.IfMatch, troubleshoot.ErrRevision)
	if err == nil {
		err = h.alertRoutes.Delete(ctx, r.Route, revision)
	}
	if err != nil {
		return nil, routeProblem(err)
	}
	return DeleteAlertRoute204Response{}, nil
}

func (h *handler) TestAlertRoute(ctx context.Context, r TestAlertRouteRequestObject) (TestAlertRouteResponseObject, error) {
	if err := h.routeWriter(ctx); err != nil {
		return nil, err
	}
	keys, err := h.alertRoutes.Test(ctx, r.Route, strings.ToLower(rand.Text()))
	if err != nil {
		return nil, routeProblem(err)
	}
	list := TestAlertRoute202JSONResponse{Items: []Message{}}
	if len(keys) == 0 {
		return list, nil
	}
	found, err := h.messages.List(ctx, messages.Query{Keys: keys, Limit: len(keys)})
	if err != nil {
		return nil, err
	}
	for i := range found {
		list.Items = append(list.Items, messageOf(&found[i]))
	}
	return list, nil
}

func routeOf(r troubleshoot.Route) AlertRoute {
	m := r.Match
	out := AlertRoute{
		Name: r.Name, Description: optional(r.Description), Position: r.Position, Enabled: r.Enabled, Continue: r.Continue,
		Match: AlertMatch{Receivers: filled(m.Receivers), Clusters: filled(m.Clusters), Namespaces: filled(m.Namespaces)}, Destinations: []MessageDestination{},
		Revision: r.Revision, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(), CreatedBy: r.CreatedBy,
	}
	severities := make([]AlertSeverity, 0, len(m.Severities))
	for _, s := range m.Severities {
		severities = append(severities, AlertSeverity(s))
	}
	if out.Match.Severities = filled(severities); len(m.Labels) > 0 {
		out.Match.Labels = &m.Labels
	}
	for _, d := range r.Destinations {
		out.Destinations = append(out.Destinations, MessageDestination{Integration: d.Integration, Channel: optional(d.Channel)})
	}
	if f := r.Fallback; f != nil {
		out.Fallback = &MessageDestination{Integration: f.Integration, Channel: optional(f.Channel)}
	}
	return out
}
