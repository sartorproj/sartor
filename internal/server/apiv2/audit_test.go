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
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/webhook"
)

const webhookPath = "/webhooks/chat"

// newKey returns the header with a new API key.
func newKey(t *testing.T, db *database.DB, role access.Role, clusters ...string) []string {
	t.Helper()
	token, _, err := apikey.NewStore(db).Create(t.Context(),
		apikey.Key{Name: string(role), Role: role, Clusters: clusters, CreatedBy: actor.Actor{Kind: actor.System}}, time.Hour)
	require.NoError(t, err)
	return []string{"Authorization", "Bearer " + token}
}

func TestWebhooks(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	admin := newKey(t, db, access.Admin)
	secret := "whsec_" + base64.StdEncoding.EncodeToString(slices.Repeat([]byte("hunter2!"), 4))
	seen := ""
	put := func(status int, body string, header ...string) (w Webhook) {
		t.Helper()
		rec := c.sendBody(http.MethodPut, webhookPath, body, slices.Concat(admin, header)...)
		seen += rec.Body.String()
		c.answer(http.MethodPut, webhookPath, rec, status, &w)
		assert.Equal(t, fmt.Sprintf(`"%d"`, w.Revision), rec.Header().Get("ETag"))
		return w
	}
	body := fmt.Sprintf(`{"url": "https://hooks.example.com/hunter2", "secret": %q, "actions": ["change.*"], "clusters": ["a"]}`, secret)
	w := put(http.StatusCreated, body)
	assert.Equal(t, "https://hooks.example.com", w.Endpoint)
	assert.Equal(t, "admin", w.CreatedBy.Name)
	assert.True(t, w.Enabled)
	assert.Equal(t, w, put(http.StatusOK, body))
	tag := fmt.Sprintf(`"%d"`, w.Revision)
	changed := put(http.StatusOK, `{"clusters": ["a", "b"]}`, "If-Match", tag)
	assert.Nil(t, changed.Actions, "what is left out is the default again")
	for _, old := range []string{tag, "*x", `W/"1"`} {
		rec := c.sendBody(http.MethodPut, webhookPath, `{}`, append(slices.Clone(admin), "If-Match", old)...)
		c.problemOf(rec, webhookPath, http.StatusPreconditionFailed, auth.CodeRevisionMismatch)
	}

	var one Webhook
	c.get(webhookPath, &one, admin...)
	assert.Equal(t, changed, one)
	var list WebhookList
	c.get("/webhooks", &list, admin...)
	assert.Equal(t, []Webhook{changed}, list.Items)

	var d WebhookDelivery
	for range 3 {
		c.answer(http.MethodPost, webhookPath+"/test", c.send(http.MethodPost, webhookPath+"/test", admin...), http.StatusAccepted, &d)
	}
	assert.Equal(t, DeliveryPending, d.State)
	var deliveries WebhookDeliveryList
	c.get(webhookPath+"/deliveries?state=pending", &deliveries, admin...)
	require.Len(t, deliveries.Items, 3)
	assert.Equal(t, d, deliveries.Items[0], "newest first")
	all := deliveries.Items
	var paged []WebhookDelivery
	for next := ""; ; next = "&pageToken=" + *deliveries.NextPageToken {
		c.get(webhookPath+"/deliveries?pageSize=1"+next, &deliveries, admin...)
		paged = append(paged, deliveries.Items...)
		if deliveries.NextPageToken == nil {
			break
		}
	}
	assert.Equal(t, all, paged)
	c.get(webhookPath+"/deliveries?state=failed", &deliveries, admin...)
	assert.Empty(t, deliveries.Items)

	put(http.StatusOK, `{"enabled": false}`)
	c.problemOf(c.send(http.MethodPost, webhookPath+"/test", admin...), webhookPath, http.StatusConflict, auth.CodeWebhookDisabled)

	for body, detail := range map[string]string{
		"":                         "",
		"[]":                       "",
		"null":                     "",
		`{"url": 1}`:               "",
		`{"cluster": ["a"]}`:       "cluster",
		`{"clusters": null}`:       "null",
		`{"clusters": []}`:         "Leave it out",
		`{"actions": []}`:          "Leave it out",
		`{"clusters": ["\u0000"]}`: "characters",
		`{"actions": ["change"]}`:  "change",
		`{"secret": "hunter2"}`:    "secret",
		`{"url": "https://hooks.example.com:x/hunter2"}`: "",
		`{"url": "ftp://hooks.example.com/hunter2"}`:     "https",
		`{"url": "http://169.254.169.254/hunter2"}`:      "",
	} {
		rec := c.sendBody(http.MethodPut, webhookPath, body, admin...)
		p := c.problemOf(rec, body, http.StatusBadRequest, auth.CodeInvalidParameter)
		assert.Contains(t, p.Detail, detail)
		seen += p.Detail
	}
	large := fmt.Sprintf(`{"url": %q}`, strings.Repeat("x", 100_000))
	c.problemOf(c.sendBody(http.MethodPut, webhookPath, large, admin...), webhookPath, http.StatusRequestEntityTooLarge, auth.CodeRequestTooLarge)
	c.problemOf(c.sendBody(http.MethodPut, "/webhooks/A_b", body, admin...), webhookPath, http.StatusBadRequest, auth.CodeInvalidParameter)
	rec := c.send(http.MethodPatch, webhookPath, admin...)
	c.problemOf(rec, webhookPath, http.StatusMethodNotAllowed, auth.CodeMethodNotAllowed)
	assert.Equal(t, "GET, HEAD, PUT, DELETE", rec.Header().Get("Allow"))

	rec = c.send(http.MethodDelete, webhookPath, admin...)
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Empty(t, rec.Body.String())
	for method, path := range map[string]string{
		http.MethodGet: webhookPath, http.MethodDelete: webhookPath, http.MethodPost: webhookPath + "/test",
	} {
		c.problemOf(c.send(method, path, admin...), path, http.StatusNotFound, auth.CodeNotFound)
	}
	c.problem(webhookPath+"/deliveries", http.StatusNotFound, auth.CodeNotFound, admin...)

	var events AuditEventList
	c.get("/audit-events?action=webhook.*", &events, admin...)
	assert.Equal(t, audit.WebhookDelete, events.Items[0].Action)
	assert.Equal(t, "admin", events.Items[0].Actor.Name)
	assert.Equal(t, actor.OriginAPI, events.Items[0].Actor.Origin)
	assert.Len(t, events.Items, 7)
	seen += c.send(http.MethodGet, "/audit-events", admin...).Body.String()
	assert.NotContains(t, seen, "hunter2")
	assert.NotContains(t, seen, strings.TrimPrefix(secret, "whsec_"))
}

// Every operation asks who is allowed to do it.
func TestAdministration(t *testing.T) {
	operations := map[string]string{
		"GET /audit-events": "", "GET /webhooks": "", "GET /webhooks/chat": "", "GET /webhooks/chat/deliveries": "",
		"PUT /webhooks/chat": "{}", "DELETE /webhooks/chat": "", "POST /webhooks/chat/test": "",
	}
	refused := func(c *tester, status int, code string, header ...string) {
		t.Helper()
		for operation, body := range operations {
			method, path, _ := strings.Cut(operation, " ")
			c.problemOf(c.sendBody(method, path, body, header...), operation, status, code)
		}
	}
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	refused(c, http.StatusUnauthorized, auth.CodeKeyRequired) // although no key is needed for the rest yet
	for _, role := range []access.Role{access.Viewer, access.Operator} {
		refused(c, http.StatusForbidden, auth.CodeForbidden, newKey(t, db, role)...)
	}
	admin := newKey(t, db, access.Admin)
	refused(c, http.StatusForbidden, auth.CodeForbidden, append(slices.Clone(admin), "X-Sartor-Max-Role", "operator")...)
	refused(newTester(t, Options{}), http.StatusNotImplemented, auth.CodeDatabaseRequired)

	// Without an encryption key webhooks can be seen and deleted.
	c = newTester(t, Options{Database: db, Webhooks: webhook.NewStore(db, nil, webhook.Networks{})})
	var info ServerInfo
	c.get("/server-info", &info, admin...)
	require.NotEmpty(t, info.Missing)
	assert.Equal(t, "webhooks", info.Missing[0].Feature)
	var list WebhookList
	c.get("/webhooks", &list, admin...)
	assert.Empty(t, list.Items)
	rec := c.sendBody(http.MethodPut, webhookPath, `{"url": "https://example.com/"}`, admin...)
	c.problemOf(rec, webhookPath, http.StatusNotImplemented, auth.CodeEncryptionRequired)
}

func TestAdministration_LimitedKey(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	admin, limited := newKey(t, db, access.Admin), newKey(t, db, access.Admin, "a", "c")
	settings := func(clusters string) string {
		return `{"url": "https://example.com/", "secret": "whsec_` + strings.Repeat("aaaa", 8) + `"` + clusters + `}`
	}
	for name, clusters := range map[string]string{"all": "", "ab": `, "clusters": ["a", "b"]`, "a": `, "clusters": ["a"]`} {
		var w Webhook
		c.answer(http.MethodPut, "/webhooks/x", c.sendBody(http.MethodPut, "/webhooks/"+name, settings(clusters), admin...), http.StatusCreated, &w)
	}
	var list WebhookList
	c.get("/webhooks", &list, limited...)
	require.Len(t, list.Items, 1)
	assert.Equal(t, "a", list.Items[0].Name)
	c.problem("/webhooks/ab", http.StatusNotFound, auth.CodeNotFound, limited...)
	c.problem("/webhooks/all/deliveries", http.StatusNotFound, auth.CodeNotFound, limited...)
	c.problemOf(c.sendBody(http.MethodPut, "/webhooks/all", settings(`, "clusters": ["a"]`), limited...), "", http.StatusForbidden, auth.CodeForbidden)
	c.problemOf(c.sendBody(http.MethodPut, "/webhooks/new", settings(""), limited...), "", http.StatusBadRequest, auth.CodeInvalidParameter)
	c.problemOf(c.sendBody(http.MethodPut, "/webhooks/new", settings(`, "clusters": ["b"]`), limited...), "", http.StatusBadRequest, auth.CodeInvalidParameter)

	at := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error {
		for i, cluster := range []string{"a", "b", "c", "a"} {
			// Two of them have the same time.
			e := audit.Event{ID: fmt.Sprintf("evt_%d", i), Time: at.Add(time.Duration(i/2) * time.Minute), Action: audit.ChangeOpened, Object: audit.Object{Cluster: cluster}}
			if err := audit.Record(t.Context(), tx, e); err != nil {
				return err
			}
		}
		return nil
	}))
	events := func(query string, key []string) (ids []string) {
		t.Helper()
		var list AuditEventList
		for next := ""; ; next = "&pageToken=" + *list.NextPageToken {
			c.get("/audit-events?"+query+next, &list, key...)
			for _, e := range list.Items {
				ids = append(ids, e.ID)
			}
			if list.NextPageToken == nil {
				return ids
			}
		}
	}
	assert.Equal(t, []string{"evt_2", "evt_3", "evt_0"}, events("", limited), "only what is in its clusters")
	assert.Equal(t, []string{"evt_2", "evt_3", "evt_0"}, events("pageSize=1", limited))
	assert.Equal(t, []string{"evt_3", "evt_0"}, events("cluster=a", limited))
	assert.Equal(t, []string{"evt_2", "evt_3", "evt_0", "evt_1"}, events("action=change.*", admin))
	assert.Len(t, events("action=api_key.create", admin), 2)
	c.problem("/audit-events?cluster=b", http.StatusForbidden, auth.CodeForbidden, limited...)
	for _, query := range []string{"action=change", "action=x.*", "action=%00", "pageSize=0", "pageToken=x", "since=1"} {
		assert.Equal(t, http.StatusBadRequest, c.send(http.MethodGet, "/audit-events?"+query, admin...).Code, query)
	}
}

func TestAdministration_DatabaseAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	db := databasetest.Connect(t, proxy.URL)
	c := newTester(t, Options{Database: db})
	// With a key of the Secret, which works without the database.
	c.Handler = auth.Middleware(auth.Keys{Secret: map[string]bool{"k": true}, Database: apikey.NewStore(db)}, New(Options{
		Service: serviceFor(), Cluster: home, Database: db, Audit: audit.NewLog(db, home, logr.Discard()),
		Webhooks: webhook.NewStore(db, testSealer(t), webhook.Networks{}),
	}))
	proxy.Cut()
	key := []string{"X-API-Key", "k"}
	for _, path := range []string{"/audit-events", "/webhooks", webhookPath, webhookPath + "/deliveries"} {
		c.problem(path, http.StatusServiceUnavailable, auth.CodeDatabaseUnavailable, key...)
	}
	for method, path := range map[string]string{
		http.MethodPut: webhookPath, http.MethodDelete: webhookPath, http.MethodPost: webhookPath + "/test",
	} {
		c.problemOf(c.sendBody(method, path, "{}", key...), path, http.StatusServiceUnavailable, auth.CodeDatabaseUnavailable)
	}
}
