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
	"fmt"
	"strings"
	"time"
)

// Forwarder sends alerts on to a service that decides who hears of them, such as one for
// incidents. It adds nothing of its own, and never sends anything by itself.
type Forwarder interface {
	Instance
	Rules() ForwardingRules
	// Forward says that an alert fires or is resolved. The service takes everything with
	// the same key for the same alert.
	Forward(ctx context.Context, a ForwardedAlert) error
}

// StateReader is for forwarders that can tell whether an alert still fires in the service.
// Only then can one be updated without opening it again after somebody resolved it there.
type StateReader interface {
	// CanRead says whether there is a credential for it.
	CanRead() bool
	// Fires returns false for one that is resolved there, or that isn't there.
	Fires(ctx context.Context, key string) (bool, error)
}

// ForwardingRules say which alerts are sent to a service, and how.
type ForwardingRules struct {
	// Receiver is the id of the integration that gets alerts and incidents from the same
	// service.
	Receiver string
	// Matches tells whether an alert with this severity is sent. labels are those of its
	// signals that fire.
	Matches func(severity Severity, labels []map[string]string) bool
	// Filter stands for the settings behind Matches.
	Filter string
	// LogLines is how many lines of logs are sent along, or 0 for none.
	LogLines int
	// Every is the shortest time between two requests.
	Every time.Duration
}

// ForwardedAlert is an alert with what is known about it. Like a Message it is plain text in
// parts, which the provider formats, escapes and shortens.
type ForwardedAlert struct {
	// Key is from ForwardKey.
	Key string
	// ID is that of the alert in Sartor.
	ID string
	// Message has the title, the state, the severity and what was found out. For an alert that
	// was deleted, it only has a title and a state.
	Message Message
	// URL is where Sartor shows it, or empty.
	URL                            string
	StartsAt                       *time.Time
	Cluster, Namespace, Kind, Name string
	// Labels are the original ones. One that differs within the group has several values.
	Labels map[string]string
	Logs   []LogExcerpt
}

// LogExcerpt has lines of one log, without what looks like a credential.
type LogExcerpt struct {
	// From names the container.
	From  string
	Lines []string
}

// forwardPrefix marks what Sartor sent. Nothing with it is taken for a new alert when it comes
// back, whichever Sartor it is from.
const forwardPrefix = "sartor-alt_"

// ForwardKey is the key of an alert in the services that it is forwarded to. Each time it
// fires has another one: a service can take what comes with the key of a resolved alert for
// that one, and then nobody would hear that it fires again.
func ForwardKey(alert string, generation int32) string {
	return fmt.Sprintf("sartor-%s-%d", alert, generation)
}

// WasForwarded tells whether a Sartor made this key.
func WasForwarded(key string) bool { return strings.HasPrefix(key, forwardPrefix) }

// ForwardedID returns the id of the alert that a key was made for, or "". The alert can be
// one of another Sartor.
func ForwardedID(key string) string {
	if !WasForwarded(key) {
		return ""
	}
	id := strings.TrimPrefix(key, "sartor-")
	return id[:max(strings.LastIndexByte(id, '-'), 0)]
}
