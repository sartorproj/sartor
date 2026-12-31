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

package apiv2

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/seal"
	"github.com/sartorproj/sartor/internal/server/auth"
)

// logAgent has the same line for every container.
type logAgent struct {
	asked int
	// early lets all lines be from before the start of the alert.
	early bool
}

func (*logAgent) Connected(string) []string { return []string{"shop"} }

func (a *logAgent) PodLogs(_ context.Context, _ string, _ bool, q *agentv1.PodLogsQuery) (*agentv1.PodLogs, error) {
	a.asked++
	if q.GetPrevious() {
		return &agentv1.PodLogs{}, nil
	}
	return &agentv1.PodLogs{Lines: []*agentv1.PodLogLine{{Text: "S3cret"}}, Redacted: 2, Truncated: a.early, BeforeStart: a.early}, nil
}

func TestAlertLogs(t *testing.T) {
	db := databasetest.New(t)
	agent := &logAgent{}
	c := newTester(t, Options{Database: db, AlertLogs: alertlogs.New(alertlogs.Options{DB: db, Agents: agent, Log: logr.Discard()})})
	id := addAgent(t, db, "shop", agentlink.CapabilityPodLogs)
	exec(t, db, "UPDATE agents SET last_seen_at = now()")
	exec(t, db, `INSERT INTO alerts (id, receiver, group_key, cluster_id, namespace, api_group, kind, name, state, severity, title, opened_at, last_seen_at)
		VALUES ('a', 'r', sha256('a'), $1, 'default', 'apps', 'StatefulSet', 'web', 'firing', 'critical', 't', now(), now())`, id)
	exec(t, db, `INSERT INTO alert_signals (alert_id, fingerprint, state, severity, title, labels, starts_at, last_seen_at)
		VALUES ('a', 'f', 'firing', 'critical', 't', '{"namespace": "default", "pod": "web-0", "container": "app"}', now(), now())`)
	c.problem("/alerts/a/logs", http.StatusUnauthorized, auth.CodeKeyRequired) // There are no keys yet.
	assert.Zero(t, agent.asked)
	operator := newKey(t, db, access.Operator, "shop")
	namespaced := keyFor(t, db, apikey.Key{Role: access.Operator, Clusters: []string{"shop"}, Namespaces: []string{"default"}})

	c.problem("/alerts/a/logs", http.StatusUnauthorized, auth.CodeKeyRequired)
	c.problem("/alerts/a/logs", http.StatusForbidden, auth.CodeForbidden, newKey(t, db, access.Viewer)...)
	c.problem("/alerts/a/logs", http.StatusForbidden, auth.CodeForbidden, newKey(t, db, access.Viewer, "shop")...)
	c.problem("/alerts/a/logs", http.StatusNotFound, auth.CodeNotFound, newKey(t, db, access.Operator, "bank")...)
	c.problem("/alerts/a/logs", http.StatusNotFound, auth.CodeNotFound, keyFor(t, db, apikey.Key{Role: access.Operator, Clusters: []string{"shop"}, Namespaces: []string{"other"}})...)
	c.problem("/alerts/b/logs", http.StatusNotFound, auth.CodeNotFound, operator...)
	assert.Zero(t, agent.asked)
	admin := newKey(t, db, access.Admin)
	var events AuditEventList
	c.get("/audit-events?action=alert.logs_read", &events, admin...)
	assert.Empty(t, events.Items)

	rec := c.send(http.MethodGet, "/alerts/a/logs", operator...)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var logs AlertLogs
	c.answer(http.MethodGet, "/alerts/a/logs", rec, http.StatusOK, &logs)
	assert.Equal(t, EvidenceReady, logs.Status)
	require.Len(t, logs.Items, 1)
	assert.Equal(t, []ContainerLogLine{{Text: "S3cret"}}, logs.Items[0].Lines)
	assert.Equal(t, 2, logs.Items[0].Redacted)
	assert.Nil(t, logs.Items[0].ExpiresAt, "it isn't stored without a key")

	c.get("/audit-events?action=alert.logs_read", &events, admin...)
	require.Len(t, events.Items, 1)
	assert.Equal(t, "a", events.Items[0].Object.ID)
	assert.Equal(t, "shop", events.Items[0].Object.Cluster)
	assert.NotContains(t, c.send(http.MethodGet, "/audit-events", admin...).Body.String(), "S3cret")

	// What can't be recorded isn't shown.
	exec(t, db, "ALTER TABLE audit_events RENAME TO away")
	rec = c.send(http.MethodGet, "/alerts/a/logs", operator...)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.NotContains(t, rec.Body.String(), "S3cret")
	exec(t, db, "ALTER TABLE away RENAME TO audit_events")

	// Nothing was read, so there is nothing to record.
	exec(t, db, "UPDATE alerts SET state = 'resolved', ended_at = $1", time.Now())
	logs = AlertLogs{}
	c.get("/alerts/a/logs", &logs, namespaced...)
	assert.Equal(t, EvidenceNotRecorded, logs.Status)
	assert.NotEmpty(t, *logs.Message)
	c.get("/audit-events?action=alert.logs_read", &events, admin...)
	assert.Len(t, events.Items, 1)
}

// TestAlertEvidence_Logs checks that the evidence says whether there are logs, and never what is in them.
func TestAlertEvidence_Logs(t *testing.T) {
	t.Run("all", func(t *testing.T) {
		logs := evidenceOfLogs(t, &logAgent{})
		assert.Equal(t, EvidenceReady, logs.Status, value(logs.Message, ""))
	})
	t.Run("only from before the alert", func(t *testing.T) {
		logs := evidenceOfLogs(t, &logAgent{early: true})
		assert.Equal(t, EvidencePartial, logs.Status)
		assert.Contains(t, value(logs.Message, ""), "all lines are from before it")
	})
}

// evidenceOfLogs returns what the evidence says about the logs that agent has.
func evidenceOfLogs(t *testing.T, agent *logAgent) LogEvidence {
	t.Helper()
	db := databasetest.New(t)
	key, err := seal.New(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	require.NoError(t, err)
	logs := alertlogs.New(alertlogs.Options{DB: db, Sealer: key, Agents: agent, Log: logr.Discard()})
	c := newTester(t, Options{Database: db, AlertLogs: logs})
	id := addAgent(t, db, "shop", agentlink.CapabilityPodLogs)
	exec(t, db, "UPDATE agents SET last_seen_at = now()")
	exec(t, db, `INSERT INTO alerts (id, receiver, group_key, cluster_id, namespace, api_group, kind, name, state, severity, title, opened_at, last_seen_at)
		VALUES ('a', 'r', sha256('a'), $1, 'default', 'apps', 'StatefulSet', 'web', 'firing', 'critical', 't', now(), now())`, id)
	exec(t, db, `INSERT INTO alert_signals (alert_id, fingerprint, state, severity, title, labels, starts_at, last_seen_at)
		VALUES ('a', 'f', 'firing', 'critical', 't', '{"namespace": "default", "pod": "web-0", "container": "app"}', now(), now())`)
	viewer := newKey(t, db, access.Viewer, "shop")
	read := func() (e AlertEvidence, body string) {
		t.Helper()
		rec := c.send(http.MethodGet, "/alerts/a/evidence", viewer...)
		c.answer(http.MethodGet, "/alerts/a/evidence", rec, http.StatusOK, &e)
		return e, rec.Body.String()
	}
	e, _ := read()
	assert.Equal(t, EvidencePending, e.Logs.Status)
	assert.False(t, e.Complete)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); logs.Run(ctx) }()
	defer func() { cancel(); <-done }()
	require.Eventually(t, func() bool { e, _ = read(); return e.Logs.Status != EvidencePending }, 20*time.Second, 50*time.Millisecond)
	e, body := read()
	found := e.Logs
	rec := c.send(http.MethodGet, "/alerts/a/logs", newKey(t, db, access.Operator, "shop")...)
	var stored AlertLogs
	c.answer(http.MethodGet, "/alerts/a/logs", rec, http.StatusOK, &stored)
	require.Len(t, stored.Items, 1)
	assert.NotNil(t, stored.Items[0].ExpiresAt)
	assert.Equal(t, agent.early, value(stored.Items[0].BeforeStart, false))
	assert.Equal(t, agent.early, strings.Contains(rec.Body.String(), "beforeStart"), "it is absent when it isn't true")
	assert.Equal(t, 1, value(e.Logs.Lines, 0))
	assert.NotNil(t, e.Logs.CollectedAt)
	require.NotNil(t, e.Logs.ExpiresAt)
	assert.True(t, e.Logs.ExpiresAt.After(time.Now()))
	assert.NotContains(t, body, "S3cret")

	exec(t, db, "DELETE FROM alert_logs")
	exec(t, db, "UPDATE alerts SET state = 'resolved', ended_at = now()")
	e, _ = read()
	assert.Equal(t, EvidenceNotRecorded, e.Logs.Status)
	return found
}

func exec(t *testing.T, db *database.DB, sql string, args ...any) {
	t.Helper()
	_, err := db.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}
