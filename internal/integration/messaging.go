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
	"time"
)

// Messenger posts messages. It adds nothing of its own, and never posts anything by
// itself.
type Messenger interface {
	Instance
	Limits() MessageLimits
	// ValidateDestination returns an error for a destination that can't exist. It
	// sends nothing.
	ValidateDestination(Destination) error
	// Post sends a message. The reference is empty when the service doesn't have one.
	Post(ctx context.Context, to Destination, m Message) (Ref, error)
	// Update replaces a message, or returns ErrNotSupported where that isn't possible.
	Update(ctx context.Context, ref Ref, m Message) error
}

// MessageLimits is what the service allows.
type MessageLimits struct {
	// Bytes is the size of the longest message. The provider leaves out the last
	// changes and facts of longer ones, and says so in the message.
	Bytes int
	// Every is the shortest time between two messages to a destination.
	Every time.Duration
	// CanUpdate and CanThread say whether Update and Message.Thread do something.
	CanUpdate, CanThread bool
}

// Destination is where a message goes.
type Destination struct {
	// Channel is the id of a channel, or empty for the one in the settings.
	Channel string
}

// Ref names a message in the words of the service. It is stored, and not secret.
type Ref string

// Severity is how bad it is.
type Severity string

// The severities. An unknown one is shown as such, and isn't treated as harmless.
const (
	Critical        Severity = "critical"
	Warning         Severity = "warning"
	Info            Severity = "info"
	UnknownSeverity Severity = "unknown"
)

// State is whether it is still going on.
type State string

// The states.
const (
	Firing   State = "firing"
	Resolved State = "resolved"
	// UnknownState is for signals about incidents that are Restricted, when the service
	// doesn't say whether they are over.
	UnknownState State = "unknown"
	// NoState is for messages that aren't about an alert.
	NoState State = ""
)

// Message is plain text in parts. The provider formats and escapes it: no part of it can
// become a link, a mention or markup.
//
// There is no part for logs, and there must never be one. Only a ForwardedAlert can have some.
type Message struct {
	// Key is the same when a message is sent again, for services that can recognize it.
	Key      string
	Severity Severity
	State    State
	Title    string
	Text     string
	// Facts are at most 10, and Changes at most 5.
	Facts   []Fact
	Changes []ChangeLine
	// Links lead only to Sartor and to where the alert came from.
	Links []Link
	// Thread is the message to answer to, or empty.
	Thread Ref
}

// Fact is such as "Cluster" and its name.
type Fact struct{ Label, Value string }

// ChangeLine is something that changed before an alert.
type ChangeLine struct {
	At   time.Time
	Text string
}

// Link is a link with a text.
type Link struct{ Text, URL string }
