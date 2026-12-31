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
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/troubleshoot"
)

// The logs around an alert. They can have secrets in them, so access.V2 needs ReadLogs.

// alertLogs is an answer that nothing on the way to the reader should keep.
type alertLogs struct{ GetAlertLogs200JSONResponse }

func (l alertLogs) VisitGetAlertLogsResponse(w http.ResponseWriter) error {
	w.Header().Set("Cache-Control", "no-store")
	return l.GetAlertLogs200JSONResponse.VisitGetAlertLogsResponse(w)
}

func (h *handler) GetAlertLogs(ctx context.Context, r GetAlertLogsRequestObject) (GetAlertLogsResponseObject, error) {
	if h.AlertLogs == nil {
		return nil, needsDatabase("The logs of alerts")
	}
	// Without any API keys, everybody has the role admin.
	if !auth.CallerOf(ctx).Authenticated {
		return nil, &auth.Problem{Status: http.StatusUnauthorized, Code: auth.CodeKeyRequired,
			Detail: `Logs always need an API key with the role operator, and this server has no API keys yet. "server keys create" makes one`}
	}
	alert, err := h.AlertLogs.Find(ctx, permitted(ctx), r.Alert)
	if errors.Is(err, alertlogs.ErrNotFound) {
		return nil, notFound("There is no alert " + r.Alert)
	}
	if err != nil {
		return nil, err
	}
	logs, err := h.AlertLogs.Logs(ctx, alert)
	if err != nil {
		return nil, err
	}
	out := GetAlertLogs200JSONResponse{Status: EvidenceStatus(logs.Status), Message: optional(logs.Message), Items: []ContainerLogs{}}
	var containers []string
	lines := 0
	for _, i := range logs.Items {
		item := ContainerLogs{
			Pod: i.Pod, Container: i.Container, Previous: i.Previous, Source: i.Source, Lines: []ContainerLogLine{},
			Truncated: i.Truncated, BeforeStart: optional(i.BeforeStart), Redacted: i.Redacted, ReadAt: i.ReadAt.UTC(),
		}
		if !i.ExpiresAt.IsZero() {
			item.ExpiresAt = new(i.ExpiresAt.UTC())
		}
		for _, l := range i.Lines {
			item.Lines = append(item.Lines, ContainerLogLine{Time: l.Time, Text: l.Text})
		}
		out.Items = append(out.Items, item)
		lines += len(i.Lines)
		if name := i.Pod + "/" + i.Container; !slices.Contains(containers, name) {
			containers = append(containers, name)
		}
	}
	if lines == 0 {
		return alertLogs{out}, nil // Nobody has read anything.
	}
	// Without a record of it, nobody gets to read them.
	err = h.Database.InTx(ctx, func(tx pgx.Tx) error {
		return audit.Record(ctx, tx, audit.Event{
			Action: audit.AlertLogsRead, Result: audit.Succeeded,
			Object: audit.Object{
				Type: audit.TypeAlert, ID: alert.ID, Cluster: alert.Cluster, Namespace: alert.Namespace,
				Group: alert.Group, Kind: alert.Kind, Name: alert.Name,
			},
			Details: map[string]any{"containers": containers, "lines": lines},
		})
	})
	if err != nil {
		return nil, err
	}
	return alertLogs{out}, nil
}

// logsOf says for the evidence whether there are logs of an alert, or returns nil.
func logsOf(s *alertlogs.Store) func(context.Context, string) (troubleshoot.Logs, error) {
	if s == nil {
		return nil
	}
	return func(ctx context.Context, alert string) (troubleshoot.Logs, error) {
		l, err := s.Summarize(ctx, alert)
		out := troubleshoot.Logs{Part: troubleshoot.Part{Status: troubleshoot.Status(l.Status), Message: l.Message}, Lines: l.Lines}
		if !l.ReadAt.IsZero() {
			out.CollectedAt = &l.ReadAt
		}
		if l.Lines > 0 && !l.ExpiresAt.IsZero() {
			out.ExpiresAt = &l.ExpiresAt
		}
		return out, err
	}
}
