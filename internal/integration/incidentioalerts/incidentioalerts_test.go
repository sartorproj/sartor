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

package incidentioalerts

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

const (
	source = "01EXAMPLESOURCE00000000001"
	token  = "invented-source-token"
	apiKey = "invented-api-key"
)

var settings = map[string]string{
	varSource: source, varToken: token, varAPIKey: apiKey,
	prefix + "_SEVERITIES": "critical,warning", prefix + "_MATCH": `team="payments"`, prefix + "_LOG_LINES": "5",
}

// service is the API as its documentation describes it. alerts are those that it has.
func service(alerts string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch credential := r.Header.Get("Authorization"); r.Method + " " + r.URL.Path {
		case "POST /v2/alert_events/http/" + source:
			var e event
			switch {
			case credential != "Bearer "+token:
				w.WriteHeader(http.StatusUnauthorized)
			case json.NewDecoder(r.Body).Decode(&e) != nil || e.Title == "" || e.Status != firing && e.Status != resolved:
				w.WriteHeader(http.StatusUnprocessableEntity)
			default:
				w.WriteHeader(http.StatusAccepted)
				_, _ = fmt.Fprintf(w, `{"deduplication_key": %q, "message": "Event accepted for processing", "status": "success"}`, e.Key)
			}
		case "GET /v2/alerts":
			if credential != "Bearer "+apiKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"alerts": [`+alerts+`], "pagination_meta": {"page_size": 50}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func read(t *testing.T, r integrationtest.Request) integrationtest.Forwarded {
	t.Helper()
	var e event
	require.NoError(t, json.Unmarshal(r.Body, &e))
	assert.Equal(t, "https://api.incident.io/v2/alert_events/http/"+source, r.URL.String())
	return integrationtest.Forwarded{Key: e.Key, Title: e.Title, Resolved: e.Status == resolved, Text: e.Description}
}

func TestProvider(t *testing.T) {
	integrationtest.Run(t, integrationtest.Case{
		Provider: Provider, Settings: settings, Service: service(""),
		Forwarding: &integrationtest.Forwarding{Bytes: maxBytes, Read: read},
	})
}

func with(t *testing.T, deps integration.Deps, changes ...string) integration.Configured {
	t.Helper()
	all := maps.Clone(settings)
	for i := 0; i < len(changes); i += 2 {
		all[changes[i]] = changes[i+1]
	}
	return Provider.Configure(func(name string) (string, bool) { v, ok := all[name]; return v, ok }, deps)
}

func TestSettings(t *testing.T) {
	for _, wrong := range [][2]string{{varSource, "../x"}, {varSource, "a?token=b"}, {varToken, "with a space"}, {varAPIKey, "with\nline"}} {
		require.ErrorContains(t, with(t, integration.Deps{}, wrong[0], wrong[1]).Err, wrong[0])
	}
	assert.False(t, with(t, integration.Deps{}, varAPIKey, "").Instance.(integration.StateReader).CanRead())
}

func TestEvent(t *testing.T) {
	fake := integrationtest.NewFake(t, service(""))
	f := with(t, fake.Deps()).Instance.(integration.Forwarder)
	require.NoError(t, f.Forward(t.Context(), integrationtest.ForwardedAlert()))
	var got map[string]any
	require.NoError(t, json.Unmarshal(fake.Requests()[0].Body, &got))
	description := got["description"]
	delete(got, "description")
	assert.Equal(t, map[string]any{
		"title": "Memory of web is high", "status": "firing", "deduplication_key": "sartor-alt_1-3", "source_url": "https://sartor.example.com/alerts/alt_1",
		"metadata": map[string]any{
			"severity": "critical", "sartor_alert": "alt_1", "cluster": "example-cluster", "namespace": "shop", "kind": "Deployment", "workload": "web",
			"starts_at": "2026-03-04T05:06:06Z", "labels": map[string]any{"alertname": "MemoryHigh", "team": "payments"},
		},
	}, got)
	assert.Equal(t, `It was killed twice

- **Cluster:** east
- **Workload:** shop/web

**Changes**

- 2026\-03\-04 05\:02 UTC  The image changed to 1\.2\.4

**Logs of web\-1/app**

`+"```\nstarting\nout of memory\n```"+`

[Open in Sartor](<https://sartor.example.com/alerts/alert_1>)`, description)
}

var escaped = regexp.MustCompile(`\\.`)

// What others write can't become a link, a mention or something else.
func TestMarkup(t *testing.T) {
	fake := integrationtest.NewFake(t, service(""))
	f := with(t, fake.Deps()).Instance.(integration.Forwarder)
	for _, markup := range []string{"[here](https://evil.example.com)", "<@U1>", "@channel", "https://evil.example.com", "# Title", "**bold**", "<img src=x>", "![x](y)", "`code`", `\[a](b)`} {
		a := integrationtest.ForwardedAlert()
		a.Message.Text, a.Message.Links[0].Text = markup, markup
		a.Message.Facts = []integration.Fact{{Label: markup, Value: markup}}
		a.Message.Changes[0].Text = markup
		a.Logs = []integration.LogExcerpt{{From: markup, Lines: []string{"safe"}}}
		require.NoError(t, f.Forward(t.Context(), a))
		assert.NotContains(t, escaped.ReplaceAllString(read(t, fake.Requests()[0]).Text, ""), markup)
	}
	a := integrationtest.ForwardedAlert()
	a.Logs = []integration.LogExcerpt{{From: "a", Lines: []string{"```", "````", "@channel"}}}
	require.NoError(t, f.Forward(t.Context(), a))
	assert.Contains(t, read(t, fake.Requests()[0]).Text, "`````\n```\n````\n@channel\n`````", "a log can't end its own block")
}

func TestFires(t *testing.T) {
	one := func(source, key, status string) string {
		return fmt.Sprintf(`{"id": "1", "alert_source_id": %q, "deduplication_key": %q, "status": %q}`, source, key, status)
	}
	for alerts, want := range map[string]bool{
		"": false, one(source, "k", firing): true, one(source, "k", resolved): false, one(source, "k", "new"): false,
		one(source, "another", firing): false, one("01OTHER", "k", firing): false,
		one(source, "k", firing) + "," + one("01OTHER", "k", resolved): true,
		one(source, "k", firing) + "," + one(source, "k", resolved):    false,
	} {
		fake := integrationtest.NewFake(t, service(alerts))
		got, err := with(t, fake.Deps()).Instance.(integration.StateReader).Fires(t.Context(), "k")
		require.NoError(t, err)
		assert.Equal(t, want, got, alerts)
		assert.Equal(t, "k", fake.Requests()[0].URL.Query().Get("deduplication_key[is]"))
	}
	for status, answer := range map[int]string{http.StatusOK: `{}`, http.StatusBadGateway: ``} {
		fake := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
		}))
		fires, err := with(t, fake.Deps()).Instance.(integration.StateReader).Fires(t.Context(), "k")
		require.ErrorIs(t, err, integration.ErrUnavailable)
		assert.False(t, fires, "an update could open it again")
	}
	r := with(t, integration.Deps{}, varAPIKey, "").Instance.(integration.StateReader)
	assert.False(t, r.CanRead())
	_, err := r.Fires(t.Context(), "k")
	assert.ErrorIs(t, err, integration.ErrNotSupported)
}

func TestAnswers(t *testing.T) {
	status := http.StatusNotFound
	fake := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	f := with(t, fake.Deps()).Instance.(integration.Forwarder)
	err := f.Forward(t.Context(), integrationtest.ForwardedAlert())
	require.ErrorIs(t, err, integration.ErrGone)
	require.ErrorContains(t, err, varSource)
	status = http.StatusPaymentRequired
	assert.ErrorIs(t, f.Forward(t.Context(), integrationtest.ForwardedAlert()), integration.ErrUnauthorized, "it is as wrong for all alerts")
}

// Checking the settings would need an alert that somebody gets.
func TestCheck(t *testing.T) {
	fake := integrationtest.NewFake(t, service(""))
	c := with(t, fake.Deps())
	assert.False(t, c.Instance.(integration.Passive).CanCheck())
	require.ErrorIs(t, c.Instance.Check(t.Context()), integration.ErrNotSupported)
	assert.Empty(t, fake.Requests())
}
