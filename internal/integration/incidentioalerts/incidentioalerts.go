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

// Package incidentioalerts sends alerts to an HTTP alert source of incident.io.
package incidentioalerts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/forward"
	"github.com/sartorproj/sartor/internal/integration/hosted"
	"github.com/sartorproj/sartor/internal/messages/compose"
)

const (
	prefix    = "SARTOR_INCIDENTIO_FORWARD"
	varSource = "SARTOR_INCIDENTIO_FORWARD_SOURCE_ID"
	varToken  = "SARTOR_INCIDENTIO_FORWARD_TOKEN"
	varAPIKey = "SARTOR_INCIDENTIO_FORWARD_API_KEY"

	address = "https://api.incident.io"

	// maxBytes is a guess: incident.io documents no limit, but says when something is too large.
	maxBytes = 50_000
	// every is for the 120 events a minute that a source can get.
	every = 500 * time.Millisecond

	firing   = "firing"
	resolved = "resolved"
)

// Provider is an HTTP alert source of incident.io.
var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "incidentio-alerts", Name: "incident.io alert source",
		Kinds:   []integration.Kind{integration.Forwarding},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/alert-enrichment.md",
		Settings: append([]integration.Setting{
			{Variable: varSource, Required: true, Help: "The id of an HTTP alert source, which is the last part of its address"},
			{Variable: varToken, Secret: true, Required: true, Help: "The token of the alert source"},
			{Variable: varAPIKey, Secret: true, Help: "An API key that can only read. With it, Sartor adds what it finds out later to an alert that still fires there"},
		}, forward.Settings(prefix)...),
		Rights: []string{"View data", "View on-call resources"},
	},
	New: newInstance,
}

type instance struct {
	deps   integration.Deps
	source string
	header http.Header
	// api is nil without a key for it.
	api *hosted.API
	how integration.ForwardingRules
}

func newInstance(env integration.Env, deps integration.Deps) (integration.Instance, error) {
	i := &instance{deps: deps, source: env.Get(varSource)}
	if hosted.CheckID(i.source) != nil {
		return nil, fmt.Errorf("%s isn't the id of an alert source", varSource)
	}
	token := env.Get(varToken)
	if err := hosted.CheckCredential(varToken, token); err != nil {
		return nil, err
	}
	i.header = http.Header{"Authorization": {"Bearer " + token}, "Accept": {"application/json"}}
	if key := env.Get(varAPIKey); key != "" {
		if err := hosted.CheckCredential(varAPIKey, key); err != nil {
			return nil, err
		}
		i.api = hosted.NewAPI(deps.HTTP, address, http.Header{"Authorization": {"Bearer " + key}, "Accept": {"application/json"}})
	}
	var err error
	if i.how, err = forward.Read(env, prefix); err != nil {
		return nil, err
	}
	i.how.Receiver, i.how.Every = "incidentio", every
	return i, nil
}

// CanCheck implements integration.Passive. There is no harmless event.
func (i *instance) CanCheck() bool { return false }

// Check implements integration.Instance.
func (i *instance) Check(context.Context) error { return integration.ErrNotSupported }

// Rules implements integration.Forwarder.
func (i *instance) Rules() integration.ForwardingRules { return i.how }

// CanRead implements integration.StateReader.
func (i *instance) CanRead() bool { return i.api != nil }

// Fires implements integration.StateReader.
func (i *instance) Fires(ctx context.Context, key string) (bool, error) {
	if i.api == nil {
		return false, integration.ErrNotSupported
	}
	var answer struct {
		Alerts *[]struct {
			Key    string `json:"deduplication_key"`
			Source string `json:"alert_source_id"`
			Status string `json:"status"`
		} `json:"alerts"`
	}
	if err := i.api.Get(ctx, "/v2/alerts?page_size=50&deduplication_key%5Bis%5D="+url.QueryEscape(key), &answer); err != nil {
		return false, err
	}
	if answer.Alerts == nil {
		return false, hosted.ErrAnswer
	}
	fires := false
	for _, a := range *answer.Alerts {
		if a.Key != key || a.Source != i.source {
			continue
		}
		if a.Status != firing {
			return false, nil
		}
		fires = true
	}
	return fires, nil
}

type event struct {
	Title       string         `json:"title"`
	Status      string         `json:"status"`
	Key         string         `json:"deduplication_key"`
	Description string         `json:"description,omitempty"`
	SourceURL   string         `json:"source_url,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// Forward implements integration.Forwarder.
func (i *instance) Forward(ctx context.Context, a integration.ForwardedAlert) error {
	err := forward.Post(ctx, i.deps.HTTP, address+"/v2/alert_events/http/"+i.source, i.header, a, maxBytes, render)
	if errors.Is(err, integration.ErrGone) {
		return fmt.Errorf("%w: there is no alert source with the id in %s", err, varSource)
	}
	return err
}

func render(p forward.Parts) any {
	e := event{Title: p.Message.Title, Status: firing, Key: p.Key, Description: describe(p), SourceURL: p.URL, Metadata: map[string]any{
		"severity": cmp.Or(p.Message.Severity, integration.UnknownSeverity), "sartor_alert": p.ID,
	}}
	if p.Message.State == integration.Resolved {
		e.Status = resolved
	}
	for name, value := range map[string]string{"cluster": p.Cluster, "namespace": p.Namespace, "kind": p.Kind, "workload": p.Name} {
		if value != "" {
			e.Metadata[name] = value
		}
	}
	if p.StartsAt != nil {
		e.Metadata["starts_at"] = p.StartsAt.UTC().Format(time.RFC3339)
	}
	if len(p.Labels) > 0 {
		e.Metadata["labels"] = p.Labels.Map()
	}
	return e
}

// describe writes the message as Markdown.
func describe(p forward.Parts) string {
	var parts []string
	add := func(s string) {
		if s != "" {
			parts = append(parts, s)
		}
	}
	add(escape(p.Message.Text))
	facts := make([]string, 0, len(p.Message.Facts))
	for _, f := range p.Message.Facts {
		facts = append(facts, "- **"+escape(f.Label)+":** "+escape(f.Value))
	}
	add(strings.Join(facts, "\n"))
	if len(p.Message.Changes) > 0 {
		changes := append(make([]string, 0, 2+len(p.Message.Changes)), "**Changes**", "")
		for _, c := range p.Message.Changes {
			changes = append(changes, "- "+escape(compose.Change(c)))
		}
		add(strings.Join(changes, "\n"))
	}
	for _, l := range p.Logs {
		text := strings.Join(l.Lines, "\n")
		fence := "```"
		for strings.Contains(text, fence) {
			fence += "`"
		}
		add("**Logs of " + escape(l.From) + "**\n\n" + fence + "\n" + text + "\n" + fence)
	}
	add(escape(p.Note))
	var links []string
	for _, l := range p.Message.Links {
		if u, err := url.Parse(l.URL); err == nil && l.URL != p.URL {
			links = append(links, "["+escape(l.Text)+"](<"+strings.NewReplacer("<", "%3C", ">", "%3E", "\\", "%5C").Replace(u.String())+">)")
		}
	}
	add(strings.Join(links, "  \n"))
	return strings.Join(parts, "\n\n")
}

// special are the characters that could make text of others a link, a mention or markup.
const special = "\\`*_{}[]<>()#+-=.!|~:@&"

func escape(s string) string {
	var out strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			out.WriteString("  ") // It stays a line of its own.
		case r < 0x80 && strings.ContainsRune(special, r):
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}
	return out.String()
}
