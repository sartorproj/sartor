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

package pagerdutyevents

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

const key = "0123456789abcdef0123456789ABCDEF"

var settings = map[string]string{
	varKey: key, varRegion: "us", prefix + "_SEVERITIES": "critical,warning", prefix + "_MATCH": `team="payments"`, prefix + "_LOG_LINES": "5",
}

// service is the Events API as its documentation describes it.
func service(w http.ResponseWriter, r *http.Request) {
	var e event
	body, _ := io.ReadAll(r.Body)
	refuse := func(why string) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"status": "invalid event", "message": "Event object is invalid", "errors": ["`+why+`"]}`)
	}
	switch {
	case r.Method != http.MethodPost || r.URL.Path != "/v2/enqueue" || r.Header.Get("Content-Type") != "application/json":
		w.WriteHeader(http.StatusNotFound)
	case len(body) > 512*1024:
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	case json.Unmarshal(body, &e) != nil || e.RoutingKey != key:
		refuse("routing_key")
	case e.Key == "" || len(e.Key) > 255:
		refuse("dedup_key")
	case e.Action == "resolve":
		w.WriteHeader(http.StatusAccepted)
	case e.Action != "trigger" || e.Payload == nil || e.Payload.Summary == "" || len([]rune(e.Payload.Summary)) > 1024 || e.Payload.Source == "",
		!strings.Contains(" critical error warning info ", " "+e.Payload.Severity+" "):
		refuse("payload")
	default:
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"status": "success", "message": "Event processed", "dedup_key": "`+e.Key+`"}`)
	}
}

func read(t *testing.T, r integrationtest.Request) integrationtest.Forwarded {
	t.Helper()
	var e event
	require.NoError(t, json.Unmarshal(r.Body, &e))
	assert.Equal(t, "https://events.pagerduty.com/v2/enqueue", r.URL.String())
	got := integrationtest.Forwarded{Key: e.Key, Resolved: e.Action == "resolve"}
	if e.Payload != nil {
		got.Title = e.Payload.Summary
	}
	return got
}

func TestProvider(t *testing.T) {
	integrationtest.Run(t, integrationtest.Case{
		Provider: Provider, Settings: settings, Service: http.HandlerFunc(service),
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
	for _, wrong := range [][2]string{{varKey, key + "0"}, {varKey, "short"}, {varKey, strings.Repeat("-", 32)}, {varRegion, "mars"}} {
		require.ErrorContains(t, with(t, integration.Deps{}, wrong[0], wrong[1]).Err, wrong[0])
	}
}

func TestEvent(t *testing.T) {
	fake := integrationtest.NewFake(t, http.HandlerFunc(service))
	f := with(t, fake.Deps(), varRegion, "eu").Instance.(integration.Forwarder)
	a := integrationtest.ForwardedAlert()
	require.NoError(t, f.Forward(t.Context(), a))
	sent := fake.Requests()[0]
	assert.Equal(t, "events.eu.pagerduty.com", sent.URL.Host)
	assert.JSONEq(t, `{
		"routing_key": "`+key+`", "event_action": "trigger", "dedup_key": "sartor-alt_1-3",
		"client": "Sartor", "client_url": "https://sartor.example.com/alerts/alt_1",
		"links": [{"href": "https://sartor.example.com/alerts/alert_1", "text": "Open in Sartor"}],
		"payload": {
			"summary": "Memory of web is high", "source": "example-cluster/shop/Deployment/web", "severity": "critical", "timestamp": "2026-03-04T05:06:06Z",
			"component": "web", "group": "shop", "class": "MemoryHigh",
			"custom_details": {
				"summary": "It was killed twice", "cluster": "example-cluster", "namespace": "shop", "workload": "Deployment/web",
				"sartor_severity": "critical", "sartor_alert": "alt_1", "labels": {"alertname": "MemoryHigh", "team": "payments"},
				"facts": {"Cluster": "east", "Workload": "shop/web"}, "changes": ["2026-03-04 05:02 UTC  The image changed to 1.2.4"],
				"logs": {"web-1/app": ["starting", "out of memory"]}
			}
		}
	}`, string(sent.Body))

	a.Message.State = integration.Resolved
	require.NoError(t, f.Forward(t.Context(), a))
	assert.JSONEq(t, `{"routing_key": "`+key+`", "event_action": "resolve", "dedup_key": "sartor-alt_1-3"}`, string(fake.Requests()[0].Body))
	assert.Equal(t, "error", severityOf(integration.UnknownSeverity), "nobody knows that it is harmless")
}

// Checking the settings would need an alert that somebody gets.
func TestCheck(t *testing.T) {
	fake := integrationtest.NewFake(t, http.HandlerFunc(service))
	c := with(t, fake.Deps())
	assert.False(t, c.Instance.(integration.Passive).CanCheck())
	require.ErrorIs(t, c.Instance.Check(t.Context()), integration.ErrNotSupported)
	assert.Empty(t, fake.Requests())
}
