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

package audit

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
)

// maxExports is how many exports run at once, because each keeps a connection to the
// database.
const maxExports = 2

// ErrTooManyExports means that others have to finish first.
var ErrTooManyExports = errors.New("too many exports run at the same time, try again later")

// Writer writes events in one format.
type Writer interface {
	Write(e *Event) error
	// Close writes what shows that nothing is missing.
	Close(events int) error
}

// Export writes the events that q selects, the newest first, as they are when it begins,
// and records that. begin is called before anything is written. An error after that only
// shows as the missing end.
func (l *Log) Export(ctx context.Context, q Query, format string, w Writer, begin func()) error {
	if l.exports.Add(1) > maxExports {
		l.exports.Add(-1)
		return ErrTooManyExports
	}
	defer l.exports.Add(-1)
	operation, err := l.Begin(ctx, Event{Action: LogExport, Object: Object{Type: TypeAuditLog}, Details: q.details(format)})
	if err != nil {
		return err
	}
	events := 0
	started := false
	start := func() {
		if !started {
			started = true
			begin()
		}
	}
	statement, args := q.sql()
	err = l.db.Stream(ctx, func(rows pgx.Rows) error {
		e, err := scanEvent(rows)
		if err != nil {
			return err
		}
		start()
		events++
		return w.Write(&e)
	}, statement, args...)
	if err == nil {
		start()
		err = w.Close(events)
	}
	reason := ""
	if err != nil {
		reason = err.Error()
	}
	operation.End(ctx, reason, map[string]any{"events": events})
	return err
}

func (q *Query) details(format string) map[string]any {
	filters := map[string]any{}
	for name, value := range map[string]string{"action": q.Action, "actor": q.Actor, "object": q.Object, "operationId": q.OperationID} {
		if value != "" {
			filters[name] = value
		}
	}
	for name, values := range map[string][]string{"objectType": q.ObjectTypes, "result": q.Results} {
		if len(values) > 0 {
			filters[name] = values
		}
	}
	for name, at := range map[string]time.Time{"from": q.From, "to": q.To} {
		if !at.IsZero() {
			filters[name] = at.UTC()
		}
	}
	if !q.Scope.All() {
		filters["places"] = placesOf(q.Scope)
	}
	return map[string]any{"format": format, "filters": filters}
}

// placesOf leaves out what a place isn't limited to.
func placesOf(scope access.Scope) (places []map[string][]string) {
	for _, p := range scope.Places() {
		place := map[string][]string{}
		for name, values := range map[string][]string{"clusters": p.Clusters, "namespaces": p.Namespaces} {
			if values != nil {
				place[name] = values
			}
		}
		places = append(places, place)
	}
	return places
}

type jsonLines struct{ *json.Encoder }

// NewJSONLines returns a Writer with one event per line.
func NewJSONLines(w io.Writer) Writer { return jsonLines{json.NewEncoder(w)} }

func (w jsonLines) Write(e *Event) error { return w.Encode(e) }

func (w jsonLines) Close(events int) error {
	return w.Encode(struct {
		Complete bool `json:"complete"`
		Events   int  `json:"events"`
	}{true, events})
}

type table struct {
	*csv.Writer
	started bool
}

// NewTable returns a Writer for CSV.
func NewTable(w io.Writer) Writer { return &table{Writer: csv.NewWriter(w)} }

// columns are those of the specification. More can only follow after them.
var columns = []string{
	"id", "time", "action", "result", "reason",
	"actorKind", "actorId", "actorName", "actorCredentialId", "actorOrigin", "actorClient",
	"address", "requestId", "operationId",
	"objectType", "objectId", "cluster", "namespace", "objectGroup", "objectKind", "objectName", "objectComponent",
	"changes", "details",
}

func (t *table) row(fields []string) error {
	if !t.started {
		t.started = true
		if err := t.Writer.Write(columns); err != nil {
			return err
		}
	}
	return t.Writer.Write(fields)
}

func (t *table) Write(e *Event) error {
	encoded := func(v any, empty bool) string {
		if empty {
			return ""
		}
		text, _ := json.Marshal(v) // It was read from JSON.
		return string(text)
	}
	fields := []string{
		e.ID, e.Time.Format(time.RFC3339Nano), string(e.Action), string(e.Result), e.Reason,
		string(e.Actor.Kind), e.Actor.ID, e.Actor.Name, e.Actor.CredentialID, e.Actor.Origin, e.Actor.Client,
		e.Address, e.RequestID, e.OperationID,
		e.Object.Type, e.Object.ID, e.Object.Cluster, e.Object.Namespace, e.Object.Group, e.Object.Kind, e.Object.Name, e.Object.Component,
		encoded(e.Changes, len(e.Changes) == 0), encoded(e.Details, len(e.Details) == 0),
	}
	for i, field := range fields {
		// A spreadsheet takes these for a formula.
		if field != "" && strings.ContainsRune("=+-@\t\r", rune(field[0])) {
			fields[i] = "'" + field
		}
	}
	return t.row(fields)
}

func (t *table) Close(events int) error {
	last := make([]string, len(columns))
	last[0], last[1] = "complete", strconv.Itoa(events)
	if err := t.row(last); err != nil {
		return err
	}
	t.Flush()
	return t.Error()
}
