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
	"time"

	"github.com/sartorproj/sartor/internal/actor"
)

const (
	// refusedEvery is how often the same refusal is recorded.
	refusedEvery = time.Minute
	// maxRefusals limits what is kept in memory.
	maxRefusals = 10000
)

// refusalKey is who tried what.
type refusalKey struct{ kind, id, name, operation string }

type refusal struct {
	// event is what the last attempt would be recorded as.
	event    Event
	recorded time.Time
	// others are the attempts since then.
	others int
}

// Refused records that somebody tried to change something without the right to. Who does
// that again and again fills neither the database nor the disk.
func (l *Log) Refused(ctx context.Context, operation string) {
	if l == nil {
		return
	}
	by := actor.From(ctx)
	key := refusalKey{string(by.Kind), by.ID, by.Name, operation}
	from := RequestOf(ctx)
	e := Event{
		Actor: by, Action: AccessRefused, Object: Object{Type: TypeOperation, Name: operation}, Result: Failed,
		Reason: "The caller has no right to do this", RequestID: from.ID, Address: from.Address,
	}
	now := time.Now()
	l.mu.Lock()
	last := l.refusals[key]
	switch {
	case last != nil && now.Sub(last.recorded) < refusedEvery:
		last.others++
		e.Time = now
		last.event = e
		l.mu.Unlock()
		return
	case last != nil && last.others > 0:
		e.Details = attempts(last.others)
	case last == nil && len(l.refusals) >= maxRefusals:
		l.mu.Unlock()
		l.log.Info("Too many refusals to record them all", "operation", operation, "actor", by.Name)
		return
	}
	if l.refusals == nil {
		l.refusals = map[refusalKey]*refusal{}
	}
	l.refusals[key] = &refusal{recorded: now}
	l.mu.Unlock()
	l.After(ctx, e)
}

func attempts(others int) map[string]any { return map[string]any{"attempts": others} }

// flushRefusals records the attempts that no other one followed, all of them at the end.
func (l *Log) flushRefusals(ctx context.Context, now time.Time, all bool) {
	var due []Event
	l.mu.Lock()
	for key, r := range l.refusals {
		if !all && now.Sub(r.recorded) < refusedEvery {
			continue
		}
		if r.others > 0 {
			// The last one is the event itself.
			if r.others > 1 {
				r.event.Details = attempts(r.others - 1)
			}
			due = append(due, r.event)
		}
		delete(l.refusals, key)
	}
	l.mu.Unlock()
	for _, e := range due {
		l.After(ctx, e)
	}
}
