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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

const patchBody = `{"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"], "Operations": [%s]}`

// denied are the answers to a key that nobody knows. The API v1 and MCP have always answered with the second one.
var denied = []int{http.StatusUnauthorized, http.StatusForbidden}

// provisioned is a server whose two identity providers send people and groups.
type provisioned struct{ *signedIn }

func newProvisioned(t *testing.T) *provisioned {
	s := &signedIn{main: signintest.NewProvider(t, "main"), other: signintest.NewProvider(t, "other")}
	s.settings = signintest.NewSettings(t, s.main, s.other)
	s.settings.UseSCIM(t, s.main, s.other)
	s.guarded = newGuardedWith(t, &s.settings)
	return &provisioned{s}
}

func (s *provisioned) from(id, method, path, body string) *httptest.ResponseRecorder {
	return do(s, method, signin.PathSCIM+id+path, bearer(signintest.SCIMToken(id)), body)
}

// scim sends something as the first identity provider.
func (s *provisioned) scim(method, path, body string) *httptest.ResponseRecorder {
	return s.from("main", method, path, body)
}

func idIn(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var out struct{ ID string }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.NotEmpty(t, out.ID)
	return out.ID
}

func userBody(subject string) string {
	return fmt.Sprintf(`{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:User"], "externalId": %q,
		"userName": "%[1]s@example.com",
		"displayName": %q, "emails": [{"value": "%[1]s@example.com", "primary": true}], "active": true}`,
		subject, strings.ToUpper(subject[:1])+subject[1:])
}

func groupBody(name, externalID string, members ...string) string {
	list := make([]map[string]string, 0, len(members))
	for _, id := range members {
		list = append(list, map[string]string{"value": id})
	}
	content := map[string]any{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:Group"}, "displayName": name,
		"members": list}
	if externalID != "" {
		content["externalId"] = externalID
	}
	text, _ := json.Marshal(content)
	return string(text)
}

func (s *provisioned) user(subject string) string {
	s.Helper()
	return idIn(s.T, s.scim(http.MethodPost, "/Users", userBody(subject)))
}

func (s *provisioned) group(name, externalID string, members ...string) string {
	s.Helper()
	return idIn(s.T, s.scim(http.MethodPost, "/Groups", groupBody(name, externalID, members...)))
}

// admin sends the admin group with alice, who then signs in.
func (s *provisioned) admin() (b *signintest.Browser, user, group string) {
	s.Helper()
	user = s.user("alice")
	group = s.group("Platform admins", signintest.AdminGroup, user)
	return s.as(map[string]any{"sub": "alice"}), user, group
}

func (s *provisioned) patch(path string, operations string) *httptest.ResponseRecorder {
	return s.scim(http.MethodPatch, path, fmt.Sprintf(patchBody, operations))
}

func (s *provisioned) exec(sql string, args ...any) {
	s.Helper()
	_, err := s.db.Exec(s.Context(), sql, args...)
	require.NoError(s, err)
}

func (s *provisioned) role(b *signintest.Browser) string {
	s.Helper()
	caller := s.session(b).Caller
	if caller == nil {
		return "nobody"
	}
	return caller.Role
}

func (s *provisioned) refused(sub string) {
	s.Helper()
	b := signintest.NewBrowser(s)
	assert.Equal(s, refusedWith("not_provisioned"), b.SignIn(s.T, s.main,
		map[string]any{"sub": sub, "groups": []string{signintest.AdminGroup}}))
	assert.Equal(s, "nobody", s.role(b))
}

func groupRule(role, kind, id string) string {
	return fmt.Sprintf(`{"role": %q, "subject": {"type": %q, "provider": "main", "id": %q}}`, role, kind, id)
}

func into[T any](t *testing.T, rec *httptest.ResponseRecorder) (out T) {
	t.Helper()
	require.Less(t, rec.Code, 300, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func TestSCIM(t *testing.T) {
	s := newProvisioned(t)
	s.refused("alice")
	alice, aliceID, adminGroup := s.admin()
	assert.Equal(t, "admin", s.role(alice))

	bobID := s.user("bob")
	assert.Equal(t, http.StatusConflict, s.scim(http.MethodPost, "/Users", userBody("bob")).Code)
	shop := s.group("Shop", "", bobID)
	s.rule(alice, "shop", groupRule("operator", "scimGroup", shop))
	bob := s.as(map[string]any{"sub": "bob", "groups": []string{signintest.AdminGroup}, "name": "Somebody else"})
	caller := s.session(bob).Caller
	assert.Equal(t, "operator", caller.Role, "groups of the sign-in don't count")
	assert.Equal(t, []string{shop}, *caller.Groups)
	assert.Equal(t, apiv2.GroupDetails{{ID: shop, Name: new("Shop")}}, *caller.GroupDetails)
	assert.Equal(t, "Bob", caller.Subject.Name)

	// What Sartor's own API has.
	groups := into[apiv2.GroupList](t, alice.Send(http.MethodGet, "/api/v2/groups?pageSize=1", ""))
	require.Len(t, groups.Items, 1)
	admins := groups.Items[0]
	assert.Equal(t, apiv2.Group{ID: adminGroup, Provider: "main", Name: "Platform admins",
		ExternalID: new(signintest.AdminGroup),
		Members:    1, AdminGroup: true, CreatedAt: admins.CreatedAt}, admins)
	next := into[apiv2.GroupList](t, alice.Send(http.MethodGet,
		"/api/v2/groups?pageSize=1&pageToken="+url.QueryEscape(*groups.NextPageToken), ""))
	require.Len(t, next.Items, 1)
	assert.Equal(t, shop, next.Items[0].ID)
	assert.Nil(t, next.NextPageToken)
	for query, want := range map[string]int{"?search=shOP": 1, "?provider=main": 2, "?provider=other": 0,
		"?provider=none": 0} {
		assert.Len(t, into[apiv2.GroupList](t, alice.Send(http.MethodGet, "/api/v2/groups"+query, "")).Items, want, query)
	}
	providers := into[apiv2.ScimProviderList](t, alice.Send(http.MethodGet, "/api/v2/scim-providers", "")).Items
	require.Len(t, providers, 2)
	assert.Equal(t, signintest.PublicURL+"/scim/v2/main", providers[0].BaseURL)
	assert.Equal(t, []int{2, 2}, []int{providers[0].Users, providers[0].Groups})
	assert.NotNil(t, providers[0].LastRequestAt)
	assert.Nil(t, providers[0].SyncNeededSince)
	assert.Nil(t, providers[0].AdminGroupProblem)
	assert.Nil(t, providers[1].LastRequestAt)
	users := into[apiv2.UserList](t, alice.Send(http.MethodGet, "/api/v2/users?search=bob", "")).Items
	require.Len(t, users, 1)
	assert.True(t, users[0].Active && users[0].Scim)
	assert.Equal(t, apiv2.GroupDetails{{ID: shop, Name: new("Shop")}}, users[0].GroupDetails)
	for _, path := range []string{"/groups", "/scim-providers", "/users"} {
		assert.Equal(t, http.StatusForbidden, bob.Send(http.MethodGet, "/api/v2"+path, "").Code, path)
	}

	// Disabled as Microsoft Entra ID does it, and enabled again.
	pat := s.token(bob, "write").Token
	rec := s.patch("/Users/"+bobID, `{"op": "Replace", "path": "active", "value": "False"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "nobody", s.role(bob))
	assert.Equal(t, http.StatusUnauthorized, do(s, http.MethodGet, "/api/v2/clusters", bearer(pat), "").Code)
	s.refused("bob")
	require.Equal(t, http.StatusOK, s.patch("/Users/"+bobID, `{"op": "Replace", "value": {"active": true}}`).Code)
	assert.Equal(t, "nobody", s.role(bob), "the old session doesn't come back")
	assert.Equal(t, http.StatusUnauthorized, do(s, http.MethodGet, "/api/v2/clusters", bearer(pat), "").Code)
	bob = s.as(map[string]any{"sub": "bob"})
	assert.Equal(t, "operator", s.role(bob))

	require.Less(t, s.patch("/Groups/"+shop, fmt.Sprintf(`{"op": "remove", "path": "members[value eq \"%s\"]"}`,
		bobID)).Code, 300)
	assert.Equal(t, "none", s.role(bob), "at once")
	require.Less(t, s.patch("/Groups/"+shop, fmt.Sprintf(`{"op": "add", "path": "members", "value": [{"value": %q}]}`,
		bobID)).Code, 300)
	assert.Equal(t, "operator", s.role(bob))

	require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Users/"+bobID, "").Code)
	assert.Equal(t, http.StatusNotFound, s.scim(http.MethodGet, "/Users/"+bobID, "").Code)
	assert.Equal(t, "nobody", s.role(bob))
	s.refused("bob")

	actions := map[audit.Action]int{}
	for _, e := range s.events(audit.Query{}) {
		if e.Actor.Origin == actor.OriginSCIM {
			assert.Equal(t, "SCIM Login with main", e.Actor.Name)
			actions[e.Action]++
		}
	}
	assert.Equal(t, map[audit.Action]int{audit.UserCreate: 2, audit.GroupCreate: 2, audit.UserDisable: 1,
		audit.UserEnable:  1,
		audit.GroupUpdate: 2, audit.UserDelete: 1}, actions)
	assert.NotEmpty(t, aliceID)
}

// TestSCIM_Requests sends what identity providers send.
func TestSCIM_Requests(t *testing.T) {
	s := newProvisioned(t)
	bob, eve := s.user("bob"), s.user("eve")
	shop := s.group("Shop", "shop-id", bob)
	find := func(path, filter string) int {
		t.Helper()
		out := into[struct{ TotalResults int }](t, s.scim(http.MethodGet, path+"?filter="+url.QueryEscape(filter), ""))
		return out.TotalResults
	}
	for filter, want := range map[string]int{
		`userName eq "BOB@example.com"`: 1, `externalId eq "bob"`: 1, `externalId eq "BOB"`: 0, `id eq "` + bob + `"`: 1,
		`emails[type eq "work"].value eq "x"`: 0, `emails.value eq "eve@example.com"`: 1,
		`userName eq "bob@example.com" and externalId eq "eve"`: 0,
	} {
		if strings.Contains(filter, "[") {
			continue // The parser takes this only in a path.
		}
		assert.Equal(t, want, find("/Users", filter), filter)
	}
	for filter, want := range map[string]int{
		`displayName eq "shop"`: 1, `externalId eq "shop-id"`: 1, `members.value eq "` + bob + `"`: 1,
		`members.value eq "` + eve + `"`: 0,
	} {
		assert.Equal(t, want, find("/Groups", filter), filter)
	}
	for _, filter := range []string{`userName co "bob"`, `not (userName eq "bob")`, `userName eq "a" or userName eq "b"`,
		`title eq "x"`, `(((`} {
		assert.Equal(t, http.StatusBadRequest, s.scim(http.MethodGet, "/Users?filter="+url.QueryEscape(filter), "").Code,
			filter)
	}
	page := into[struct {
		TotalResults, ItemsPerPage int
		Resources                  []map[string]any
	}](t, s.scim(http.MethodGet, "/Users?startIndex=2&count=1", ""))
	assert.Equal(t, 2, page.TotalResults)
	require.Len(t, page.Resources, 1)
	assert.Equal(t, eve, page.Resources[0]["id"])

	assert.Contains(t, s.scim(http.MethodGet, "/Groups/"+shop, "").Body.String(), bob)
	assert.NotContains(t, s.scim(http.MethodGet, "/Groups/"+shop+"?excludedAttributes=members", "").Body.String(), bob)
	for _, path := range []string{"/ServiceProviderConfig", "/Schemas", "/ResourceTypes"} {
		assert.Equal(t, http.StatusOK, s.scim(http.MethodGet, path, "").Code, path)
	}

	// Okta sends everything again to change something.
	rec := s.scim(http.MethodPut, "/Users/"+bob, strings.Replace(userBody("bob"), `"Bob"`, `"Robert"`, 1))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Robert")
	assert.Contains(t, rec.Body.String(), `"externalId":"bob"`)
	require.Less(t, s.scim(http.MethodPut, "/Groups/"+shop, groupBody("Shop 2", "shop-id", eve)).Code, 300)
	body := s.scim(http.MethodGet, "/Groups/"+shop, "").Body.String()
	assert.Contains(t, body, "Shop 2")
	assert.Contains(t, body, eve)
	assert.NotContains(t, body, bob)

	for name, rec := range map[string]*httptest.ResponseRecorder{
		"no externalId": s.scim(http.MethodPost, "/Users", strings.Replace(userBody("x"), `"externalId": "x",`, "", 1)),
		"no userName":   s.scim(http.MethodPost, "/Users", `{"externalId": "x"}`),
		"line break": s.scim(http.MethodPost, "/Users",
			strings.Replace(userBody("x"), `"x@example.com",`, `"x\nyz",`, 1)),
		"no JSON":         s.scim(http.MethodPost, "/Users", `{`),
		"unknown member":  s.scim(http.MethodPost, "/Groups", groupBody("G", "", "usr_nobody")),
		"group in group":  s.scim(http.MethodPost, "/Groups", groupBody("G", "", shop)),
		"another id":      s.patch("/Users/"+bob, `{"op": "replace", "path": "externalId", "value": "eve2"}`),
		"active is a map": s.patch("/Users/"+bob, `{"op": "replace", "path": "active", "value": {"a": 1}}`),
	} {
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", name, rec.Body)
	}
	assert.Equal(t, http.StatusConflict, s.scim(http.MethodPost, "/Groups", groupBody("G", "shop-id")).Code)
	assert.Less(t, s.patch("/Groups/"+shop, `{"op": "remove", "path": "members[value eq \"usr_nobody\"]"}`).Code, 300,
		"removing somebody who isn't there is no error")
}

// TestAttack_SCIMCredentials sends each credential to where it isn't for.
func TestAttack_SCIMCredentials(t *testing.T) {
	s := newProvisioned(t)
	alice, _, group := s.admin()
	token := signintest.SCIMToken("main")
	for _, r := range allRoutes(t) {
		if publicOperations[r.path] != "" {
			continue
		}
		if strings.HasPrefix(r.path, auth.PathReceivers) {
			continue // No credential of the server counts there, see below.
		}
		for _, headers := range []map[string]string{bearer(token), {"X-API-Key": token}} {
			rec := do(s, r.method, r.path, headers, "{}")
			assert.Contains(t, denied, rec.Code, "%s %s", r.method, r.path)
		}
	}
	assert.Contains(t, denied, do(s, http.MethodPost, mcpPath, bearer(token), initializeBody).Code)
	for _, headers := range []map[string]string{bearer(token), {"X-API-Key": token}} {
		attackReceivers(t, s.guarded, func(path, body string) *httptest.ResponseRecorder {
			return do(s, http.MethodPost, path, headers, body)
		})
	}

	attempts := map[string]map[string]string{
		"nothing": nil, "Secret": bearer(testAPIKey), "admin key": bearer(s.key(apikey.Key{Role: access.Admin})),
		"X-API-Key": {"X-API-Key": token}, "personal token": bearer(s.token(alice, "write").Token),
		"session":      {"Cookie": sessionCookie + "=" + alice.Cookies[sessionCookie].Value, "Sec-Fetch-Site": "same-origin"},
		"access token": bearer(s.main.AccessToken(map[string]any{"sub": "alice"})),
		"other":        bearer(signintest.SCIMToken("other")), "longer": bearer(token + "x"),
		"shorter": bearer(token[:len(token)-1]),
		"empty":   bearer(""), "basic": {"Authorization": "Basic " + token},
		"client secret": bearer("client-secret-for-tests"),
	}
	for name, headers := range attempts {
		for _, path := range []string{"/Users", "/Groups", "/Groups/" + group, "/ServiceProviderConfig", "/", "", "/none"} {
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
				http.MethodDelete} {
				rec := do(s, method, "/scim/v2/main"+path, headers, "{}")
				assert.Equal(t, http.StatusUnauthorized, rec.Code, "%s: %s %s", name, method, path)
			}
		}
	}
	for _, path := range []string{"/scim/v2/other/Users", "/scim/v2/none/Users", "/scim/v2//Users",
		"/scim/v2/main/../other/Users",
		"/scim/v2/main%2f..%2fother/Users", "/scim/v2/./other/Users", "/scim/v2/Users", "/scim/main/Users",
		"/scim/v2/MAIN/Users"} {
		rec := do(s, http.MethodGet, path, bearer(token), "")
		assert.Contains(t, append([]int{http.StatusNotFound}, denied...), rec.Code, path)
	}
	twice := httptest.NewRequest(http.MethodGet, "/scim/v2/main/Users", nil)
	twice.Header["Authorization"] = []string{"Bearer " + token, "Bearer " + token}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, twice)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	// What one provider sent is nothing for the other.
	for _, path := range []string{"/Groups/" + group, "/Users/" + *s.session(alice).Caller.Subject.ID} {
		assert.Equal(t, http.StatusNotFound, s.from("other", http.MethodGet, path, "").Code)
		assert.Equal(t, http.StatusNotFound, s.from("other", http.MethodDelete, path, "").Code)
		assert.Equal(t, http.StatusNotFound, s.from("other", http.MethodPatch, path,
			fmt.Sprintf(patchBody, `{"op": "replace", "path": "displayName", "value": "x"}`)).Code)
	}
	eve := idIn(t, s.from("other", http.MethodPost, "/Users", userBody("eve")))
	assert.Equal(t, http.StatusBadRequest, s.patch("/Groups/"+group,
		fmt.Sprintf(`{"op": "add", "path": "members", "value": [{"value": %q}]}`, eve)).Code)
	assert.JSONEq(t, `0`, fmt.Sprint(into[struct{ TotalResults int }](t,
		s.from("other", http.MethodGet, "/Groups", "")).TotalResults))
	assert.Equal(t, "admin", s.role(alice))
}

// TestAttack_SCIMDisabled has a server without SCIM, and one where only another provider has it.
func TestAttack_SCIMDisabled(t *testing.T) {
	s := newSignedIn(t)
	for _, path := range []string{"/scim/v2/main/Users", "/scim/v2/", "/scim/v2/main", signin.PathResource,
		signin.PathResource + "/mcp"} {
		for _, headers := range []map[string]string{nil, bearer(signintest.SCIMToken("main")), bearer("")} {
			assert.Contains(t, denied, do(s, http.MethodGet, path, headers, "").Code, path)
		}
	}
	alice := s.as(admins)
	for _, r := range []route{{http.MethodGet, "/groups"}, {http.MethodGet, "/scim-providers"}} {
		rec := alice.Send(r.method, "/api/v2"+r.path, "")
		assert.Equal(t, http.StatusNotImplemented, rec.Code, r.path)
		assert.Equal(t, auth.CodeSCIMNeeded, codeOf(rec))
	}
	rec := do(s, http.MethodGet, "/api/v2/clusters", bearer(s.main.AccessToken(map[string]any{"sub": "alice"})), "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.NotContains(t, rec.Header().Get("WWW-Authenticate"), "resource_metadata")
}

// TestAttack_SCIMSameName sends people and groups with what a removed or another one had.
func TestAttack_SCIMSameName(t *testing.T) {
	s := newProvisioned(t)
	alice, _, _ := s.admin()
	bobID := s.user("bob")
	s.rule(alice, "bob", fmt.Sprintf(`{"role": "operator", "subject": {"type": "person", "id": %q}}`, bobID))
	bob := s.as(map[string]any{"sub": "bob"})
	require.Equal(t, "operator", s.role(bob))
	require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Users/"+bobID, "").Code)
	var left string
	require.NoError(t, s.db.Query(t.Context(), scanInto(&left), "SELECT u::text FROM users u WHERE id = $1", bobID))
	assert.NotContains(t, strings.ToLower(strings.ReplaceAll(left, bobID, "")), "bob", "only the id stays")

	for name, body := range map[string]string{
		"the same person":        userBody("bob"),
		"another, with the name": strings.Replace(userBody("bob"), `"externalId": "bob"`, `"externalId": "bob-2"`, 1),
		"the id as the subject": strings.ReplaceAll(userBody("bob"), `"externalId": "bob"`,
			fmt.Sprintf(`"externalId": %q`, bobID)),
	} {
		id := idIn(t, s.scim(http.MethodPost, "/Users", body))
		assert.NotEqual(t, bobID, id, name)
		var sent struct{ ExternalID string }
		require.NoError(t, json.Unmarshal([]byte(body), &sent))
		assert.Equal(t, "none", s.role(s.as(map[string]any{"sub": sent.ExternalID})), name)
		require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Users/"+id, "").Code)
	}
	assert.Equal(t, "nobody", s.role(bob))

	// Groups.
	eve := s.user("eve")
	shop := s.group("Shop", "shop-id")
	s.rule(alice, "shop", groupRule("operator", "scimGroup", shop))
	browser := s.as(map[string]any{"sub": "eve", "groups": []string{"Shop", "shop-id", shop, signintest.AdminGroup}})
	for name, body := range map[string]string{
		"the same name": groupBody("Shop", "", eve), "the name of the admins": groupBody("Platform admins", "", eve),
		"the id of the admins as name": groupBody(signintest.AdminGroup, "", eve),
		"the id in Sartor as name":     groupBody(shop, "", eve),
	} {
		id := idIn(t, s.scim(http.MethodPost, "/Groups", body))
		assert.Equal(t, "none", s.role(browser), name)
		require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Groups/"+id, "").Code)
	}
	for _, id := range []string{shop, strings.ToUpper(shop)} {
		assert.Equal(t, http.StatusBadRequest, s.scim(http.MethodPost, "/Groups", groupBody("G", id, eve)).Code,
			"the id in Sartor as externalId")
	}

	// The same ids at the other provider.
	twin := idIn(t, s.from("other", http.MethodPost, "/Users", userBody("alice")))
	idIn(t, s.from("other", http.MethodPost, "/Groups", groupBody("Platform admins", signintest.AdminGroup, twin)))
	idIn(t, s.from("other", http.MethodPost, "/Groups", groupBody("Shop", "shop-id", twin)))
	b := signintest.NewBrowser(s)
	require.Equal(t, loggedIn, b.SignIn(t, s.other, map[string]any{"sub": "alice"}))
	assert.Equal(t, "none", s.role(b))
	assert.Equal(t, "admin", s.role(alice))
}

// TestAttack_SCIMGroupIDs changes, adds and reuses the ids of groups at the identity provider.
func TestAttack_SCIMGroupIDs(t *testing.T) {
	s := newProvisioned(t)
	alice, _, adminGroup := s.admin()
	eve := s.user("eve")
	browser := s.as(map[string]any{"sub": "eve"})
	shop, without, own := s.group("Shop", "shop-id"), s.group("Without", ""), s.group("Own", "own-id", eve)
	s.rule(alice, "shop", groupRule("operator", "scimGroup", shop))

	for _, group := range []string{own, without, shop, adminGroup} {
		for _, id := range []string{"shop-id", signintest.AdminGroup, "new-id", ""} {
			before := s.scim(http.MethodGet, "/Groups/"+group, "").Body.String()
			if strings.Contains(before, fmt.Sprintf(`"externalId":%q`, id)) || id == "" && !strings.Contains(before,
				"externalId") {
				continue
			}
			for name, rec := range map[string]*httptest.ResponseRecorder{
				"PATCH": s.patch("/Groups/"+group, fmt.Sprintf(`{"op": "replace", "path": "externalId", "value": %q}`, id)),
				"add":   s.patch("/Groups/"+group, fmt.Sprintf(`{"op": "add", "value": {"externalId": %q}}`, id)),
			} {
				assert.Equal(t, http.StatusBadRequest, rec.Code, "%s %s to %q: %s", name, group, id, rec.Body)
				assert.Contains(t, rec.Body.String(), "mutability", name)
			}
			if id != "" {
				assert.Equal(t, http.StatusBadRequest, s.scim(http.MethodPut, "/Groups/"+group, groupBody("X", id, eve)).Code)
			}
			assert.Equal(t, before, s.scim(http.MethodGet, "/Groups/"+group, "").Body.String())
		}
	}
	assert.Equal(t, "none", s.role(browser))

	// A deleted group, and another one with everything that it had.
	require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Groups/"+shop, "").Code)
	again := s.group("Shop", "shop-id", eve)
	assert.NotEqual(t, shop, again)
	assert.Equal(t, "none", s.role(browser), "the rule is for the deleted one")
	assert.Equal(t, http.StatusBadRequest, alice.Send(http.MethodPut, "/api/v2/access-rules/y",
		groupRule("operator", "scimGroup", shop)).Code)
	s.rule(alice, "again", groupRule("viewer", "scimGroup", again))
	assert.Equal(t, "viewer", s.role(browser))
	assert.Equal(t, http.StatusBadRequest, alice.Send(http.MethodPut, "/api/v2/access-rules/y",
		groupRule("operator", "group", "shop-id")).Code,
		"groups from the sign-in don't count for this provider")
}

// TestAttack_AdminGroupAgain deletes the admin group, and sends another one with its id.
func TestAttack_AdminGroupAgain(t *testing.T) {
	s := newProvisioned(t)
	key := bearer(s.key(apikey.Key{Role: access.Admin}))
	problem := func() string {
		t.Helper()
		all := into[apiv2.ScimProviderList](t, do(s, http.MethodGet, "/api/v2/scim-providers", key, "")).Items
		info := into[apiv2.ServerInfo](t, do(s, http.MethodGet, "/api/v2/server-info", key, ""))
		assert.Nil(t, all[1].AdminGroupProblem)
		if all[0].AdminGroupProblem == nil {
			assert.Nil(t, info.Problems)
			return ""
		}
		require.Len(t, *info.Problems, 1)
		assert.Equal(t, apiv2.ServerProblem{Code: "adminGroupMissing", Message: all[0].AdminGroupProblem.Message},
			(*info.Problems)[0])
		return all[0].AdminGroupProblem.Code
	}
	assert.Equal(t, signin.AdminGroupNotSent, problem())
	alice, aliceID, group := s.admin()
	assert.Empty(t, problem())
	require.Less(t, s.patch("/Groups/"+group, `{"op": "remove", "path": "members"}`).Code, 300)
	assert.Equal(t, signin.AdminGroupEmpty, problem())
	require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Groups/"+group, "").Code)
	assert.Equal(t, signin.AdminGroupDeleted, problem())

	again := s.group("Platform admins", signintest.AdminGroup, aliceID)
	assert.Equal(t, signin.AdminGroupRecreated, problem())
	assert.Equal(t, "none", s.role(alice))
	assert.Nil(t, into[apiv2.ServerInfo](t, alice.Send(http.MethodGet, "/api/v2/server-info", "")).Problems,
		"only admins see it")

	s.settings.Write(t, "recovery-key", signintest.RandomKey("recovery"))
	rescuer := signintest.NewBrowser(s)
	require.Less(t, rescuer.Send(http.MethodPost, "/api/v2/auth/recovery",
		`{"key": "`+signintest.RandomKey("recovery")+`"}`).Code, 300)
	assert.Equal(t, "admin", s.role(rescuer))
	s.rule(rescuer, "admins", groupRule("admin", "scimGroup", again))
	assert.Equal(t, "admin", s.role(alice))

	// Naming it by the id that only it has.
	text := strings.Replace(signintest.Config(s.main, s.other), signintest.AdminGroup, again, 1)
	s.settings.WriteFile(t, strings.Replace(text, "{id: main,",
		"{scim: {enabled: true, tokenFiles: [main-scim-token]}, id: main,", 1))
	s.guarded = newGuardedOn(t, s.db, &s.settings, testKeys)
	s.exec("DELETE FROM access_rules")
	assert.Equal(t, "admin", s.role(s.as(map[string]any{"sub": "alice"})))
}

// TestSCIM_TurnedOn has a server with people and rules that then starts to use SCIM.
func TestSCIM_TurnedOn(t *testing.T) {
	old := newSignedIn(t)
	alice := old.as(admins)
	old.rule(alice, "shop", groupRule("operator", "group", "shop"))
	bobClaims := map[string]any{"sub": "bob", "groups": []string{"shop"}}
	bob, eve := old.as(bobClaims), old.as(map[string]any{"sub": "eve", "groups": []string{"shop"}})
	bobID := *old.session(bob).Caller.Subject.ID

	old.settings.UseSCIM(t, old.main, old.other)
	s := &provisioned{&signedIn{guarded: newGuardedOn(t, old.db, &old.settings, testKeys), main: old.main,
		other: old.other, settings: old.settings}}
	in := func(b *signintest.Browser) *signintest.Browser { b.Handler = s; return b }
	assert.Equal(t, "nobody", s.role(in(alice)), "nobody was sent yet")
	key := bearer(s.key(apikey.Key{Role: access.Admin}))
	assert.Equal(t, 1, into[apiv2.ScimProviderList](t, do(s, http.MethodGet, "/api/v2/scim-providers", key,
		"")).Items[0].GroupRulesWithoutEffect)

	assert.Equal(t, bobID, s.user("bob"), "the same subject is the same person")
	assert.Equal(t, "none", s.role(in(bob)), "the rule for a group of the sign-in has no effect")
	s.refused("eve")
	assert.Equal(t, "nobody", s.role(in(eve)))
	_, err := s.db.Exec(t.Context(), "DELETE FROM sessions")
	require.NoError(t, err)

	// Turned off again, everything is as before, but who was deleted stays deleted. A restore from the time
	// with SCIM says nothing about the groups of the sign-in.
	s.group("Shop", "shop-id")
	_, _, err = signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System, Name: "test"}, true)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Users/"+bobID, "").Code)
	old.settings.WriteFile(t, signintest.Config(old.main, old.other))
	s.guarded = newGuardedOn(t, old.db, &old.settings, testKeys)
	b := s.as(bobClaims)
	assert.Equal(t, "operator", s.role(b))
	assert.Nil(t, s.session(b).Caller.SyncNeeded)
	assert.NotEqual(t, bobID, *s.session(b).Caller.Subject.ID)
}

// TestSCIM_Warnings has everything that doesn't count because of SCIM. A server says so in its log
// when it starts, and not again as long as nothing changes.
func TestSCIM_Warnings(t *testing.T) {
	s := newProvisioned(t)
	alice, _, _ := s.admin()
	s.rule(alice, "shop", groupRule("operator", "scimGroup", s.group("Shop", "shop-id")))
	started := func() string {
		t.Helper()
		server := newGuardedOn(t, s.db, &s.settings, testKeys)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		server.signIn.Run(ctx, func(context.Context) {})
		assert.Empty(t, server.logs.String(), "nothing could be read")
		ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		server.signIn.Run(ctx, func(context.Context) {})
		return server.logs.String()
	}
	assert.NotContains(t, started(), "Warning")

	s.exec(`INSERT INTO access_rules (name, subject_type, subject_provider, subject_id, role, created_by,
			updated_by, description)
		SELECT 'old-' || i, 'group', 'main', 'shop', 'operator', created_by, updated_by, ''
		FROM access_rules, generate_series(1, 3) i`)
	s.exec("UPDATE scim_groups SET deleted_at = now() WHERE external_id = $1", signintest.AdminGroup)
	_, _, err := signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System, Name: "test"}, true)
	require.NoError(t, err)
	said := started()
	assert.Contains(t, said, `these access rules for a group from the sign-in have no effect`)
	assert.Contains(t, said, `"provider"="main" "rules"=3`)
	assert.Contains(t, said, "the admin group in the settings of the sign-in doesn't count")
	assert.Contains(t, said, `"code"="`+signin.AdminGroupDeleted+`"`)
	assert.Contains(t, said, "so nobody is in a group from SCIM")
}

// TestAttack_SCIMRestored restores a database in which somebody who has left is still a member.
func TestAttack_SCIMRestored(t *testing.T) {
	s := newProvisioned(t)
	alice, aliceID, admins := s.admin()
	bobID := s.user("bob")
	require.Equal(t, http.StatusNoContent, s.patch("/Groups/"+admins, addMember(bobID)).Code)
	twin := idIn(t, s.from("other", http.MethodPost, "/Users", userBody("alice")))
	idIn(t, s.from("other", http.MethodPost, "/Groups", groupBody("Others", "others-id", twin)))
	// Carol is admin by a rule for her alone, not by a SCIM group.
	s.rule(alice, "carol", fmt.Sprintf(`{"role": "admin", "subject": {"type": "person", "id": %q}}`, s.user("carol")))
	recovery := signintest.RandomKey("recovery")
	s.settings.Write(t, "recovery-key", recovery+"\n")
	key := bearer(s.key(apikey.Key{Role: access.Admin}))
	providers := func() []apiv2.ScimProvider {
		return into[apiv2.ScimProviderList](t, do(s, http.MethodGet, "/api/v2/scim-providers", key, "")).Items
	}
	assert.Nil(t, providers()[0].SyncNeededSince)

	_, _, err := signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System, Name: "test"}, true)
	require.NoError(t, err)
	assert.Equal(t, "nobody", s.role(alice))
	alice, bob := s.as(map[string]any{"sub": "alice"}), s.as(map[string]any{"sub": "bob"})
	for name, b := range map[string]*signintest.Browser{"alice": alice, "bob": bob} {
		caller := s.session(b).Caller
		assert.Equal(t, "none", caller.Role, name)
		require.NotNil(t, caller.NoAccess, name)
		assert.Equal(t, signin.SyncNeeded, caller.NoAccess.Code, name)
		assert.Contains(t, caller.NoAccess.Message, "restored from a backup", name)
		assert.Equal(t, new(true), caller.SyncNeeded, name)
	}
	carol := s.as(map[string]any{"sub": "carol"})
	assert.Equal(t, "admin", s.role(carol), "the rule is for her alone")
	assert.Equal(t, new(true), s.session(carol).Caller.SyncNeeded)
	assert.Nil(t, s.session(carol).Caller.NoAccess)
	byRecovery := signintest.NewBrowser(s)
	require.Equal(t, http.StatusNoContent, byRecovery.Send(http.MethodPost, "/api/v2/auth/recovery",
		fmt.Sprintf(`{"key": %q}`, recovery)).Code)
	assert.Equal(t, "admin", s.role(byRecovery))
	assert.Nil(t, s.session(byRecovery).Caller.SyncNeeded, "it isn't of an identity provider")
	list := providers()
	require.NotNil(t, list[0].SyncNeededSince)
	require.NotNil(t, list[1].SyncNeededSince)
	require.NotNil(t, list[0].AdminGroupProblem)
	assert.Equal(t, signin.AdminGroupEmpty, list[0].AdminGroupProblem.Code)
	removed := map[string]any{}
	for _, e := range s.events(audit.Query{Action: string(audit.SCIMRemoveMembers)}) {
		removed[e.Object.ID] = e.Details["members"]
		assert.Equal(t, "The database was restored from a backup", e.Details["why"])
	}
	assert.EqualValues(t, map[string]any{"main": 2.0, "other": 1.0}, removed)

	// Everything again, as Microsoft Entra ID sends it: it finds everybody, and adds the members.
	for _, path := range []string{"/Users?filter=" + url.QueryEscape(`externalId eq "alice"`),
		"/Groups?excludedAttributes=members&filter=" + url.QueryEscape(`externalId eq "`+signintest.AdminGroup+`"`)} {
		assert.Contains(t, s.scim(http.MethodGet, path, "").Body.String(), `"totalResults":1`, path)
	}
	require.Equal(t, http.StatusNoContent, s.patch("/Groups/"+admins, addMember(aliceID)).Code)
	assert.Equal(t, "admin", s.role(alice))
	assert.Equal(t, "none", s.role(bob), "he has left the group since the backup")
	assert.Equal(t, signin.NoGroups, s.session(bob).Caller.NoAccess.Code)
	for _, b := range []*signintest.Browser{alice, bob, carol} {
		assert.Nil(t, s.session(b).Caller.SyncNeeded)
	}
	other := signintest.NewBrowser(s)
	require.Equal(t, loggedIn, other.SignIn(t, s.other, map[string]any{"sub": "alice"}))
	assert.Equal(t, signin.SyncNeeded, s.session(other).Caller.NoAccess.Code, "the other provider hasn't sent any")
	list = providers()
	assert.Nil(t, list[0].SyncNeededSince)
	assert.Nil(t, list[0].AdminGroupProblem)
	assert.NotNil(t, list[1].SyncNeededSince, "that is about one provider")
}

// TestAttack_SCIMRestored_NoEvent can't save what a restore changes. Then it has changed nothing.
func TestAttack_SCIMRestored_NoEvent(t *testing.T) {
	s := newProvisioned(t)
	alice, _, _ := s.admin()
	s.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN IF NEW.action = 'scim.remove_members' THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER refuse BEFORE INSERT ON audit_events FOR EACH ROW EXECUTE FUNCTION refuse()`)
	_, _, err := signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System, Name: "test"}, true)
	require.ErrorContains(t, err, "refused")
	assert.Equal(t, "admin", s.role(alice))
}

// TestAttack_SCIMRestored_Noticed has an agent that notices the restore after somebody has ended all
// sessions without saying why.
func TestAttack_SCIMRestored_Noticed(t *testing.T) {
	s := newProvisioned(t)
	s.admin()
	_, _, err := signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System, Name: "test"}, false)
	require.NoError(t, err)
	alice := s.as(map[string]any{"sub": "alice"})
	assert.Equal(t, "admin", s.role(alice))
	for range 2 {
		require.NoError(t, s.db.InTx(t.Context(), func(tx pgx.Tx) error {
			ended, err := signin.EndRestored(t.Context(), tx, "edge", time.Now().Add(-time.Hour))
			assert.False(t, ended, "the sessions have ended already")
			return err
		}))
		assert.Equal(t, "none", s.role(alice))
	}
	events := s.events(audit.Query{Action: string(audit.SCIMRemoveMembers)})
	require.Len(t, events, 1)
	assert.Equal(t, "edge", events[0].Details["noticedBy"])
}

// TestAttack_SCIMRestored_Again runs "server sessions end-all --restored" for a restore that was handled
// already, and for one that wasn't. The groups lose the members that the provider has sent since only
// for the second. The sessions, tokens and approvals end each time.
func TestAttack_SCIMRestored_Again(t *testing.T) {
	address := databasetest.URL(t)
	p := &signedIn{main: signintest.NewProvider(t, "main"), other: signintest.NewProvider(t, "other")}
	p.settings = signintest.NewSettings(t, p.main, p.other)
	p.settings.UseSCIM(t, p.main, p.other)
	p.guarded = newGuardedOn(t, databasetest.Connect(t, address), &p.settings, testKeys)
	s := &provisioned{p}
	_, alice, admins := s.admin()

	const handled = "was handled already at"
	run := func(args ...string) string {
		t.Helper()
		var said bytes.Buffer
		require.Zero(t, runSessions(t.Context(), append([]string{"end-all"}, args...), address, &said), said.String())
		return said.String()
	}
	noticed := func(issued time.Time) (ended bool) {
		t.Helper()
		require.NoError(t, s.db.InTx(t.Context(), func(tx pgx.Tx) (err error) {
			ended, err = signin.EndRestored(t.Context(), tx, "edge", issued)
			return err
		}))
		return ended
	}
	restoredAt := func() (at time.Time) {
		t.Helper()
		require.NoError(t, s.db.Query(t.Context(), scanInto(&at), "SELECT restored_at FROM sign_in"))
		return at
	}
	sent := func() { // The provider sends the members again, and alice signs in.
		t.Helper()
		require.Equal(t, http.StatusNoContent, s.patch("/Groups/"+admins, addMember(alice)).Code)
		b := s.as(map[string]any{"sub": "alice"})
		require.Equal(t, "admin", s.role(b))
		s.token(b, "read")
	}
	members := func() (n int) {
		t.Helper()
		require.NoError(t, s.db.Query(t.Context(), scanInto(&n), "SELECT count(*) FROM scim_group_members"))
		return n
	}
	stays := func(name, said string) {
		t.Helper()
		assert.Contains(t, said, "Ended 1 sessions and 1 personal tokens", name)
		assert.Contains(t, said, handled+" "+restoredAt().UTC().Format(time.RFC3339), name)
		assert.Contains(t, said, "--restored --force", name)
		assert.Equal(t, 1, members(), name)
		var approvals bool
		require.NoError(t, s.db.Query(t.Context(), scanInto(&approvals), "SELECT approvals_ended_at > restored_at AND ended_at > restored_at FROM sign_in"))
		assert.True(t, approvals, name)
		assert.Equal(t, "admin", s.role(s.as(map[string]any{"sub": "alice"})), name)
		s.exec("DELETE FROM sessions")
	}
	emptied := func(name, said string) {
		t.Helper()
		assert.Contains(t, said, "Ended 1 sessions and 1 personal tokens", name)
		assert.NotContains(t, said, handled, name)
		assert.Zero(t, members(), name)
	}
	s.exec("DELETE FROM sessions")

	require.True(t, noticed(time.Now()))
	require.Zero(t, members())
	sent()
	at := restoredAt()
	stays("noticed by an agent", run("--restored"))
	assert.Equal(t, at, restoredAt())
	assert.Len(t, s.events(audit.Query{Action: string(audit.SCIMRemoveMembers)}), 1)

	sent()
	emptied("forced", run("--restored", "--force"))
	assert.True(t, restoredAt().After(at))
	sent()
	stays("by the command", run("--restored"))
	assert.False(t, noticed(at), "an agent notices the same restore later")
	assert.Equal(t, 1, members())

	// The backups below have the time of the restore before.
	sent()
	s.exec("CREATE TABLE loaded (LIKE sign_in INCLUDING ALL)")
	s.exec("INSERT INTO loaded SELECT * FROM sign_in")
	s.exec("DROP TABLE sign_in")
	s.exec("ALTER TABLE loaded RENAME TO sign_in")
	emptied("tables made again", run("--restored"))
	sent()
	stays("handled in these tables", run("--restored"))

	sent()
	s.exec("UPDATE sign_in SET restored_at = pg_postmaster_start_time() - interval '1 minute'")
	emptied("started with the files of a backup", run("--restored"))

	sent()
	s.exec("UPDATE sign_in SET restored_in = NULL")
	emptied("nobody knows where it was handled", run("--restored"))

	sent()
	at = restoredAt()
	assert.Contains(t, run(), "Ended 1 sessions and 1 personal tokens\n")
	assert.Equal(t, 1, members(), "there was no restore")
	assert.Equal(t, at, restoredAt())
	require.True(t, noticed(time.Now().Add(time.Second)), "an agent notices a later one")
	assert.Zero(t, members())
}

// TestAttack_SCIMRestored_Meanwhile restores while the provider replaces the members of a group. They are
// all there afterwards if that was later, and nobody if it was earlier.
func TestAttack_SCIMRestored_Meanwhile(t *testing.T) {
	s := newProvisioned(t)
	_, alice, admins := s.admin()
	bob, eve := s.user("bob"), s.user("eve")
	for n := range 60 {
		s.exec("DELETE FROM scim_group_members")
		s.exec("INSERT INTO scim_group_members (group_id, user_id) VALUES ($1, $2), ($1, $3)", admins, alice, eve)
		var rec *httptest.ResponseRecorder
		var err error
		var both sync.WaitGroup
		both.Go(func() {
			rec = s.scim(http.MethodPut, "/Groups/"+admins, groupBody("Platform admins", signintest.AdminGroup, alice, bob))
		})
		both.Go(func() {
			time.Sleep(time.Duration(n%20) * 200 * time.Microsecond)
			_, _, err = signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System, Name: "test"}, true)
		})
		both.Wait()
		require.NoError(t, err, n)
		require.Equal(t, http.StatusOK, rec.Code, "%d: %s", n, rec.Body)
		is := s.scim(http.MethodGet, "/Groups/"+admins, "").Body.String()
		assert.NotContains(t, is, eve, n)
		assert.Equal(t, strings.Contains(is, bob), strings.Contains(is, alice), n)
	}
}

// TestAttack_SCIMRemovedMeanwhile removes somebody at one replica while the other one has a request.
func TestAttack_SCIMRemovedMeanwhile(t *testing.T) {
	s := newProvisioned(t)
	alice, aliceID, _ := s.admin()
	second := &provisioned{&signedIn{guarded: newGuardedOn(t, s.db, &s.settings, testKeys), main: s.main, other: s.other}}
	active := func(value bool) {
		t.Helper()
		rec := s.patch("/Users/"+aliceID, fmt.Sprintf(`{"op": "replace", "path": "active", "value": %t}`, value))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	tokens := make([]string, 0, 3)
	for name, issue := range []func() string{
		func() string { return s.main.AccessToken(map[string]any{"sub": "alice"}) },
		func() string {
			alice = s.as(map[string]any{"sub": "alice"})
			return s.token(alice, "write").Token
		},
	} {
		token := issue()
		tokens = append(tokens, token)
		r := httptest.NewRequest(http.MethodPost, mcpPath, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		asked := false
		// The middleware knows alice, then she is removed, then the request goes on.
		h := auth.Middleware(auth.Keys{SignIn: second.signIn, ByCluster: mcpPath},
			http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				asked = true
				c, err := auth.Again(r.Context())
				require.NoError(t, err)
				assert.True(t, c.May(access.Write, auth.Object{}))
				active(false)
				_, err = auth.Again(r.Context())
				assert.Error(t, err, name)
				active(true)
				_, err = auth.Again(r.Context())
				assert.Error(t, err, "%d: it doesn't come back", name)
			}))
		h.ServeHTTP(httptest.NewRecorder(), r)
		assert.True(t, asked)
	}
	alice = s.as(map[string]any{"sub": "alice"})
	tokens = append(tokens, s.token(alice, "write").Token)
	elsewhere := &signintest.Browser{Handler: second, Cookies: alice.Cookies}
	assert.Equal(t, "admin", second.role(elsewhere))
	require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Users/"+aliceID, "").Code)
	assert.Equal(t, "nobody", second.role(elsewhere))
	for _, token := range tokens {
		assert.Equal(t, http.StatusUnauthorized, do(second, http.MethodGet, "/api/v2/clusters", bearer(token), "").Code)
		assert.Equal(t, http.StatusUnauthorized, do(second, http.MethodPost, mcpPath, bearer(token), initializeBody).Code)
	}
}

// TestAttack_SCIMParallel changes the same group and people many times at once.
func TestAttack_SCIMParallel(t *testing.T) {
	s := newProvisioned(t)
	second := &provisioned{&signedIn{guarded: newGuardedOn(t, s.db, &s.settings, testKeys), main: s.main, other: s.other}}
	group := s.group("Shop", "shop-id")
	const count = 24
	ids := make([]string, count)
	for i := range ids {
		ids[i] = s.user(fmt.Sprintf("user-%d", i))
	}
	var all sync.WaitGroup
	codes := make([][2]int, count)
	for i, id := range ids {
		all.Go(func() {
			on := []*provisioned{s, second}[i%2]
			codes[i][0] = on.patch("/Groups/"+group, fmt.Sprintf(`{"op": "add", "path": "members", "value": [{"value": %q}]}`,
				id)).Code
		})
		all.Go(func() {
			if i%3 == 0 {
				codes[i][1] = second.scim(http.MethodDelete, "/Users/"+id, "").Code
			}
		})
	}
	all.Wait()
	body := s.scim(http.MethodGet, "/Groups/"+group, "").Body.String()
	for i, id := range ids {
		if i%3 == 0 {
			assert.Equal(t, http.StatusNoContent, codes[i][1])
			assert.Contains(t, []int{http.StatusNoContent, http.StatusBadRequest}, codes[i][0],
				"added before, or not there any more")
			assert.NotContains(t, body, id)
			continue
		}
		assert.Equal(t, http.StatusNoContent, codes[i][0])
		assert.Contains(t, body, id, "no change is lost")
	}
}

// TestAttack_SCIM_NoEvent has a database that fails in the middle. Then nothing has changed, and the
// provider, which sends the same again after a 500, succeeds later.
func TestAttack_SCIM_NoEvent(t *testing.T) {
	s := newProvisioned(t)
	alice, _, _ := s.admin()
	bob := s.user("bob")
	shop := s.group("Shop", "", bob)
	browser := s.as(map[string]any{"sub": "bob"})
	contents := func() (all string) {
		for _, table := range []string{"users", "sessions", "personal_tokens", "scim_groups", "scim_group_members",
			"audit_events"} {
			var text string
			require.NoError(t, s.db.Query(t.Context(), scanInto(&text),
				"SELECT coalesce(string_agg(to_jsonb(r)::text, ' ' ORDER BY r::text), '') FROM "+table+" r"))
			all += table + text
		}
		return all
	}
	for _, step := range []struct{ method, path, body string }{
		{http.MethodPost, "/Users", userBody("eve")},
		{http.MethodPatch, "/Users/" + bob, fmt.Sprintf(patchBody, `{"op": "replace", "path": "displayName", "value": "B"}`)},
		{http.MethodPatch, "/Users/" + bob, fmt.Sprintf(patchBody, `{"op": "replace", "path": "active", "value": false}`)},
		{http.MethodPost, "/Groups", groupBody("New", "")},
		{http.MethodPut, "/Groups/" + shop, groupBody("Shop 2", "")},
		{http.MethodDelete, "/Groups/" + shop, ""},
		{http.MethodDelete, "/Users/" + bob, ""},
	} {
		send := func() *httptest.ResponseRecorder { return s.scim(step.method, step.path, step.body) }
		s.exec(`CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'refused by the database'; END $$;
			CREATE TRIGGER refuse BEFORE INSERT ON audit_events FOR EACH STATEMENT EXECUTE FUNCTION refuse()`)
		before := contents()
		rec := send()
		assert.Equal(t, http.StatusInternalServerError, rec.Code, "%s %s: %s", step.method, step.path, rec.Body)
		assert.NotContains(t, rec.Body.String(), "refused by the database")
		assert.Equal(t, before, contents(), "%s %s", step.method, step.path)
		s.exec("DROP TRIGGER refuse ON audit_events")
		rec = send()
		assert.Less(t, rec.Code, 300, "%s %s: %s", step.method, step.path, rec.Body)
		assert.NotEqual(t, before, contents(), "%s %s", step.method, step.path)
	}
	assert.Equal(t, "nobody", s.role(browser))
	assert.Equal(t, "admin", s.role(alice))
}

// TestAttack_SCIMDatabaseAway removes somebody while the database can't be reached.
func TestAttack_SCIMDatabaseAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	s := &signedIn{main: signintest.NewProvider(t, "main"), other: signintest.NewProvider(t, "other")}
	s.settings = signintest.NewSettings(t, s.main, s.other)
	s.settings.UseSCIM(t, s.main, s.other)
	db := databasetest.Connect(t, proxy.URL)
	s.guarded = newGuardedOn(t, db, &s.settings, nil)
	p := &provisioned{s}
	alice, id, _ := p.admin()
	proxy.Cut()
	assert.Equal(t, http.StatusInternalServerError, p.scim(http.MethodDelete, "/Users/"+id, "").Code,
		"the provider tries again after that")
	assert.Equal(t, http.StatusServiceUnavailable, alice.Send(http.MethodGet, "/api/v2/clusters", "").Code,
		"nobody gets in meanwhile")
	proxy.Restore()
	require.Eventually(t, func() bool {
		return p.scim(http.MethodDelete, "/Users/"+id,
			"").Code == http.StatusNoContent
	}, 20*time.Second, 50*time.Millisecond)
	assert.Equal(t, "nobody", p.role(alice))
}

// TestAttack_SCIMLarge sends very large and deep requests.
func TestAttack_SCIMLarge(t *testing.T) {
	s := newProvisioned(t)
	bob := s.user("bob")
	group := s.group("Shop", "", bob)
	many := make([]string, 50_001)
	for i := range many {
		many[i] = fmt.Sprintf("usr_%026d", i)
	}
	filter := func(text string) string { return "/Users?filter=" + url.QueryEscape(text) }
	operation := `{"op": "replace", "path": "displayName", "value": "x"}`
	for name, tt := range map[string]struct {
		method, path, body string
		code               int
	}{
		"body": {http.MethodPost, "/Users", strings.Repeat(" ", 1<<20) + userBody("x"),
			http.StatusRequestEntityTooLarge},
		"body for a group": {http.MethodPost, "/Groups", strings.Repeat(" ", 8<<20) + groupBody("Large", ""),
			http.StatusRequestEntityTooLarge},
		"members": {http.MethodPost, "/Groups", groupBody("Large", "", many...), http.StatusBadRequest},
		"operations": {http.MethodPatch, "/Groups/" + group,
			fmt.Sprintf(patchBody, strings.Repeat(operation+",", 1000)+operation), http.StatusBadRequest},
		"long filter": {http.MethodGet, filter(`userName eq "` + strings.Repeat("a", 5000) + `"`), "",
			http.StatusBadRequest},
		"deep filter": {http.MethodGet, filter(strings.Repeat("(", 1300) + `userName eq "a"` + strings.Repeat(")", 1300)),
			"", http.StatusBadRequest},
		"wide filter": {http.MethodGet, filter(`userName eq "a"` + strings.Repeat(` and id pr`, 300)), "",
			http.StatusBadRequest},
		"deep plain filter": {http.MethodGet, "/Users?filter=" + strings.Repeat("(", 2000) + "id%20pr" + strings.Repeat(")",
			2000), "", http.StatusBadRequest},
		"open filter": {http.MethodGet, filter(strings.Repeat("(", 1300)), "", http.StatusBadRequest},
		"deep path": {http.MethodPatch, "/Users/" + bob,
			fmt.Sprintf(patchBody, `{"op": "remove", "path": "emails[`+strings.Repeat("(", 5000)+`"}`), http.StatusBadRequest},
		"deep name": {http.MethodPatch, "/Users/" + bob,
			fmt.Sprintf(patchBody, `{"op": "add", "value": {"emails[`+strings.Repeat("(", 5000)+`": 1}}`),
			http.StatusBadRequest},
		"deep JSON":     {http.MethodPost, "/Users", `{"x":` + strings.Repeat("[", 100_000), http.StatusBadRequest},
		"long id":       {http.MethodGet, "/Users/" + strings.Repeat("a", 100_000), "", http.StatusNotFound},
		"long name":     {http.MethodPost, "/Users", userBody(strings.Repeat("a", 300)), http.StatusBadRequest},
		"negative page": {http.MethodGet, "/Users?startIndex=-5&count=-1", "", 0},
		"large page":    {http.MethodGet, "/Users?startIndex=999999999&count=999999999", "", 0},
	} {
		start := time.Now()
		rec := s.scim(tt.method, tt.path, tt.body)
		assert.Less(t, time.Since(start), 5*time.Second, name)
		if tt.code != 0 {
			assert.Equal(t, tt.code, rec.Code, "%s: %.300s", name, rec.Body.String())
		}
		assert.Less(t, rec.Code, 500, name)
		assert.Less(t, rec.Body.Len(), 200_000, name)
	}

	s.exec(`INSERT INTO users (id, provider, issuer, subject, name, user_name, scim_profile)
		SELECT 'usr_' || lpad(n::text, 26, '0'), 'main', $1, 'n' || n, 'N', 'n' || n, '{}'
		FROM generate_series(0, 49999) n`, s.main.URL)
	start := time.Now()
	large := s.group("Large", "", many[:50_000]...)
	require.Less(t, s.patch("/Groups/"+large, fmt.Sprintf(`{"op": "remove", "path": "members[value eq \"%s\"]"}`,
		many[7])).Code, 300)
	assert.NotContains(t, s.scim(http.MethodGet, "/Groups/"+large, "").Body.String(), many[7])
	assert.Less(t, time.Since(start), 20*time.Second)
	for _, e := range s.events(audit.Query{Action: string(audit.GroupCreate)}) {
		text, err := json.Marshal(e)
		require.NoError(t, err)
		assert.Less(t, len(text), 10_000, "an event doesn't have all of them")
	}
}
