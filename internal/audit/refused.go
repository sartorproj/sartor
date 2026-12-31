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
	"maps"
	"net/netip"
	"time"

	"github.com/sartorproj/sartor/internal/actor"
)

const (
	// refusedEvery is how often the same refusal is recorded.
	refusedEvery = time.Minute
	// maxRefusals limits what is kept in memory.
	maxRefusals = 10000
	// maxAddresses is how many addresses are told apart when nobody can sign in from them.
	maxAddresses = 100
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
	l.refuse(ctx, refusalKey{string(by.Kind), by.ID, by.Name, operation}, Event{
		Actor: by, Action: AccessRefused, Object: Object{Type: TypeOperation, Name: operation},
		Reason: "The caller has no right to do this",
	})
}

// SignInRefused records that somebody couldn't sign in with this way of signing in. Attempts with the
// same one from the same address are counted, and those from many addresses together.
func (l *Log) SignInRefused(ctx context.Context, way, reason string, details map[string]any) {
	if l == nil {
		return
	}
	key := refusalKey{kind: string(SessionRefused), id: network(RequestOf(ctx).Address), operation: way}
	l.mu.Lock()
	known := 0
	for other := range l.refusals {
		if other.kind == key.kind && other.operation == way {
			known++
		}
	}
	if l.refusals[key] == nil && known >= maxAddresses {
		key.id = "others"
	}
	l.mu.Unlock()
	l.refuse(ctx, key, Event{
		Actor: actor.Actor{Kind: actor.System, Name: "anonymous", Origin: actor.OriginUI}, Action: SessionRefused,
		Object: Object{Type: TypeSession}, Reason: reason, Details: details,
	})
}

// network returns address, or for IPv6 the network that a single person usually has.
func network(address string) string {
	ip, err := netip.ParseAddr(address)
	if err != nil || ip.Is4() {
		return address
	}
	prefix, _ := ip.Prefix(64)
	return prefix.String()
}

// refuse records e, or counts it when there was one with this key within the last minute.
func (l *Log) refuse(ctx context.Context, key refusalKey, e Event) {
	from := RequestOf(ctx)
	e.Result, e.RequestID, e.Address = Failed, from.ID, from.Address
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
		e.Details = attempts(e.Details, last.others)
	case last == nil && len(l.refusals) >= maxRefusals:
		l.mu.Unlock()
		l.log.Info("Too many refusals to record them all", "operation", key.operation, "actor", key.name)
		return
	}
	if l.refusals == nil {
		l.refusals = map[refusalKey]*refusal{}
	}
	l.refusals[key] = &refusal{recorded: now}
	l.mu.Unlock()
	l.After(ctx, e)
}

func attempts(details map[string]any, others int) map[string]any {
	all := map[string]any{"attempts": others}
	maps.Copy(all, details)
	return all
}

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
				r.event.Details = attempts(r.event.Details, r.others-1)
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
