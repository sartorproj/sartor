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
package alerts

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/redact"
)

const (
	maxID          = 512
	maxDeliveryID  = 256
	maxTitle       = 300
	maxDescription = 4000
	maxLabels      = 64
	maxLabelName   = 128
	maxLabelValue  = 1000
	maxURL         = 2000
	// maxRefs is how many alerts of an incident are kept.
	maxRefs = 100

	redacted = "REDACTED"
	noTitle  = "Alert without a title"
	// restrictedAlert is the title of those that the service doesn't show to everybody.
	restrictedAlert = "Restricted alert"
)

// secretNameRE matches labels that have a credential if somebody made a mistake.
var secretNameRE = regexp.MustCompile(`(?i)(password|passwd|token|api_?key)$`)

// clean returns the signals as they can be stored and shown, whatever is in them, and at
// most one for each fingerprint.
func (a *Alerts) clean(receiver string, signals []integration.Signal, now time.Time) []integration.Signal {
	l := a.locatorOf(receiver)
	var out []integration.Signal
	at := map[string]int{}
	for _, s := range signals {
		s = cleanSignal(s, l, now)
		key := string(s.Type) + " " + s.Fingerprint
		i, ok := at[key]
		switch {
		case !ok:
			at[key] = len(out)
			out = append(out, s)
		case !stateTime(s).Before(stateTime(out[i])):
			out[i] = s
		}
	}
	return out
}

func cleanSignal(s integration.Signal, l Locator, now time.Time) integration.Signal {
	s.Fingerprint = identifier(s.Fingerprint, maxID)
	// The clock of the service can be wrong. Nothing happened in the future.
	if s.At.After(now) {
		s.At = now
	}
	s.StartsAt, s.EndsAt = notAfter(s.StartsAt, now), notAfter(s.EndsAt, now)
	if s.State == integration.Firing {
		s.EndsAt = nil
	}
	s.Key = identifier(s.Key, maxID)
	if s.Restricted {
		title := restrictedAlert
		if s.Type == integration.IncidentSignal {
			title, s.Key = "Restricted incident", ""
		}
		return integration.Signal{
			Type: s.Type, Fingerprint: s.Fingerprint, State: s.State, At: s.At, StartsAt: s.StartsAt, EndsAt: s.EndsAt,
			Restricted: true, Severity: integration.UnknownSeverity, Title: title, Key: s.Key,
		}
	}
	switch s.Severity {
	case integration.Critical, integration.Warning, integration.Info:
	default:
		s.Severity = integration.UnknownSeverity
	}
	s.Title = cmp.Or(text(strings.Join(strings.Fields(s.Title), " "), maxTitle), noTitle)
	s.Description = text(s.Description, maxDescription)
	s.Cluster = shorten(printable(s.Cluster), maxLabelValue)
	s.SourceURL = link(s.SourceURL)
	s.Labels = cleanLabels(s.Labels, l)
	s.Source, s.Key = optionalID(s.Source), optionalID(s.Key)
	refs := s.Alerts
	s.Alerts = nil
	for _, r := range refs[:min(len(refs), maxRefs)] {
		s.Alerts = append(s.Alerts, integration.AlertRef{ID: optionalID(r.ID), Key: optionalID(r.Key)})
	}
	return s
}

// optionalID returns an id that can be missing.
func optionalID(id string) string {
	if id == "" {
		return ""
	}
	return identifier(id, maxID)
}

// cleanLabels leaves out labels if there are too many, but never those that say what the
// signal is about. Without them it would look like one of another cluster or workload.
func cleanLabels(all map[string]string, l Locator) map[string]string {
	names := slices.Sorted(maps.Keys(all))
	slices.SortStableFunc(names, func(x, y string) int {
		return cmp.Compare(rank(x, l), rank(y, l))
	})
	labels := map[string]string{}
	for _, name := range names {
		if len(labels) == maxLabels {
			break
		}
		shown := shorten(printable(name), maxLabelName)
		if _, ok := all[shown]; ok && shown != name {
			continue // It may not replace the one that really has this name.
		}
		value := text(all[name], maxLabelValue)
		switch {
		case places(l, name):
			// It has to stay the name of the cluster, whatever that looks like.
			value = shorten(printable(all[name]), maxLabelValue)
		case secretNameRE.MatchString(name):
			value = redacted
		}
		if value == "" && strings.TrimSpace(all[name]) != "" {
			value = "…" // An empty one would say that there is no such label.
		}
		labels[shown] = value
	}
	return labels
}

// rank is lower for labels that have to stay.
func rank(name string, l Locator) int {
	switch {
	case places(l, name):
		return 0
	case name == labelAlertName || slices.Contains(subjectLabels, name):
		return 1
	}
	return 2
}

// stateTime is when the signal got its state, as far as that is known.
func stateTime(s integration.Signal) time.Time {
	switch {
	case !s.At.IsZero():
		return s.At
	case s.State == integration.Firing && s.StartsAt != nil:
		return *s.StartsAt
	case s.State != integration.Firing && s.EndsAt != nil:
		return *s.EndsAt
	}
	return time.Time{}
}

func notAfter(t *time.Time, now time.Time) *time.Time {
	if t == nil || !t.After(now) {
		return t
	}
	return &now
}

// identifier returns an id as it is, or a hash of it if it can't be stored.
func identifier(id string, limit int) string {
	if len(id) <= limit && printable(id) == id {
		return id
	}
	hash := sha256.Sum256([]byte(id))
	return "sha256-" + hex.EncodeToString(hash[:])
}

// text returns s without what looks like a credential.
func text(s string, limit int) string {
	// Looking at more than is kept would only take time, but a credential that is cut
	// in half isn't recognized.
	return strings.TrimSpace(shorten(redact.Text(shorten(printable(s), 2*limit)), limit))
}

// printable returns s without what a database or a terminal can't take.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) && r != utf8.RuneError && !unicode.Is(unicode.Bidi_Control, r) {
			return r
		}
		return -1
	}, s)
}

func shorten(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	limit -= len("…")
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "…"
}

// link returns an address that people can follow, or "".
func link(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Host == "" || len(address) > maxURL || printable(address) != address {
		return ""
	}
	u.User = nil
	address = u.String()
	if strings.Contains(address, "@") {
		return "" // It is in a password that ends the host early, and a part of that would stay.
	}
	if redact.HasSecret(address) {
		u.RawQuery, u.Fragment, u.RawFragment = "", "", ""
		if address = u.String(); redact.HasSecret(address) {
			return "" // Its parts can't be told apart.
		}
	}
	return address
}
