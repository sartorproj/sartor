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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/webhook"
)

func (h *handler) ListAuditEvents(ctx context.Context, r ListAuditEventsRequestObject) (ListAuditEventsResponseObject, error) {
	scope := permitted(ctx)
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("audit-events", p)
	last, err := decodePageToken[audit.Position](token, query)
	if err != nil {
		return nil, err
	}
	q, err := auditQuery(scope, ExportAuditEventsParams{
		From: p.From, To: p.To, Cluster: p.Cluster, Namespace: p.Namespace, Action: p.Action, Actor: p.Actor,
		ObjectType: p.ObjectType, Object: p.Object, Result: p.Result, OperationID: p.OperationID,
	})
	if err != nil {
		return nil, err
	}
	q.After, q.Limit = last, size+1
	events, err := h.Audit.Events(ctx, q)
	if err != nil {
		return nil, err
	}
	list := ListAuditEvents200JSONResponse{Items: []AuditEvent{}}
	if len(events) > size {
		events = events[:size]
		end := events[size-1]
		if list.NextPageToken, err = encodePageToken(query, audit.Position{Time: end.Time, ID: end.ID}); err != nil {
			return nil, err
		}
	}
	list.Items = append(list.Items, events...)
	return list, nil
}

// auditQuery returns what both operations on events select.
func auditQuery(scope access.Scope, p ExportAuditEventsParams) (q audit.Query, err error) {
	q = audit.Query{
		Action: value(p.Action, ""), From: value(p.From, time.Time{}), To: value(p.To, time.Time{}), Actor: value(p.Actor, ""),
		Object: value(p.Object, ""), ObjectTypes: value(p.ObjectType, nil), OperationID: value(p.OperationID, ""),
	}
	for _, result := range value(p.Result, nil) {
		q.Results = append(q.Results, string(result))
	}
	if max(len(q.Actor), len(q.Object)) > maxAuditName {
		return q, invalid(fmt.Sprintf("actor and object can't be longer than %d bytes", maxAuditName))
	}
	switch {
	case q.Action != "" && !audit.ValidPattern(q.Action):
		return q, invalid("action: it is neither an action nor a group of them such as change.*")
	case p.From != nil && p.To != nil && !q.From.Before(q.To):
		return q, invalid("from must be before to")
	}
	q.Scope, err = narrowed(scope, p.Cluster, p.Namespace)
	return q, err
}

func (h *handler) ExportAuditEvents(ctx context.Context, r ExportAuditEventsRequestObject) (ExportAuditEventsResponseObject, error) {
	q, err := auditQuery(permitted(ctx), r.Params)
	if err != nil {
		return nil, err
	}
	return &auditExport{ctx: ctx, log: h.Audit, query: q, format: value(r.Params.Format, AuditExportJSONL)}, nil
}

const (
	// maxAuditName is the longest name in a filter.
	maxAuditName = 253
	// exportTimeout is how long an export can take, and writeTimeout how long the client can
	// take for a part of it.
	exportTimeout = 10 * time.Minute
	writeTimeout  = 30 * time.Second
	exportRoute   = http.MethodGet + " " + auth.PathV2 + "/audit-events:export"
)

// auditExport writes the events while they are read.
type auditExport struct {
	ctx    context.Context
	log    *audit.Log
	query  audit.Query
	format AuditExportFormat
}

// VisitExportAuditEventsResponse implements ExportAuditEventsResponseObject.
func (e *auditExport) VisitExportAuditEventsResponse(w http.ResponseWriter) error {
	out := bufio.NewWriterSize(patientWriter{w, http.NewResponseController(w).SetWriteDeadline}, 32<<10)
	kind, events := "application/x-ndjson", audit.NewJSONLines(out)
	if e.format == AuditExportCSV {
		kind, events = "text/csv; charset=utf-8", audit.NewTable(out)
	}
	begun := false
	err := e.log.Export(e.ctx, e.query, string(e.format), events, func() {
		begun = true
		w.Header().Set("Content-Type", kind)
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="audit-events-%s.%s"`, time.Now().UTC().Format("20060102T150405Z"), e.format))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
	})
	if err == nil {
		err = out.Flush()
	}
	switch {
	case err == nil:
		return nil
	case begun:
		log.FromContext(e.ctx).WithName("api").Error(err, "An export of the audit log was cut off")
		panic(http.ErrAbortHandler) // The client sees that something is missing.
	case errors.Is(err, audit.ErrTooManyExports):
		return &auth.Problem{Status: http.StatusTooManyRequests, Code: auth.CodeTooManyExports, Detail: "Too many exports run at the same time. Try again later"}
	}
	return err
}

// patientWriter gives the client some time for each part, however long all of them take.
type patientWriter struct {
	io.Writer
	setDeadline func(time.Time) error
}

func (w patientWriter) Write(p []byte) (int, error) {
	_ = w.setDeadline(time.Now().Add(writeTimeout)) // Not every writer has one.
	return w.Writer.Write(p)
}

func (h *handler) ListWebhooks(ctx context.Context, _ ListWebhooksRequestObject) (ListWebhooksResponseObject, error) {
	scope := permitted(ctx)
	webhooks, err := h.Webhooks.List(ctx, scope)
	if err != nil {
		return nil, err
	}
	list := ListWebhooks200JSONResponse{Items: []Webhook{}}
	for _, w := range webhooks {
		list.Items = append(list.Items, webhookOf(w))
	}
	return list, nil
}

func (h *handler) GetWebhook(ctx context.Context, r GetWebhookRequestObject) (GetWebhookResponseObject, error) {
	scope := permitted(ctx)
	w, err := h.Webhooks.Get(ctx, scope, r.Webhook)
	if err != nil {
		return nil, webhookProblem(err)
	}
	return GetWebhook200JSONResponse{Body: webhookOf(w), Headers: GetWebhook200ResponseHeaders{ETag: etag(w.Revision)}}, nil
}

// webhookSettings is WebhookSettings of the specification.
type webhookSettings struct{ webhook.Settings }

// UnmarshalJSON refuses what isn't in the specification: with a misspelled
// "clusters", or null, everything would be sent.
func (s *webhookSettings) UnmarshalJSON(data []byte) error {
	var given map[string]*json.RawMessage
	if err := json.Unmarshal(data, &given); err != nil {
		return err
	}
	if given == nil {
		return errors.New("null is not a webhook")
	}
	for name, value := range given {
		if value == nil {
			return fmt.Errorf("%q is null. Leave it out instead", name)
		}
	}
	var in struct {
		URL      *string   `json:"url"`
		Secret   *string   `json:"secret"`
		Actions  *[]string `json:"actions"`
		Clusters *[]string `json:"clusters"`
		Enabled  *bool     `json:"enabled"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&in); err != nil {
		return err
	}
	for name, values := range map[string]*[]string{"actions": in.Actions, "clusters": in.Clusters} {
		if values != nil && len(*values) == 0 {
			return errors.New(name + " is empty. Leave it out for all")
		}
		for _, v := range value(values, nil) {
			if !storable(v) {
				return errors.New(name + " has characters that no name has")
			}
		}
	}
	s.Settings = webhook.Settings{
		URL: in.URL, Secret: in.Secret, Actions: value(in.Actions, nil), Clusters: value(in.Clusters, nil), Enabled: value(in.Enabled, true),
	}
	return nil
}

func (h *handler) PutWebhook(ctx context.Context, r PutWebhookRequestObject) (PutWebhookResponseObject, error) {
	scope := permitted(ctx)
	revision, err := revisionIn(r.Params.IfMatch, webhook.ErrRevision)
	if err != nil {
		return nil, webhookProblem(err)
	}
	w, created, err := h.Webhooks.Put(ctx, scope, r.Webhook, revision, r.Body.Settings)
	if err != nil {
		return nil, webhookProblem(err)
	}
	if created {
		return PutWebhook201JSONResponse{Body: webhookOf(w), Headers: PutWebhook201ResponseHeaders{ETag: etag(w.Revision)}}, nil
	}
	return PutWebhook200JSONResponse{Body: webhookOf(w), Headers: PutWebhook200ResponseHeaders{ETag: etag(w.Revision)}}, nil
}

func (h *handler) DeleteWebhook(ctx context.Context, r DeleteWebhookRequestObject) (DeleteWebhookResponseObject, error) {
	scope := permitted(ctx)
	if err := h.Webhooks.Delete(ctx, scope, r.Webhook); err != nil {
		return nil, webhookProblem(err)
	}
	return DeleteWebhook204Response{}, nil
}

func (h *handler) TestWebhook(ctx context.Context, r TestWebhookRequestObject) (TestWebhookResponseObject, error) {
	scope := permitted(ctx)
	d, err := h.Webhooks.Test(ctx, scope, r.Webhook)
	if err != nil {
		return nil, webhookProblem(err)
	}
	return TestWebhook202JSONResponse(deliveryOf(d)), nil
}

func (h *handler) ListWebhookDeliveries(
	ctx context.Context, r ListWebhookDeliveriesRequestObject,
) (ListWebhookDeliveriesResponseObject, error) {
	scope := permitted(ctx)
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("webhook-deliveries "+r.Webhook, p)
	last, err := decodePageToken[int64](token, query)
	if err != nil {
		return nil, err
	}
	deliveries, err := h.Webhooks.Deliveries(ctx, scope, r.Webhook, string(value(p.State, "")), value(last, 0), size+1)
	if err != nil {
		return nil, webhookProblem(err)
	}
	list := ListWebhookDeliveries200JSONResponse{Items: []WebhookDelivery{}}
	if len(deliveries) > size {
		deliveries = deliveries[:size]
		if list.NextPageToken, err = encodePageToken(query, deliveries[size-1].ID); err != nil {
			return nil, err
		}
	}
	for _, d := range deliveries {
		list.Items = append(list.Items, deliveryOf(d))
	}
	return list, nil
}

// webhookProblem returns the answer to an error of the webhooks. All others are
// answered as everywhere.
func webhookProblem(err error) error {
	var wrong *webhook.InvalidError
	if errors.As(err, &wrong) {
		return invalid(err.Error())
	}
	return knownProblem(err, []known{
		{webhook.ErrNotFound, http.StatusNotFound, auth.CodeNotFound},
		{webhook.ErrNoKey, http.StatusNotImplemented, auth.CodeEncryptionRequired},
		{webhook.ErrDisabled, http.StatusConflict, auth.CodeWebhookDisabled},
		{webhook.ErrTooMany, http.StatusConflict, auth.CodeTooManyWebhooks},
		{webhook.ErrRevision, http.StatusPreconditionFailed, auth.CodeRevisionMismatch},
		{webhook.ErrOtherClusters, http.StatusForbidden, auth.CodeForbidden},
	})
}

// known is an error and its answer.
type known struct {
	err    error
	status int
	code   string
}

func knownProblem(err error, all []known) error {
	for _, k := range all {
		if errors.Is(err, k.err) {
			detail := k.err.Error()
			return &auth.Problem{Status: k.status, Code: k.code, Detail: strings.ToUpper(detail[:1]) + detail[1:]}
		}
	}
	return err
}

func etag(revision int64) *string { return new(`"` + strconv.FormatInt(revision, 10) + `"`) }

// revisionIn returns the revision in an ETag, nil without one, and mismatch for
// what is none.
func revisionIn(match *string, mismatch error) (*int64, error) {
	if match == nil {
		return nil, nil
	}
	n, err := strconv.ParseInt(strings.Trim(*match, `"`), 10, 64)
	if err != nil {
		return nil, mismatch
	}
	return &n, nil
}

func webhookOf(w webhook.Webhook) Webhook {
	out := Webhook{
		Name: w.Name, Endpoint: w.Endpoint, Enabled: w.Enabled, Revision: w.Revision,
		CreatedAt: w.CreatedAt.UTC(), UpdatedAt: w.UpdatedAt.UTC(), CreatedBy: w.CreatedBy,
	}
	if w.Actions != nil {
		out.Actions = &w.Actions
	}
	if w.Clusters != nil {
		out.Clusters = &w.Clusters
	}
	return out
}

func deliveryOf(d webhook.Delivery) WebhookDelivery {
	in := func(t *time.Time) *time.Time {
		if t == nil {
			return nil
		}
		return utc(*t)
	}
	return WebhookDelivery{
		ID: d.ID, EventID: d.EventID, Action: d.Action, State: WebhookDeliveryState(d.State), Attempts: d.Attempts,
		CreatedAt: d.CreatedAt.UTC(), NextAttemptAt: in(d.NextAttemptAt), LastAttemptAt: in(d.LastAttemptAt),
		LastStatus: d.LastStatus, LastError: optional(d.LastError), FinishedAt: in(d.FinishedAt),
	}
}
