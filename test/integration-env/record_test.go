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

package integrationenv

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordsDir is where the tests keep what helps to find out why they failed.
// CI uploads it then.
const recordsDir = "../../bin/integration-records"

// delivery is a notification as Alertmanager sent it.
type delivery struct {
	At     time.Time `json:"at"`
	Status string    `json:"status"`
	Reason string    `json:"notification_reason"`
	Alerts []struct {
		Status      string            `json:"status"`
		Labels      map[string]string `json:"labels"`
		StartsAt    time.Time         `json:"startsAt"`
		EndsAt      time.Time         `json:"endsAt"`
		Fingerprint string            `json:"fingerprint"`
	} `json:"alerts"`
}

// The collector logs a delivery as a record of a few lines.
var recordedDelivery = regexp.MustCompile(`(?m)^ObservedTimestamp: (.+) UTC$(?:\n.*)*?\nBody: Str\((.*)\n?\)$`)

// readDeliveries returns the deliveries about the story in the log of the
// collector, which gets the same ones as Sartor.
func readDeliveries(log string) ([]delivery, error) {
	var found []delivery
	for _, m := range recordedDelivery.FindAllStringSubmatch(log, -1) {
		var d delivery
		if err := json.Unmarshal([]byte(m[2]), &d); err != nil {
			return nil, err
		}
		at, err := time.Parse("2006-01-02 15:04:05.999999999 -0700", m[1])
		if err != nil {
			return nil, err
		}
		d.At = at
		if len(d.Alerts) > 0 && d.Alerts[0].Labels["namespace"] == storyNamespace {
			found = append(found, d)
		}
	}
	return found, nil
}

func TestReadDeliveries(t *testing.T) {
	record := func(at, body string) string {
		return "LogRecord #0\nObservedTimestamp: " + at + " +0000 UTC\nTimestamp: 1970-01-01 00:00:00 +0000 UTC\nSeverityText: \n" +
			"SeverityNumber: Unspecified(0)\nBody: Str(" + body + ")\nTrace ID: \nSpan ID: \nFlags: 0\n"
	}
	found, err := readDeliveries("starting\n" +
		record("2026-01-02 03:04:05.6", `{"status":"firing","alerts":[{"labels":{"alertname":"Watchdog"}}]}`+"\n") +
		record("2026-01-02 03:04:06", `{"status":"resolved","notification_reason":"new alerts (1)","alerts":[{"status":"resolved","labels":{"namespace":"`+storyNamespace+
			`"},"startsAt":"2026-01-02T03:00:00Z","endsAt":"2026-01-02T03:04:00Z","fingerprint":"a1"}]}`+"\n"))
	require.NoError(t, err)
	require.Len(t, found, 1, "only those about the story")
	assert.Equal(t, time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC), found[0].At.UTC())
	assert.Equal(t, "resolved", found[0].Status)
	assert.Equal(t, "new alerts (1)", found[0].Reason)
	assert.Equal(t, time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC), found[0].Alerts[0].EndsAt)
}

// recordAlerts keeps how the alerts of the story went in Prometheus, on the way
// through Alertmanager, and in Sartor.
func (s *sartor) recordAlerts(t *testing.T, prometheusAddress string, since time.Time) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	require.NoError(t, os.MkdirAll(recordsDir, 0o755))
	keep := func(name, content string) {
		assert.NoError(t, os.WriteFile(filepath.Join(recordsDir, name), []byte(content), 0o644))
	}
	from := "--since-time=" + since.UTC().Format(time.RFC3339)
	keep("alertmanager.log", s.kubectl(ctx, "logs", "deployment/alertmanager", "--timestamps", from))

	log := s.kubectl(ctx, "logs", "deployment/otel-collector", "--container=otel-collector", from)
	deliveries, err := readDeliveries(log)
	assert.NoError(t, err)
	assert.NotEmpty(t, deliveries, "Alertmanager's deliveries are recorded")
	content, err := json.MarshalIndent(deliveries, "", "  ")
	assert.NoError(t, err)
	keep("deliveries.json", string(content))

	// All samples with their own times, so a missed scrape shows.
	window := "[" + strconv.Itoa(int(time.Since(since).Seconds())+30) + "s]"
	pods := `{namespace="` + storyNamespace + `"}` + window
	for name, query := range map[string]string{
		"alerts":          "ALERTS" + pods,
		"active-since":    "ALERTS_FOR_STATE" + pods,
		"reasons":         "kube_pod_container_status_last_terminated_reason" + pods,
		"exit-codes":      "kube_pod_container_status_last_terminated_exitcode" + pods,
		"restarts":        "kube_pod_container_status_restarts_total" + pods,
		"scrapes":         "up" + window,
		"scrape-duration": "scrape_duration_seconds" + window,
	} {
		answer, err := get(ctx, prometheusAddress+"/api/v1/query?"+url.Values{"query": {query}}.Encode())
		if assert.NoError(t, err) {
			keep("prometheus-"+name+".json", answer)
		}
	}

	for name, query := range map[string]string{
		"alerts":  `SELECT * FROM alerts WHERE namespace = '` + storyNamespace + `' ORDER BY opened_at`,
		"signals": `SELECT s.* FROM alert_signals s JOIN alerts a ON a.id = s.alert_id WHERE a.namespace = '` + storyNamespace + `' ORDER BY s.starts_at`,
		"events":  `SELECT * FROM audit_events WHERE object->>'type' = 'alert' AND object->>'namespace' = '` + storyNamespace + `' ORDER BY occurred_at`,
	} {
		keep("sartor-"+name+".json", s.kubectl(ctx, "exec", "deployment/postgresql", "--",
			"psql", "--username=sartor", "--dbname=sartor", "--tuples-only", "--no-align",
			"--command=SELECT coalesce(json_agg(r), '[]') FROM ("+query+") r"))
	}
}

func get(ctx context.Context, address string) (string, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "", err
	}
	answer, err := http.DefaultClient.Do(r)
	if err != nil {
		return "", err
	}
	defer func() { _ = answer.Body.Close() }()
	body, err := io.ReadAll(answer.Body)
	return string(body), err
}
