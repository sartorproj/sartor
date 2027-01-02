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
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/integration/incidentioalerts"
	"github.com/sartorproj/sartor/internal/integration/pagerdutyevents"
)

func TestForwarding(t *testing.T) {
	const secret = "0123456789abcdef0123456789abcdef"
	set := integration.Load([]integration.Provider{incidentioalerts.Provider, pagerdutyevents.Provider}, func(name string) (string, bool) {
		v, ok := map[string]string{"SARTOR_PAGERDUTY_FORWARD_ROUTING_KEY": secret}[name]
		return v, ok
	}, integration.Deps{})
	tester := func(db *database.DB) *tester {
		return newTester(t, Options{Database: db, Integrations: checks.New(set, db, logr.Discard()), Alerts: alerts.New(alerts.Options{DB: db, Integrations: set, Log: logr.Discard()})})
	}
	i := newTesterWithKey(t, Options{Integrations: checks.New(set, nil, logr.Discard())}).integration("pagerduty-events")
	assert.Equal(t, IntegrationFailed, i.State)
	assert.Contains(t, *i.Message, "database")

	db := databasetest.New(t)
	c := tester(db)
	key := newKey(t, db, access.Viewer)
	assert.Equal(t, IntegrationNotConfigured, c.integration("incidentio-alerts", key...).State)
	i = c.integration("pagerduty-events", key...)
	assert.Equal(t, []IntegrationKind{IntegrationForwarding}, i.Kinds)
	assert.Equal(t, IntegrationNotChecked, i.State)
	assert.Equal(t, "Nothing was sent yet", *i.Message)
	assert.False(t, i.Testable)
	assert.Equal(t, &ForwardingStatus{}, i.Forwarding)

	exec := func(sql string) {
		t.Helper()
		_, err := db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	exec(`INSERT INTO alerts (id, receiver, group_key, state, severity, title, opened_at, last_seen_at, generation)
		VALUES ('alt_1', 'alertmanager', sha256('x'), 'firing', 'critical', 'x', now(), now(), 2)`)
	exec(`INSERT INTO forward_destinations (integration, filter, last_sent_at, last_error, last_error_at, paused_until)
		VALUES ('pagerduty-events', '', now(), 'status 503', now(), now() + interval '1 minute')`)
	exec(`INSERT INTO alert_forwards (alert_id, integration, generation, key, title, severity, state, sent_at, finished_at, error) VALUES
		('alt_1', 'pagerduty-events', 1, 'k1', 'x', 'critical', 'done', now(), now(), ''), ('alt_1', 'pagerduty-events', 2, 'k2', 'x', 'critical', 'waiting', NULL, NULL, ''),
		('alt_2', 'pagerduty-events', 1, 'k3', 'x', 'critical', 'failed', NULL, now(), 'status 400'), ('alt_3', 'pagerduty-events', 1, '', 'x', 'critical', 'skipped', NULL, NULL, '')`)
	exec(`INSERT INTO incidents (id, receiver, external_id, state, severity, title, started_at, last_seen_at, alert_id)
		VALUES ('i1', 'pagerduty', 'P1', 'firing', 'critical', 'x', now(), now(), 'alt_1')`)
	f := c.integration("pagerduty-events", key...).Forwarding
	require.NotNil(t, f)
	assert.Equal(t, []int{1, 1}, []int{f.Waiting, f.Failed})
	assert.Equal(t, "status 503", *f.LastError)
	assert.True(t, f.PausedUntil.After(time.Now()))
	assert.NotNil(t, f.LastSentAt)

	var detail AlertDetail
	c.get("/alerts/alt_1", &detail, key...)
	require.Len(t, detail.Messages, 1, "only the last time that it fired")
	assert.Equal(t, "pending", string(detail.Messages[0].State))
	var incident Incident
	c.get("/incidents/i1", &incident, key...)
	assert.Equal(t, "alt_1", *incident.AlertID)
	assert.NotContains(t, c.send(http.MethodGet, "/integrations", key...).Body.String(), secret)
}
