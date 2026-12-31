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
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func idOf(key []string) string {
	return strings.Split(key[1], "_")[1]
}

func TestAPIKeys(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	admin := keyFor(t, db, apikey.Key{Name: "admin", Role: access.Admin})
	shop := keyFor(t, db, apikey.Key{Name: "shop", Role: access.Operator, Clusters: []string{"e*"}, Namespaces: []string{"shop"}})
	old := keyFor(t, db, apikey.Key{Name: "old", Role: access.Viewer})
	gone := keyFor(t, db, apikey.Key{Name: "gone", Role: access.Admin, Clusters: []string{"east"}})
	require.NoError(t, apikey.NewStore(db).Revoke(t.Context(), idOf(gone), auth.CallerOf(t.Context()).Actor))
	_, err := db.Exec(t.Context(), "UPDATE api_keys SET expires_at = now() WHERE name = 'old'")
	require.NoError(t, err)

	rec := c.send(http.MethodGet, "/api-keys", admin...)
	var all APIKeyList
	c.answer(http.MethodGet, "/api-keys", rec, http.StatusOK, &all)
	require.Len(t, all.Items, 4)
	assert.Nil(t, all.NextPageToken)
	for i, want := range []APIKey{
		{ID: idOf(gone), Name: "gone", Role: access.Admin, State: APIKeyRevoked, Clusters: &[]string{"east"}},
		{ID: idOf(old), Name: "old", Role: access.Viewer, State: APIKeyExpired},
		{ID: idOf(shop), Name: "shop", Role: access.Operator, State: APIKeyActive, Clusters: &[]string{"e*"}, Namespaces: &[]string{"shop"}},
		{ID: idOf(admin), Name: "admin", Role: access.Admin, State: APIKeyActive},
	} {
		got := all.Items[i]
		assert.Equal(t, want.State == APIKeyRevoked, got.RevokedAt != nil)
		want.CreatedAt, want.ExpiresAt, want.RevokedAt = got.CreatedAt, got.ExpiresAt, got.RevokedAt
		assert.Equal(t, want, got)
	}
	for _, key := range [][]string{admin, shop, old, gone} {
		secret := strings.TrimPrefix(key[1], "Bearer ")
		assert.NotContains(t, rec.Body.String(), secret)
		assert.NotContains(t, rec.Body.String(), strings.Split(secret, "_")[2])
	}
	assert.NotContains(t, strings.ToLower(rec.Body.String()), "hash")

	var paged []APIKey
	path := "/api-keys?pageSize=3"
	for {
		var page APIKeyList
		c.get(path, &page, admin...)
		paged = append(paged, page.Items...)
		if page.NextPageToken == nil {
			break
		}
		path = "/api-keys?pageSize=3&pageToken=" + *page.NextPageToken
	}
	assert.Equal(t, all.Items, paged)

	c.problem("/api-keys", http.StatusForbidden, auth.CodeForbidden, shop...)
	c.problem("/api-keys", http.StatusForbidden, auth.CodeForbidden, keyFor(t, db, apikey.Key{Role: access.Admin, Clusters: []string{"*"}})...)
}

func TestAccessRules(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db}, analyzed("", "shop", "web", "250m"), analyzed("", "apps", "web", "250m"))
	admin := keyFor(t, db, apikey.Key{Name: "admin", Role: access.Admin})
	bot := keyFor(t, db, apikey.Key{Name: "bot", Role: access.Viewer, Namespaces: []string{"none"}})
	namespaces := func() (names []string) {
		t.Helper()
		var list WorkloadList
		c.get("/workloads", &list, bot...)
		for _, w := range list.Items {
			names = append(names, w.Namespace)
		}
		return names
	}
	body := func(rest string) string {
		return fmt.Sprintf(`{"subject": {"type": "apiKey", "id": %q}, %s}`, idOf(bot), rest)
	}
	send := func(method, path, content string, header ...string) int {
		return c.sendBody(method, path, content, slices.Concat(admin, header)...).Code
	}
	const override = "/clusters/home/namespaces/shop/workloads/Deployment/web/override"
	assert.Empty(t, namespaces())

	// It counts from the next request on, adds to what the key has, and ends the same way.
	var made, changed, same AccessRule
	rec := c.sendBody(http.MethodPut, "/access-rules/shop", body(`"role": "viewer", "namespaces": ["shop"], "description": "For\ntests"`), admin...)
	c.answer(http.MethodPut, "/access-rules/shop", rec, http.StatusCreated, &made)
	assert.Equal(t, *etag(made.Revision), rec.Header().Get("ETag"))
	assert.Equal(t, AccessSubject{Type: "apiKey", ID: idOf(bot), Name: new("bot")}, made.Subject)
	assert.Equal(t, "admin", made.CreatedBy.Name)
	assert.Equal(t, []string{"shop"}, namespaces())
	c.problemOf(c.sendBody(http.MethodPut, override, `{"paused": true}`, bot...), override, http.StatusForbidden, auth.CodeForbidden)

	assert.Equal(t, http.StatusPreconditionRequired, send(http.MethodPut, "/access-rules/shop", body(`"role": "operator"`)))
	assert.Equal(t, http.StatusPreconditionFailed, send(http.MethodPut, "/access-rules/shop", body(`"role": "operator"`), "If-Match", `"0"`))
	assert.Equal(t, http.StatusPreconditionFailed, send(http.MethodPut, "/access-rules/shop", body(`"role": "operator"`), "If-None-Match", "*"))
	operator := body(`"role": "operator", "namespaces": ["sh*"]`)
	rec = c.sendBody(http.MethodPut, "/access-rules/shop", operator, append(slices.Clone(admin), "If-Match", *etag(made.Revision))...)
	c.answer(http.MethodPut, "/access-rules/shop", rec, http.StatusOK, &changed)
	assert.Greater(t, changed.Revision, made.Revision)
	assert.Nil(t, changed.Description)
	c.answer(http.MethodPut, "/access-rules/shop", c.sendBody(http.MethodPut, "/access-rules/shop", operator, admin...), http.StatusOK, &same)
	assert.Equal(t, changed, same)
	assert.Equal(t, http.StatusCreated, c.sendBody(http.MethodPut, override, `{"paused": true}`, bot...).Code)
	c.get("/access-rules/shop", &same, admin...)
	assert.Equal(t, changed, same)
	var list AccessRuleList
	c.get("/access-rules", &list, admin...)
	assert.Equal(t, []AccessRule{changed}, list.Items)

	var info ServerInfo
	c.get("/server-info", &info, bot...)
	assert.Equal(t, access.Operator, access.Role(info.Caller.Role))
	assert.Len(t, info.Caller.Grants, 2)
	assert.Equal(t, &CallerSubject{Type: "apiKey", ID: new(idOf(bot)), Name: "bot"}, info.Caller.Subject)

	assert.Equal(t, http.StatusPreconditionFailed, send(http.MethodDelete, "/access-rules/shop", "", "If-Match", *etag(made.Revision)))
	assert.Equal(t, http.StatusNoContent, send(http.MethodDelete, "/access-rules/shop", "", "If-Match", *etag(changed.Revision)))
	assert.Empty(t, namespaces())
	c.problem("/access-rules/shop", http.StatusNotFound, auth.CodeNotFound, admin...)
	assert.Equal(t, http.StatusNotFound, send(http.MethodDelete, "/access-rules/shop", ""))

	// What isn't wanted is never read as something wider.
	for name, wrong := range map[string]string{
		"null clusters":   body(`"role": "viewer", "clusters": null`),
		"no clusters":     body(`"role": "viewer", "clusters": []`),
		"no namespaces":   body(`"role": "viewer", "namespaces": []`),
		"an empty name":   body(`"role": "viewer", "namespaces": [""]`),
		"a zero byte":     body(`"role": "viewer", "namespaces": ["a\u0000"]`),
		"misspelled":      body(`"role": "viewer", "namespace": ["shop"]`),
		"no role":         body(`"description": "x"`),
		"unknown role":    body(`"role": "root"`),
		"approver":        body(`"role": "approver"`),
		"limited admin":   body(`"role": "admin", "clusters": ["home"]`),
		"namespace admin": body(`"role": "admin", "namespaces": ["*"]`),
		"source":          body(`"role": "viewer", "source": "settings"`),
		"unknown key":     `{"role": "viewer", "subject": {"type": "apiKey", "id": "nobody"}}`,
		"no subject":      `{"role": "viewer"}`,
		"a group":         `{"role": "admin", "subject": {"type": "group", "id": "admins"}}`,
		"a long text":     body(`"role": "viewer", "description": "` + strings.Repeat("x", 1001) + `"`),
		"too many":        body(`"role": "viewer", "clusters": ["x"` + strings.Repeat(`, "x"`, 100) + `]`),
		"null":            `null`,
		"something else":  `[]`,
	} {
		rec := c.sendBody(http.MethodPut, "/access-rules/wrong", wrong, admin...)
		c.problemOf(rec, "/access-rules/wrong", http.StatusBadRequest, auth.CodeInvalidParameter)
		assert.NotEmpty(t, rec.Body.String(), name)
	}
	assert.Equal(t, http.StatusBadRequest, send(http.MethodPut, "/access-rules/Wrong", body(`"role": "viewer"`)))
	p := c.problemOf(c.sendBody(http.MethodPut, "/access-rules/x", body(`"role": "approver"`), admin...), "/access-rules/x", 400, auth.CodeInvalidParameter)
	assert.Contains(t, p.Detail, "can never approve")

	events, err := audit.NewLog(db, home, logr.Discard()).Events(t.Context(), audit.Query{Scope: access.Everything(), Action: "access_rule.*", Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 3)
	assert.Equal(t, audit.AccessRuleDelete, events[0].Action)
	assert.Equal(t, []audit.Change{
		{Field: "description", From: "For\ntests"},
		{Field: "namespaces", From: []any{"shop"}, To: []any{"sh*"}},
		{Field: "role", From: "viewer", To: "operator"},
	}, events[1].Changes)
	assert.Empty(t, events[2].Changes)
	assert.Equal(t, audit.Object{Type: "accessRule", Name: "shop"}, events[2].Object)
	assert.Equal(t, idOf(admin), events[2].Actor.ID)
}

// Nobody gives themselves more than they have.
func TestAccessRules_OnlyForAdmins(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	_, err := db.Exec(t.Context(), `INSERT INTO access_rules (name, description, subject_type, subject_id, role, source, created_by, updated_by)
		VALUES ('chart', '', 'apiKey', 'x', 'admin', 'settings', '{"kind": "system", "name": "x"}', '{"kind": "system", "name": "x"}')`)
	require.NoError(t, err)
	admin := keyFor(t, db, apikey.Key{Role: access.Admin})
	for _, k := range []apikey.Key{
		{Role: access.Viewer}, {Role: access.Operator}, {Role: access.Admin, Clusters: []string{home}}, {Role: access.Operator, Namespaces: []string{"*"}},
	} {
		key := keyFor(t, db, k)
		body := fmt.Sprintf(`{"role": "admin", "subject": {"type": "apiKey", "id": %q}}`, idOf(key))
		for _, r := range [][3]string{
			{http.MethodPut, "/access-rules/mine", body}, {http.MethodPut, "/access-rules/chart", body}, {http.MethodDelete, "/access-rules/chart"},
			{http.MethodGet, "/access-rules"}, {http.MethodGet, "/access-rules/chart"}, {http.MethodGet, "/access-rules/none"},
		} {
			c.problemOf(c.sendBody(r[0], r[1], r[2], key...), r[1], http.StatusForbidden, auth.CodeForbidden)
			c.problemOf(c.sendBody(r[0], r[1], r[2], append(slices.Clone(key), "X-Sartor-Max-Role", "admin")...), r[1], http.StatusForbidden, auth.CodeForbidden)
			limited := append(slices.Clone(admin), "X-Sartor-Max-Role", "operator")
			c.problemOf(c.sendBody(r[0], r[1], r[2], limited...), r[1], http.StatusForbidden, auth.CodeForbidden)
			c.problemOf(c.sendBody(r[0], r[1], r[2]), r[1], http.StatusUnauthorized, auth.CodeKeyRequired)
		}
	}
	// Not even an admin changes what is in the settings of the server.
	var chart AccessRule
	c.get("/access-rules/chart", &chart, admin...)
	assert.Equal(t, "settings", chart.Source)
	assert.Nil(t, chart.Subject.Name)
	body := fmt.Sprintf(`{"role": "admin", "subject": {"type": "apiKey", "id": %q}}`, idOf(admin))
	for _, match := range [][]string{nil, {"If-Match", *etag(chart.Revision)}, {"If-None-Match", "*"}} {
		key := slices.Concat(admin, match)
		c.problemOf(c.sendBody(http.MethodPut, "/access-rules/chart", body, key...), "/access-rules/chart", http.StatusForbidden, auth.CodeForbidden)
		if len(match) == 0 || match[0] == "If-Match" {
			c.problemOf(c.sendBody(http.MethodDelete, "/access-rules/chart", "", key...), "/access-rules/chart", http.StatusForbidden, auth.CodeForbidden)
		}
	}
}

func TestAccessRules_LastAdmin(t *testing.T) {
	for _, secretKeys := range []bool{false, true} {
		db := databasetest.New(t)
		c := newTester(t, Options{Database: db, SecretKeys: secretKeys})
		first := keyFor(t, db, apikey.Key{Name: "first", Role: access.Admin})
		viewer := keyFor(t, db, apikey.Key{Name: "second", Role: access.Viewer})
		other := keyFor(t, db, apikey.Key{Name: "third", Role: access.Viewer})
		rule := func(key []string, role string) string {
			return fmt.Sprintf(`{"role": %q, "subject": {"type": "apiKey", "id": %q}}`, role, idOf(key))
		}
		var made AccessRule
		c.answer(http.MethodPut, "/access-rules/a", c.sendBody(http.MethodPut, "/access-rules/a", rule(viewer, "admin"), first...), http.StatusCreated, &made)
		keys := apikey.NewStore(db)
		// The rule makes the second key an admin, so the first can go.
		require.NoError(t, keys.Revoke(t.Context(), idOf(first), made.CreatedBy))
		require.ErrorIs(t, keys.Revoke(t.Context(), idOf(viewer), made.CreatedBy), apikey.ErrLastAdmin)

		match := append(slices.Clone(viewer), "If-Match", *etag(made.Revision))
		for _, r := range [][2]string{{http.MethodDelete, ""}, {http.MethodPut, rule(viewer, "operator")}} {
			rec := c.sendBody(r[0], "/access-rules/a", r[1], match...)
			if secretKeys {
				require.Contains(t, []int{http.StatusOK, http.StatusNoContent}, rec.Code)
				break
			}
			c.problemOf(rec, "/access-rules/a", http.StatusConflict, auth.CodeLastAdmin)
		}
		if secretKeys {
			continue
		}
		c.get("/access-rules/a", &made, viewer...)
		assert.Equal(t, access.Admin, made.Role)
		// Giving the role to somebody else is fine.
		assert.Equal(t, http.StatusOK, c.sendBody(http.MethodPut, "/access-rules/a", rule(other, "admin"), match...).Code)
		c.problem("/access-rules", http.StatusForbidden, auth.CodeForbidden, viewer...)
	}
}

func TestAccessRules_AtOnce(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	root := keyFor(t, db, apikey.Key{Role: access.Admin})
	admins := make([][]string, 0, 4)
	for i := range cap(admins) {
		key := keyFor(t, db, apikey.Key{Role: access.Viewer})
		admins = append(admins, key)
		body := fmt.Sprintf(`{"role": "admin", "subject": {"type": "apiKey", "id": %q}}`, idOf(key))
		require.Equal(t, http.StatusCreated, c.sendBody(http.MethodPut, fmt.Sprintf("/access-rules/r%d", i), body, root...).Code)
	}
	require.NoError(t, apikey.NewStore(db).Revoke(t.Context(), idOf(root), auth.CallerOf(t.Context()).Actor))
	codes := make([]int, len(admins))
	var wg sync.WaitGroup
	for i, key := range admins {
		wg.Go(func() { codes[i] = c.sendBody(http.MethodDelete, fmt.Sprintf("/access-rules/r%d", i), "", key...).Code })
	}
	wg.Wait()
	slices.Sort(codes)
	assert.Equal(t, []int{http.StatusNoContent, http.StatusNoContent, http.StatusNoContent, http.StatusConflict}, codes)
}
