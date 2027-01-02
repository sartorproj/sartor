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

package integration

import (
	"context"
	"net/http"
	"time"
)

// Receiver understands what a service sends to POST /api/v2/alert-receivers/{id}.
type Receiver interface {
	Instance
	// Verify checks who sent this body, before anything looks into it. It compares in
	// constant time, and accepts the previous secret too, as long as there is one.
	Verify(h http.Header, body []byte, now time.Time) error
	// Parse returns a delivery without signals for what it doesn't know, because
	// services add new types. It sends nothing. An error means that the body can't be
	// read.
	Parse(h http.Header, body []byte) (Delivery, error)
}

// Refresher is for receivers that can ask for the state of an alert, because deliveries
// can come late, twice or in another order.
type Refresher interface {
	// Refresh returns ErrNotSupported without the credential for it, and ErrGone if the
	// service doesn't have the alert any more.
	Refresh(ctx context.Context, t SignalType, fingerprint string) (Signal, error)
}

// Tracer is for receivers whose incidents don't say themselves which alerts they were opened for.
type Tracer interface {
	// SentTo returns the key of an alert in an incident that Sartor sent to the service, or "".
	SentTo(ctx context.Context, incident string) (string, error)
}

// Silent is for receivers that can be set up without what a delivery is checked with. Nobody
// can send them anything then.
type Silent interface {
	// Receives says whether deliveries can come.
	Receives() bool
}

// Receives tells whether deliveries for a receiver can come.
func Receives(r Receiver) bool {
	s, ok := r.(Silent)
	return !ok || s.Receives()
}

// Poller is for receivers that can list the incidents of their service, so that the service
// doesn't have to reach Sartor.
type Poller interface {
	// Polling says how to do that.
	Polling() Polling
	// Poll returns one page of the incidents that changed since a time. It can return more
	// than that, and the same ones again. An error is about the page and not about single
	// incidents.
	Poll(ctx context.Context, from PollFrom) (PollPage, error)
}

// Polling is how a service is asked for what changed.
type Polling struct {
	// Every is how often, or 0 if it isn't.
	Every time.Duration
	// Lookback is how far back the first time goes.
	Lookback time.Duration
}

// PollFrom says what to return.
type PollFrom struct {
	Since time.Time
	// Cursor is the Next of the page before, or empty for the first one. Only the provider
	// knows what it means.
	Cursor string
}

// PollPage is a part of the incidents.
type PollPage struct {
	Signals []Signal
	// Next is for the next page, or empty after the last one.
	Next string
	// At is the time of the service when it answered, or the zero time if it doesn't say.
	At time.Time
	// Account is the one that the credential is for, or empty if nothing says that. Each one
	// has another name, which can only be compared.
	Account string
	// Unreadable is how many incidents are left out, because they can't be read.
	Unreadable int
	// CutOff means that the service has more incidents, but doesn't list them.
	CutOff bool
	// Changed are the ids of incidents of which the service only says that they changed.
	Changed []string
}

// PollingOf returns how the service of an instance is asked, which is never for most.
func PollingOf(i Instance) Polling {
	p, ok := i.(Poller)
	if !ok {
		return Polling{}
	}
	return p.Polling()
}

// Delivery is one request.
type Delivery struct {
	// ID is that of the service, which is the same when it tries again, or a hash of
	// the body.
	ID      string
	Signals []Signal
	// LeftOut is how many alerts the service left out, because there were too many.
	LeftOut int
}

// SignalType is what a signal is about.
type SignalType string

// The types.
const (
	AlertSignal    SignalType = "alert"
	IncidentSignal SignalType = "incident"
)

// Signal is the state of an alert or an incident at some time. Everything in it comes
// from outside: who uses it limits its length and removes what looks like a credential.
type Signal struct {
	Type SignalType
	// Fingerprint is the same for everything about this alert of this receiver.
	Fingerprint string
	// GroupKey is the same for alerts that the service sends together, or empty.
	GroupKey string
	State    State
	Severity Severity
	Title    string
	// Description is plain text.
	Description string
	Labels      map[string]string
	// Cluster is what the label for it says, or empty. It isn't known whether there is
	// such a cluster.
	Cluster string
	// At is when the service says that this was the state, or the zero time if it
	// doesn't. An older state never replaces a newer one.
	At time.Time
	// StartsAt and EndsAt are nil when they aren't known.
	StartsAt, EndsAt *time.Time
	// SourceURL is where the service shows it, with https://, or empty.
	SourceURL string
	// Source is the id of what sent an alert to the service, and Key is what the service
	// tells repetitions of it apart by: the deduplication key of an alert, or the key of an
	// incident. They are empty when the service doesn't say them.
	Source, Key string
	// Alerts are those that an incident was opened for, as far as the service says so.
	Alerts []AlertRef
	// Restricted means that the service only sends the id, because not everybody may
	// see it. Only the type, the fingerprint and the state are used then.
	Restricted bool
}

// AlertRef is an alert that belongs to an incident. One of the two can be empty.
type AlertRef struct {
	// ID is the Fingerprint of the alert, and Key is its Signal.Key.
	ID, Key string
}
