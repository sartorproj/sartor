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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/integration/incidentio"
	"github.com/sartorproj/sartor/internal/integration/pagerduty"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const hostedSecret = "an-invented-signing-secret"

// hosted receives what incident.io and PagerDuty send.
type hosted struct{ *tester }

func hostedTester(t *testing.T, db *database.DB) hosted {
	t.Helper()
	settings := map[string]string{
		"SARTOR_INCIDENTIO_SIGNING_SECRET": "whsec_" + base64.StdEncoding.EncodeToString([]byte(hostedSecret)),
		"SARTOR_INCIDENTIO_CLUSTER":        "east", "SARTOR_INCIDENTIO_CLUSTER_LABEL": "Zone cluster", "SARTOR_PAGERDUTY_SIGNING_SECRET": hostedSecret,
	}
	set := integration.Load([]integration.Provider{incidentio.Provider, pagerduty.Provider},
		func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, integration.Deps{})
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	return hosted{newTester(t, Options{
		Database: db, Integrations: checks.New(set, db, logr.Discard()),
		Alerts: alerts.New(alerts.Options{DB: db, Integrations: set, TargetKinds: kinds, Log: logr.Discard()}),
	})}
}

func signature(content string) []byte {
	mac := hmac.New(sha256.New, []byte(hostedSecret))
	_, _ = mac.Write([]byte(content))
	return mac.Sum(nil)
}

func (h hosted) incidentIO(id, event string, content any) *httptest.ResponseRecorder {
	h.Helper()
	body, err := json.Marshal(map[string]any{"event_type": event, event: content})
	require.NoError(h, err)
	at := fmt.Sprint(time.Now().Unix())
	return h.sendBody(http.MethodPost, "/alert-receivers/incidentio", string(body), "webhook-id", id, "webhook-timestamp", at,
		"webhook-signature", "v1,"+base64.StdEncoding.EncodeToString(signature(id+"."+at+"."+string(body))))
}

func (h hosted) pagerDuty(id, incident string) *httptest.ResponseRecorder {
	h.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	body, err := json.Marshal(map[string]any{"event": map[string]any{
		"id": id, "event_type": "incident.triggered", "occurred_at": now, "data": map[string]any{
			"id": incident, "type": "incident", "status": "triggered", "title": "Checkout is down", "urgency": "high", "created_at": now,
		},
	}})
	require.NoError(h, err)
	return h.sendBody(http.MethodPost, "/alert-receivers/pagerduty", string(body), "X-PagerDuty-Signature", "v1="+hex.EncodeToString(signature(string(body))))
}

// hostedAlert is an alert of incident.io with more attributes than are kept. Without a
// cluster, it has only a few and is about the default one.
func hostedAlert(id, status, cluster, namespace string) map[string]any {
	attributes := make([]any, 0, 103)
	add := func(name, value string) {
		attributes = append(attributes, map[string]any{"attribute": map[string]any{"name": name}, "value": map[string]any{"literal": value}})
	}
	if cluster != "" {
		add("Zone cluster", cluster)
		for n := range 100 {
			add(fmt.Sprintf("Another %03d", n), "x")
		}
	}
	add("Namespace", namespace)
	add("Deployment", "web")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return map[string]any{"id": id, "title": "Checkout is slow", "status": status, "attributes": attributes, "created_at": now, "updated_at": now}
}

func TestHosted_Access(t *testing.T) {
	db := databasetest.New(t)
	h := hostedTester(t, db)
	_, err := db.Exec(t.Context(), "INSERT INTO clusters (name) VALUES ('east'), ('west')")
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), `INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component)
		SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters`)
	require.NoError(t, err)
	for id, cluster := range map[string]string{"NAMED": "west", "DEFAULT": ""} {
		require.Equal(t, http.StatusAccepted, h.incidentIO(id, "public_alert.alert_created_v1", hostedAlert(id, "firing", cluster, "shop")).Code)
	}
	require.Equal(t, http.StatusAccepted, h.incidentIO("i1", "private_incident.incident_created_v2", map[string]any{"id": "SECRET1"}).Code)
	require.Equal(t, http.StatusAccepted, h.pagerDuty("p1", "P1").Code)

	key := func(cluster string, namespaces ...string) []string {
		return keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{cluster}, Namespaces: namespaces})
	}
	for name, c := range map[string]struct {
		key  []string
		want []string
	}{
		"all":            {newKey(t, db, access.Viewer), []string{"DEFAULT", "NAMED"}},
		"east":           {key("east"), []string{"DEFAULT"}},
		"west":           {key("west"), []string{"NAMED"}},
		"shop in west":   {key("west", "shop"), []string{"NAMED"}},
		"others in west": {key("west", "bank"), nil},
	} {
		var list AlertList
		h.get("/alerts", &list, c.key...)
		got := make([]string, 0, len(list.Items))
		for _, a := range list.Items {
			var detail AlertDetail
			h.get("/alerts/"+a.ID, &detail, c.key...)
			for _, s := range detail.Signals {
				got = append(got, s.Fingerprint)
			}
		}
		assert.ElementsMatch(t, c.want, got, name)
		assert.Equal(t, len(c.want), list.Total, name)
		if name == "all" {
			var incidents IncidentList
			h.get("/incidents", &incidents, c.key...)
			assert.Equal(t, 2, incidents.Total)
			continue
		}
		h.problem("/incidents", http.StatusForbidden, auth.CodeForbidden, c.key...)
	}
}
