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

// Package pagerdutyevents sends alerts to PagerDuty with its Events API v2.
package pagerdutyevents

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/forward"
	"github.com/sartorproj/sartor/internal/messages/compose"
)

const (
	prefix    = "SARTOR_PAGERDUTY_FORWARD"
	varKey    = "SARTOR_PAGERDUTY_FORWARD_ROUTING_KEY"
	varRegion = "SARTOR_PAGERDUTY_FORWARD_REGION"

	// maxBytes is below the 512 KB that PagerDuty accepts.
	maxBytes = 500_000
	// every keeps Sartor below the number of events that one key could always send.
	every = 500 * time.Millisecond
)

// addresses are those of the Events API, by region.
var addresses = map[string]string{"us": "https://events.pagerduty.com", "eu": "https://events.eu.pagerduty.com"}

var keyRE = regexp.MustCompile(`^[A-Za-z0-9]{32}$`)

// Provider is the Events API of PagerDuty.
var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "pagerduty-events", Name: "PagerDuty events",
		Kinds:   []integration.Kind{integration.Forwarding},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/alert-enrichment.md",
		Settings: append([]integration.Setting{
			{Variable: varKey, Secret: true, Required: true, Help: "The integration key of a service, or the routing key of an event orchestration, for the Events API v2"},
			{Variable: varRegion, Default: "us", Help: "The region of the account: us or eu"},
		}, forward.Settings(prefix)...),
	},
	New: newInstance,
}

type instance struct {
	deps         integration.Deps
	address, key string
	how          integration.ForwardingRules
}

func newInstance(env integration.Env, deps integration.Deps) (integration.Instance, error) {
	i := &instance{deps: deps, key: env.Get(varKey)}
	if !keyRE.MatchString(i.key) {
		return nil, fmt.Errorf("%s must have 32 letters and digits", varKey)
	}
	base, ok := addresses[env.Get(varRegion)]
	if !ok {
		return nil, fmt.Errorf("%s must be us or eu", varRegion)
	}
	i.address = base + "/v2/enqueue"
	var err error
	if i.how, err = forward.Read(env, prefix); err != nil {
		return nil, err
	}
	i.how.Receiver, i.how.Every = "pagerduty", every
	return i, nil
}

// CanCheck implements integration.Passive. There is no harmless event.
func (i *instance) CanCheck() bool { return false }

// Check implements integration.Instance.
func (i *instance) Check(context.Context) error { return integration.ErrNotSupported }

// Rules implements integration.Forwarder.
func (i *instance) Rules() integration.ForwardingRules { return i.how }

type event struct {
	RoutingKey string   `json:"routing_key"`
	Action     string   `json:"event_action"`
	Key        string   `json:"dedup_key"`
	Client     string   `json:"client,omitempty"`
	ClientURL  string   `json:"client_url,omitempty"`
	Payload    *payload `json:"payload,omitempty"`
	Links      []link   `json:"links,omitempty"`
}

type link struct {
	Href string `json:"href"`
	Text string `json:"text"`
}

type payload struct {
	Summary   string         `json:"summary"`
	Source    string         `json:"source"`
	Severity  string         `json:"severity"`
	Timestamp string         `json:"timestamp,omitempty"`
	Component string         `json:"component,omitempty"`
	Group     string         `json:"group,omitempty"`
	Class     string         `json:"class,omitempty"`
	Details   map[string]any `json:"custom_details,omitempty"`
}

// severityOf returns error for an unknown severity, which isn't treated as harmless.
func severityOf(s integration.Severity) string {
	switch s {
	case integration.Critical, integration.Warning, integration.Info:
		return string(s)
	}
	return "error"
}

// Forward implements integration.Forwarder.
func (i *instance) Forward(ctx context.Context, a integration.ForwardedAlert) error {
	return forward.Post(ctx, i.deps.HTTP, i.address, http.Header{"Accept": {"application/json"}}, a, maxBytes, i.render)
}

func (i *instance) render(p forward.Parts) any {
	e := event{RoutingKey: i.key, Action: "trigger", Key: p.Key}
	if p.Message.State == integration.Resolved {
		e.Action = "resolve"
		return e
	}
	e.Client, e.ClientURL = "Sartor", p.URL
	for _, l := range p.Message.Links {
		e.Links = append(e.Links, link{Href: l.URL, Text: l.Text})
	}
	e.Payload = &payload{
		Summary: p.Message.Title, Source: sourceOf(p), Severity: severityOf(p.Message.Severity),
		Component: p.Name, Group: p.Namespace, Class: p.Labels.Map()["alertname"], Details: details(p),
	}
	if p.StartsAt != nil {
		e.Payload.Timestamp = p.StartsAt.UTC().Format(time.RFC3339)
	}
	return e
}

// sourceOf names where it is as exactly as that is known.
func sourceOf(p forward.Parts) string {
	parts := []string{p.Cluster, p.Namespace, p.Kind, p.Name}
	return cmp.Or(strings.Trim(strings.Join(parts, "/"), "/"), "Sartor")
}

func details(p forward.Parts) map[string]any {
	d := map[string]any{}
	set := func(name, value string) {
		if value != "" {
			d[name] = value
		}
	}
	set("summary", p.Message.Text)
	set("cluster", p.Cluster)
	set("namespace", p.Namespace)
	if p.Name != "" {
		set("workload", p.Kind+"/"+p.Name)
	}
	set("sartor_severity", string(p.Message.Severity))
	set("sartor_alert", p.ID)
	set("note", p.Note)
	if len(p.Labels) > 0 {
		d["labels"] = p.Labels.Map()
	}
	facts := map[string]string{}
	for _, f := range p.Message.Facts {
		facts[f.Label] = f.Value
	}
	if len(facts) > 0 {
		d["facts"] = facts
	}
	changes := make([]string, 0, len(p.Message.Changes))
	for _, c := range p.Message.Changes {
		changes = append(changes, compose.Change(c))
	}
	if len(changes) > 0 {
		d["changes"] = changes
	}
	logs := map[string][]string{}
	for _, l := range p.Logs {
		logs[l.From] = append(logs[l.From], l.Lines...)
	}
	if len(logs) > 0 {
		d["logs"] = logs
	}
	return d
}
