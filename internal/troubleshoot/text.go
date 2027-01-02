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

package troubleshoot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/redact"
)

// maxShown is how many changes are in a message.
const maxShown = 5

// maxLines is how many lines of a description are in a message.
const maxLines = 10

// alertsLabel is above how many there are in the group.
const alertsLabel = "Alerts"

// sinceLabel is above when an alert began.
const sinceLabel = "Since"

// message is what people read about an alert. Texts of others are only in it as text: the
// integrations escape everything.
func (t *Troubleshooter) message(a *subject, e *Evidence) integration.Message {
	m := integration.Message{Title: oneLine(a.title, 120), Severity: integration.Severity(a.severity), State: integration.Resolved}
	switch a.state {
	case stateFiring:
		m.State = integration.Firing
	case stateLost:
		m.State = integration.UnknownState
	}
	var text []string
	if a.state == stateLost {
		text = append(text, "Nobody reports this alert any more, so it isn't known whether it is over.")
	}
	if d := short(strings.TrimSpace(redact.Text(a.description)), 600); d != "" {
		// Many short lines would leave no room for the cause.
		if lines := strings.Split(d, "\n"); len(lines) > maxLines {
			d = strings.Join(lines[:maxLines], "\n") + "\n…"
		}
		text = append(text, d)
	}
	m.Text = strings.Join(append(text, causeText(&e.Cause)), "\n\n")
	m.Facts = facts(a, e)
	lines, more := changeLines(a, e)
	if m.Changes = lines; more > 0 {
		m.Facts = append(m.Facts, integration.Fact{Label: "More changes", Value: strconv.Itoa(more) + ", which aren't in this message"})
	}
	m.Links = t.link("Open in Sartor", "alerts", a.id)
	if id := e.Cause.SartorChange; id != "" {
		m.Links = append(m.Links, t.link("Open the change", "changes", id)...)
	}
	if u, err := url.Parse(a.sourceURL); err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
		m.Links = append(m.Links, integration.Link{Text: "Open the source", URL: a.sourceURL})
	}
	return m
}

// Summary is what people read about an alert, and what it is about.
type Summary struct {
	integration.Message
	// URL is where Sartor shows it, or empty.
	URL                            string
	Cluster, Namespace, Kind, Name string
	StartsAt                       *time.Time
	Generation                     int32
	// Complete is true when nothing is being collected any more for the first time.
	Complete bool
}

// Summary returns what is known about an alert, or nil if there is none.
func (t *Troubleshooter) Summary(ctx context.Context, alert string) (*Summary, error) {
	var s *Summary
	err := t.DB.InTx(ctx, func(tx pgx.Tx) error {
		a, err := subjectOf(ctx, tx, alert)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		e, err := evidenceOf(ctx, tx, a)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, "SELECT count(*), count(*) FILTER (WHERE state = 'firing') FROM alert_signals WHERE alert_id = $1", alert).Scan(&a.signals, &a.firing)
		if err != nil {
			return err
		}
		s = &Summary{
			Message: t.message(a, e), Cluster: a.cluster, Namespace: a.namespace, Kind: a.kind, Name: a.name,
			StartsAt: e.StartsAt, Generation: a.generation, Complete: e.Complete,
		}
		for _, l := range t.link("", "alerts", a.id) {
			s.URL = l.URL
		}
		return nil
	})
	return s, err
}

func causeText(c *Cause) string {
	var lines []string
	switch c.Confidence {
	case Likely:
		lines = append(lines, "Likely cause: "+c.Summary)
	case Possible:
		lines = append(lines, "Possible cause: "+c.Summary)
	default:
		lines = append(lines, c.Summary)
	}
	for _, r := range c.Reasons {
		lines = append(lines, "• "+r)
	}
	if len(c.Missing) > 0 {
		lines = append(lines, "Not everything is known:")
		for _, m := range c.Missing {
			lines = append(lines, "• "+short(m, 250))
		}
	}
	return strings.Join(lines, "\n")
}

func facts(a *subject, e *Evidence) []integration.Fact {
	var out []integration.Fact
	add := func(label, v string) {
		if v != "" {
			out = append(out, integration.Fact{Label: label, Value: v})
		}
	}
	add("Cluster", cmp.Or(a.cluster, "not known"))
	if a.name != "" {
		add("Workload", a.kind+" "+a.namespace+"/"+a.name)
	} else {
		add("Workload", "not known: "+oneLine(cmp.Or(a.unmatched, "nothing in the alert names one"), 250))
	}
	if !a.aroundEnd {
		since := clock(a.started)
		if a.ended != nil && !a.isFiring() {
			since += ", for " + length(a.ended.Sub(a.started))
		}
		add(sinceLabel, since)
	}
	if a.signals > 1 {
		add(alertsLabel, fmt.Sprintf("%d, of which %s", a.signals, fire(a.firing)))
	}
	add("Memory", memoryOf(e))
	add("Restarts", restartsOf(e))
	for _, c := range e.Sizing.Containers {
		now, then := c.Current.Limits, c.Recommended.Limits
		if e.Cause.Kind == OutOfMemory && now != nil && then != nil && now.Memory != nil && then.Memory != nil && now.Memory.Cmp(*then.Memory) != 0 {
			add("Recommended", "memory limit of "+c.Container+": "+now.Memory.String()+" → "+then.Memory.String())
			break
		}
	}
	if c := openPullRequest(e.Sartor.Items); c != nil {
		add("Open pull request", "Sartor's #"+strconv.Itoa(c.Record.PRNumber))
	}
	for i := range e.Promotions.Items {
		// People here may see this cluster, and not that of Kargo.
		if p := &e.Promotions.Items[i]; p.Cluster == a.cluster {
			add("Promotion", p.Project+"/"+p.Stage+": "+p.Phase+", created "+a.apart(p.CreatedAt))
			break
		}
	}
	return out
}

// memoryOf returns the most that a container used before the alert, next to its limit.
func memoryOf(e *Evidence) string {
	most, name := 0.0, ""
	for _, c := range e.Usage.Containers {
		for _, p := range c.Memory {
			if p.Value != nil && *p.Value > most {
				most, name = *p.Value, c.Container
			}
		}
	}
	if name == "" {
		return ""
	}
	text := fmt.Sprintf("up to %.0f MiB measured in %s", most/(1<<20), name)
	for _, c := range e.Sizing.Containers {
		if l := c.Current.Limits; c.Container == name && l != nil && l.Memory != nil {
			text += fmt.Sprintf(", with a limit of %.0f MiB", l.Memory.AsApproximateFloat64()/(1<<20))
		}
	}
	return text
}

func restartsOf(e *Evidence) string {
	n := 0
	for _, c := range e.Usage.Containers {
		if c.Restarts != nil {
			n += int(*c.Restarts)
		}
	}
	// The metrics miss those of pods that are gone soon, so none isn't worth a line.
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("at least %d from %s to %s", n, e.Usage.From.UTC().Format("15:04"), e.Usage.Until.UTC().Format("15:04 UTC"))
}

// changeLines are the nearest changes, what changed before what failed, and how many more
// there are.
func changeLines(a *subject, e *Evidence) (out []integration.ChangeLine, more int) {
	all := make([]clusterchanges.Change, 0, len(e.Changes.Items)+len(e.Sartor.Applied))
	for _, c := range everything(a, e) {
		if c.Kind != appliedStep || c.At.Sub(a.started) >= -before {
			all = append(all, *c)
		}
	}
	list := slices.DeleteFunc(all, func(c clusterchanges.Change) bool {
		// The rollout that follows from a change says nothing more.
		return c.Kind == clusterchanges.Rollout && c.Reason == "Started" && slices.ContainsFunc(e.Changes.Items, func(o clusterchanges.Change) bool {
			return o.Kind == clusterchanges.Spec && o.Object == c.Object && !onlyReplicas(&o) && o.At.Sub(c.At).Abs() < time.Minute
		})
	})
	slices.SortStableFunc(list, func(x, y clusterchanges.Change) int {
		return rank(&x) - rank(&y)
	})
	more = max(len(list)-maxShown, 0)
	list = list[:len(list)-more]
	slices.SortStableFunc(list, func(x, y clusterchanges.Change) int { return x.At.Compare(y.At) })
	out = make([]integration.ChangeLine, 0, len(list))
	for i := range list {
		out = append(out, integration.ChangeLine{At: list[i].At, Text: short(describe(&list[i])+", "+a.apart(list[i].At), 280)})
	}
	return out, more
}

func rank(c *clusterchanges.Change) int {
	switch {
	case c.Kind == clusterchanges.KubernetesEvent && failures[c.Reason] == "":
		return 2
	case c.Kind == clusterchanges.KubernetesEvent, c.Reason == completed:
		return 1
	}
	return 0
}

func (t *Troubleshooter) link(text string, path ...string) []integration.Link {
	if t.PublicURL == "" {
		return nil
	}
	return []integration.Link{{Text: text, URL: strings.TrimSuffix(t.PublicURL, "/") + "/" + strings.Join(path, "/")}}
}

// ParsePublicURL checks the address of the UI. Empty stays empty.
func ParsePublicURL(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("it must be an address such as https://sartor.example.com, without a user, a query or a fragment")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

func clock(at time.Time) string { return at.UTC().Format("2006-01-02 15:04 UTC") }

func oneLine(s string, limit int) string {
	return short(strings.Join(strings.FieldsFunc(redact.Text(s), unicode.IsSpace), " "), limit)
}

func fire(n int) string {
	if n == 1 {
		return "1 fires"
	}
	return fmt.Sprintf("%d fire", n)
}
