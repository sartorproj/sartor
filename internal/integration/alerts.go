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
	// Key is what whoever sent this to the service calls it, or empty. It says whether that
	// was Sartor, see WasForwarded.
	Key string
	// Restricted means that the service only sends the id, because not everybody may
	// see it. Only the type, the fingerprint and the state are used then.
	Restricted bool
}
