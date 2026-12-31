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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

const enterprise = "urn:ietf:params:scim:schemas:extension:enterprise:2.0:User"

func addMember(id string) string {
	return fmt.Sprintf(`{"op": "Add", "path": "members", "value": [{"$ref": null, "value": %q}]}`, id)
}

// TestSCIM_MemberRequests has the forms in which identity providers document that they send members.
func TestSCIM_MemberRequests(t *testing.T) {
	s := newProvisioned(t)
	bob, eve := s.user("bob"), s.user("eve")
	path := "/Groups/" + s.group("Shop", "shop-id", bob)
	for _, step := range []struct {
		name, operation string
		code            int
		bob, eve        bool
	}{
		{"add with $ref", addMember(eve), 204, true, true},
		{"remove with $ref", fmt.Sprintf(`{"op": "Remove", "path": "members", "value": [{"$ref": null, "value": %q}]}`, eve), 204, true, false},
		{"add with display", fmt.Sprintf(`{"op": "add", "path": "members", "value": [{"value": %q, "display": "x"}]}`, eve), 204, true, true},
		{"remove an empty list", `{"op": "Remove", "path": "members", "value": []}`, 204, true, true},
		{"remove one object", fmt.Sprintf(`{"op": "Remove", "path": "members", "value": {"value": %q}}`, eve), 204, true, false},
		{"remove by a filter", fmt.Sprintf(`{"op": "remove", "path": "members[value eq \"%s\"]", "value": null}`, bob), 204, false, false},
		{"replace", fmt.Sprintf(`{"op": "replace", "path": "members", "value": [{"value": %q, "display": "a"}, {"value": %q}]}`, bob, eve), 204, true, true},
		{"replace with nobody", `{"op": "replace", "path": "members", "value": []}`, 204, false, false},
		{"replace without a path", fmt.Sprintf(`{"op": "replace", "value": {"members": [{"value": %q}]}}`, bob), 204, true, false},
		{"the name with the id", `{"op": "replace", "value": {"id": "x", "displayName": "Shop 9"}}`, 204, true, false},
		{"the same externalId", `{"op": "Replace", "path": "externalId", "value": "shop-id"}`, 204, true, false},
		{"only the id", `{"op": "replace", "value": {"id": "x"}}`, 204, true, false},
		{"nobody without a path", `{"op": "replace", "value": {"members": []}}`, 204, false, false},
	} {
		rec := s.patch(path, step.operation)
		assert.Equal(t, step.code, rec.Code, "%s: %s", step.name, rec.Body)
		has := s.scim(http.MethodGet, path, "").Body.String()
		assert.Equal(t, step.bob, strings.Contains(has, bob), "%s: bob", step.name)
		assert.Equal(t, step.eve, strings.Contains(has, eve), "%s: eve", step.name)
	}
	assert.Contains(t, s.scim(http.MethodGet, path, "").Body.String(), "Shop 9")
}

// TestSCIM_UnusedAttributes sends what Sartor doesn't keep, together with what it needs.
func TestSCIM_UnusedAttributes(t *testing.T) {
	s := newProvisioned(t)
	id := s.user("bob")
	active := func() bool {
		return into[struct{ Active bool }](t, s.scim(http.MethodGet, "/Users/"+id, "")).Active
	}
	const disable = `, {"op": "Replace", "path": "active", "value": "False"}`
	for name, tt := range map[string]struct {
		operations string
		active     bool
	}{
		"manager as a list":      {`{"op": "Add", "path": "manager", "value": [{"$ref": "http://x/1", "value": "1"}]}` + disable, false},
		"manager as a text":      {`{"op": "Add", "path": "` + enterprise + `:manager", "value": "1"}` + disable, false},
		"no manager":             {`{"op": "Replace", "value": {"` + enterprise + `": {"manager": null}, "active": "False"}}`, false},
		"only the manager":       {`{"op": "Add", "path": "manager", "value": "1"}`, true},
		"only values":            {`{"op": "Add", "value": {"title": 5, "` + enterprise + `:manager": 1}}`, true},
		"an unknown one":         {`{"op": "Add", "path": "foo", "value": "x"}` + disable, false},
		"a role":                 {`{"op": "Add", "path": "roles[primary eq \"True\"].value", "value": "User"}` + disable, false},
		"an address":             {`{"op": "Add", "path": "addresses[type eq \"work\"].formatted", "value": 1}` + disable, false},
		"removes one":            {`{"op": "Remove", "path": "` + enterprise + `:department"}` + disable, false},
		"active with the schema": {`{"op": "Replace", "path": "urn:ietf:params:scim:schemas:core:2.0:User:active", "value": "False"}`, false},
		"the same without path":  {`{"op": "Replace", "value": {"urn:ietf:params:scim:schemas:core:2.0:User:active": "False", "x": 1}}`, false},
		"all in SCHEMA":          {`{"op": "Replace", "value": {"URN:ietf:params:scim:schemas:core:2.0:User": {"active": false}}}`, false},
		"active of another one":  {`{"op": "Replace", "value": {"urn:example:badge": {"active": false}, "urn:example:badge:active": false}}`, true},
		"all in the schema":      {`{"op": "Replace", "value": {"urn:ietf:params:scim:schemas:core:2.0:User": {"active": "False", "x": 1}}}`, false},
	} {
		require.Less(t, s.patch("/Users/"+id, `{"op": "replace", "value": {"active": true}}`).Code, 300)
		b := s.as(map[string]any{"sub": "bob"})
		rec := s.patch("/Users/"+id, tt.operations)
		assert.Less(t, rec.Code, 300, "%s: %s", name, rec.Body)
		assert.Equal(t, tt.active, active(), name)
		assert.Equal(t, map[bool]string{true: "none", false: "nobody"}[tt.active], s.role(b), name)
	}

	require.Less(t, s.patch("/Users/"+id, `{"op": "replace", "value": {"active": true}}`).Code, 300)
	for _, operations := range []string{
		`{"op": "Replace", "path": "active", "value": "maybe"}`, `{"op": "Remove", "path": "active"}`,
		`{"op": "Add", "path": "roles[", "value": 1}`, `{"op": "Add", "value": {"roles[": 1}}`, `"x"`,
	} {
		assert.Equal(t, http.StatusBadRequest, s.patch("/Users/"+id, operations).Code, operations)
		assert.True(t, active(), operations)
	}

	// Nothing that says whether somebody is active is ignored, however it is sent.
	const core = "urn:ietf:params:scim:schemas:core:2.0:User"
	for _, operation := range []string{
		`"path": "` + core + `", "value": {"active": false}`, `"path": "` + strings.ToUpper(core) + `", "value": {"active": false}`,
		`"path": "User", "value": {"active": false}`, `"path": "user.active", "value": false`,
		`"path": "users[value eq \"a:b\"].active", "value": false`,
		`"path": "urn:ietf:params:scim:schemas:core:2.0:active", "value": false`,
		`"value": {"` + core + `": [{"active": false}]}`, `"value": {"user": {"Active": false}, "displayName": "x"}`,
		`"value": {"user.active": false}`, `"value": [{"active": false}]`,
	} {
		assert.Equal(t, http.StatusBadRequest, s.patch("/Users/"+id, `{"op": "replace", `+operation+`}`).Code, operation)
	}
	for _, attribute := range []string{
		`"` + core + `": {"active": false}`, `"` + strings.ToUpper(core) + `": {"active": false}`, `"` + core + `:active": false`,
		`"user": {"active": false}`, `"user.active": false`,
	} {
		assert.Equal(t, http.StatusBadRequest, s.scim(http.MethodPut, "/Users/"+id,
			strings.Replace(userBody("bob"), `"active": true`, attribute, 1)).Code, attribute)
		assert.Equal(t, http.StatusBadRequest, s.scim(http.MethodPost, "/Users",
			strings.Replace(userBody("new"), `"active": true`, attribute, 1)).Code, attribute)
	}
	assert.True(t, active())
	assert.Less(t, s.patch("/Groups/"+s.group("Shop", "", id), `{"op": "add", "value": {"active": false}}`).Code, 300, "groups don't have it")
	for name, manager := range map[string]string{"text": `"5"`, "object": `{"value": "5"}`, "null": "null", "list": "[1]"} {
		idIn(t, s.scim(http.MethodPost, "/Users", fmt.Sprintf(`{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:User", %q],
			"externalId": %q, "userName": %[2]q, "roles": 1, %[1]q: {"manager": %[3]s}}`, enterprise, "manager-"+name, manager)))
	}
	rec := s.scim(http.MethodPut, "/Users/"+id, fmt.Sprintf(`{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:User"], "id": %q,
		"userName": "bob@example.com", "name": {"givenName": "A", "middleName": "E", "familyName": "U"}, "active": false,
		"emails": [{"primary": true, "value": "t@example.com", "type": "work", "display": "t"}], "groups": [],
		"meta": {"resourceType": "User"}}`, id))
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body)
	assert.False(t, active())
}

// TestAttack_SCIMTokenAfterRecreate keeps a token of somebody who was deleted and is created again.
func TestAttack_SCIMTokenAfterRecreate(t *testing.T) {
	s := newProvisioned(t)
	id := s.user("bob")
	admins := s.group("Platform admins", signintest.AdminGroup, id)
	// He has been there for a while.
	s.exec("UPDATE users SET credentials_not_before = now() - interval '1 hour'")
	old := s.main.AccessToken(map[string]any{"sub": "bob", "iat": time.Now().Unix() - 60})
	status, _ := s.status(old)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Users/"+id, "").Code)
	status, _ = s.status(old)
	assert.Equal(t, http.StatusUnauthorized, status)

	require.Equal(t, http.StatusNoContent, s.patch("/Groups/"+admins, addMember(s.user("bob"))).Code)
	status, _ = s.status(old)
	assert.Equal(t, http.StatusUnauthorized, status)
	status, _ = s.status(s.main.AccessToken(map[string]any{"sub": "bob"}))
	assert.Equal(t, http.StatusOK, status, "a new one works at once")
}

// TestSCIM_TurnedOff has people without a user name in their ID token.
func TestSCIM_TurnedOff(t *testing.T) {
	s := newProvisioned(t)
	alice, _, _ := s.admin()
	ids := map[string]string{"bob": s.user("bob"), "eve": s.user("eve")}
	shop := s.group("Shop", "shop-id", ids["bob"])
	s.rule(alice, "shop", groupRule("operator", "scimGroup", shop))
	require.Less(t, s.patch("/Users/"+ids["eve"], `{"op": "replace", "path": "active", "value": false}`).Code, 300)
	s.settings.WriteFile(t, signintest.Config(s.main, s.other)+signintest.MCPConfig(s.main))
	s.guarded = newGuardedOn(t, s.db, &s.settings, testKeys)
	for sub, id := range ids {
		b := s.as(map[string]any{"sub": sub})
		assert.Equal(t, id, *s.session(b).Caller.Subject.ID)
		assert.Equal(t, "none", s.role(b))
	}
	// SCIM disabled eve, which doesn't count any more, also not for a write with a token of the provider.
	s.as(map[string]any{"sub": "eve", "groups": []string{signintest.AdminGroup}})
	access := bearer(s.main.AccessToken(map[string]any{"sub": "eve", "iat": time.Now().Unix() + 1}))
	rec := do(s, http.MethodPut, "/api/v2/access-rules/eve", access, groupRule("viewer", "group", "g"))
	assert.Less(t, rec.Code, 300, rec.Body)

	// On again, nobody counts before they are sent, and with the command the groups are empty until then.
	_, _, err := signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System, Name: "test"}, true)
	require.NoError(t, err)
	s.settings.UseSCIM(t, s.main, s.other)
	s.guarded = newGuardedOn(t, s.db, &s.settings, testKeys)
	s.refused("bob")
	assert.Equal(t, http.StatusNotFound, s.scim(http.MethodPut, "/Users/"+ids["bob"], userBody("bob")).Code)
	assert.Equal(t, http.StatusBadRequest, s.patch("/Groups/"+shop, addMember(ids["bob"])).Code)
	assert.Equal(t, ids["bob"], s.user("bob"), "the same person")
	bob := s.as(map[string]any{"sub": "bob"})
	assert.Equal(t, "none", s.role(bob))
	require.Equal(t, http.StatusNoContent, s.patch("/Groups/"+shop, addMember(ids["bob"])).Code)
	assert.Equal(t, "operator", s.role(bob))
}

// TestSCIM_VersionBefore signs people in with the statement of the version before, which can run at the
// same time during an update.
func TestSCIM_VersionBefore(t *testing.T) {
	s := newProvisioned(t)
	deleted := s.user("eve")
	require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Users/"+deleted, "").Code)
	signIn := func(id, subject string) (is string, at time.Time) {
		require.NoError(t, s.db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&is, &at) }, `INSERT INTO users (id, provider, issuer, subject, name, user_name, email, groups, groups_problem)
			VALUES ($1, 'main', $2, $3, 'n', $3, 'e', '{}', '') ON CONFLICT (provider, issuer, subject) DO UPDATE
			SET name = excluded.name, last_sign_in_at = now() RETURNING id, last_sign_in_at`, id, s.main.URL, subject))
		return is, at
	}
	for _, subject := range []string{"bob", "eve"} {
		first, at := signIn("usr_"+subject, subject)
		assert.Equal(t, "usr_"+subject, first)
		assert.WithinDuration(t, time.Now(), at, time.Minute)
		again, _ := signIn("usr_other", subject)
		assert.Equal(t, first, again)
	}
}

// TestAttack_SCIMGroupName has a provider that looks for a group by name and finds another one.
func TestAttack_SCIMGroupName(t *testing.T) {
	s := newProvisioned(t)
	alice, _, _ := s.admin()
	eve := s.user("eve")
	shop := s.group("Shop", "object-id-1")
	s.rule(alice, "shop", groupRule("operator", "scimGroup", shop))
	find := func(filter string) string {
		return s.scim(http.MethodGet, "/Groups?excludedAttributes=members&filter="+url.QueryEscape(filter), "").Body.String()
	}
	assert.Contains(t, find(`externalId eq "object-id-1"`), shop)
	assert.Contains(t, find(`externalId eq "object-id-2"`), `"totalResults":0`)

	rec := s.scim(http.MethodPost, "/Groups", groupBody("SHOP", "object-id-2", eve))
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Contains(t, rec.Body.String(), "uniqueness")
	rec = s.patch("/Groups/"+shop, `{"op": "Replace", "path": "externalId", "value": "object-id-2"}, `+addMember(eve))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body)
	assert.Equal(t, "none", s.role(s.as(map[string]any{"sub": "eve"})))

	// Without an externalId, as Okta sends them, with the name of a deleted one, or at another provider.
	s.group("Shop", "")
	require.Equal(t, http.StatusNoContent, s.scim(http.MethodDelete, "/Groups/"+shop, "").Code)
	s.group("Shop", "object-id-2")
	idIn(t, s.from("other", http.MethodPost, "/Groups", groupBody("Shop", "object-id-3")))

	// Two at once.
	codes := make(chan int, 8)
	for n := range cap(codes) {
		go func() { codes <- s.scim(http.MethodPost, "/Groups", groupBody("Bank", fmt.Sprint("bank-", n))).Code }()
	}
	created := 0
	for range cap(codes) {
		if <-codes == http.StatusCreated {
			created++
		}
	}
	assert.Equal(t, 1, created)
}

// TestSCIM_LargeGroup sends as many members as a group can have, with a name for each.
func TestSCIM_LargeGroup(t *testing.T) {
	s := newProvisioned(t)
	s.exec(`INSERT INTO users (id, provider, issuer, subject, name, user_name, scim_profile)
		SELECT 'usr_' || lpad(n::text, 26, '0'), 'main', $1, 'n' || n, 'N', 'n' || n, '{}' FROM generate_series(0, 49999) n`, s.main.URL)
	g := s.group("Large", "")
	members := make([]map[string]string, 50_000)
	for i := range members {
		members[i] = map[string]string{"value": fmt.Sprintf("usr_%026d", i), "display": fmt.Sprintf("firstname.lastname%05d@example.com", i)}
	}
	body, err := json.Marshal(map[string]any{"schemas": []string{"urn:ietf:params:scim:schemas:core:2.0:Group"}, "displayName": "Large", "members": members})
	require.NoError(t, err)
	require.Greater(t, len(body), 4<<20)
	rec := s.scim(http.MethodPut, "/Groups/"+g, string(body))
	require.Equal(t, http.StatusOK, rec.Code, "%.300s", rec.Body)
	var count int
	require.NoError(t, s.db.Query(t.Context(), scanInto(&count), "SELECT count(*) FROM scim_group_members"))
	assert.Equal(t, len(members), count)
}

// TestAttack_SCIMLargeAtOnce keeps a large body open. Another large one is refused after a while, small
// ones aren't, and afterwards large ones work again.
func TestAttack_SCIMLargeAtOnce(t *testing.T) {
	s := newProvisioned(t)
	large := strings.Repeat(" ", 1<<20) + groupBody("Large", "")
	open, end := io.Pipe()
	r := httptest.NewRequest(http.MethodPost, signin.PathSCIM+"main/Groups", open)
	r.Header.Set("Authorization", "Bearer "+signintest.SCIMToken("main"))
	first := make(chan int)
	go func() {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, r)
		first <- rec.Code
	}()
	_, err := io.WriteString(end, large[:1<<20]+" ")
	require.NoError(t, err)

	rec := s.scim(http.MethodPost, "/Groups", large)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), "Try again later")
	s.group("Small", "")
	_, err = io.WriteString(end, large[1<<20:])
	require.NoError(t, err)
	require.NoError(t, end.Close())
	assert.Equal(t, http.StatusCreated, <-first)
	assert.Equal(t, http.StatusCreated, s.scim(http.MethodPost, "/Groups", large).Code)
}

// TestSCIM_Emails changes single emails, as Microsoft Entra ID and Okta do it.
func TestSCIM_Emails(t *testing.T) {
	s := newProvisioned(t)
	path := "/Users/" + s.user("bob")
	type email struct {
		Value, Type string
		Primary     bool
	}
	first := email{Value: "bob@example.com", Primary: true}
	work := email{Value: "bob@work.example", Type: "work"}
	for _, step := range []struct {
		name, operation string
		code            int
		want            []email
	}{
		{"one that isn't there", `{"op": "Add", "path": "emails[type eq \"work\"].value", "value": "bob@work.example"}`,
			200, []email{first, work}},
		{"the value of one", `{"op": "Replace", "path": "emails[type eq \"work\"].value", "value": "b@work.example"}`,
			200, []email{first, {Value: "b@work.example", Type: "work"}}},
		{"one as a whole", `{"op": "replace", "path": "emails[type eq \"work\"]", "value": {"value": "bob@work.example"}}`,
			200, []email{first, work}},
		{"another primary one", `{"op": "add", "path": "emails", "value": [{"value": "bob@new.example", "type": "home", "primary": true}]}`,
			200, []email{{Value: "bob@example.com"}, work, {Value: "bob@new.example", Type: "home", Primary: true}}},
		{"the same again", `{"op": "add", "path": "emails", "value": [{"value": "bob@work.example", "type": "work"}]}`,
			200, []email{{Value: "bob@example.com"}, {Value: "bob@new.example", Type: "home", Primary: true}, work}},
		{"by something else", `{"op": "replace", "path": "emails[primary eq true].value", "value": "x@example.com"}`,
			400, []email{{Value: "bob@example.com"}, {Value: "bob@new.example", Type: "home", Primary: true}, work}},
		{"by the value", `{"op": "remove", "path": "emails[value eq \"bob@new.example\"]"}`,
			200, []email{{Value: "bob@example.com"}, work}},
		{"without a value", `{"op": "remove", "path": "emails[type eq \"work\"].value"}`,
			200, []email{{Value: "bob@example.com"}}},
		{"all", `{"op": "replace", "path": "emails", "value": [{"value": "bob@example.com", "primary": true}]}`,
			200, []email{first}},
		{"none", `{"op": "remove", "path": "emails"}`, 200, nil},
	} {
		rec := s.patch(path, step.operation)
		assert.Equal(t, step.code, rec.Code, "%s: %s", step.name, rec.Body)
		has := into[struct{ Emails []email }](t, s.scim(http.MethodGet, path, ""))
		assert.Equal(t, step.want, has.Emails, step.name)
	}
}

// TestSCIM_Refused has requests that can't be understood. None of them changes anything.
func TestSCIM_Refused(t *testing.T) {
	s := newProvisioned(t)
	bob := s.user("bob")
	user, group := "/Users/"+bob, "/Groups/"+s.group("Shop", "shop-id", bob)
	before := s.scim(http.MethodGet, user, "").Body.String() + s.scim(http.MethodGet, group, "").Body.String()
	emails := `{"value": "x@example.com"}`
	for i := range 100 {
		emails += fmt.Sprintf(`, {"value": "x%d@example.com"}`, i)
	}
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"many emails":             s.patch(user, `{"op": "replace", "path": "emails", "value": [`+emails+`]}`),
		"active without a path":   s.patch(user, `{"op": "replace", "value": {"active": "perhaps"}}`),
		"members by name":         s.patch(group, `{"op": "remove", "path": "members[display eq \"Bob\"]"}`),
		"replace one member":      s.patch(group, `{"op": "replace", "path": "members[value eq \"`+bob+`\"]", "value": [{"value": "x"}]}`),
		"member without an id":    s.patch(group, `{"op": "add", "path": "members", "value": [{"display": "Bob"}]}`),
		"another id of the group": s.patch(group, `{"op": "replace", "path": "externalId", "value": "other"}`),
		"group without a name":    s.patch(group, `{"op": "remove", "path": "displayName"}`),
		"line break in the id":    s.scim(http.MethodPost, "/Groups", groupBody("New", "a\nb")),
		"an id like ours":         s.scim(http.MethodPost, "/Groups", groupBody("New", "GRP_1")),
		"group filter":            s.scim(http.MethodGet, "/Groups?filter="+url.QueryEscape(`meta.created eq "x"`), ""),
		"group filter with or":    s.scim(http.MethodGet, "/Groups?filter="+url.QueryEscape(`displayName eq "a" or displayName eq "b"`), ""),
		"user filter inside":      s.scim(http.MethodGet, "/Users?filter="+url.QueryEscape(`(userName co "a") and id eq "b"`), ""),
	} {
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", name, rec.Body)
	}
	assert.Equal(t, before, s.scim(http.MethodGet, user, "").Body.String()+s.scim(http.MethodGet, group, "").Body.String())
}

// TestAttack_SCIMSentDisabled has somebody who signed in before their identity provider used SCIM, and
// whom it then sends as disabled.
func TestAttack_SCIMSentDisabled(t *testing.T) {
	s := newProvisioned(t)
	s.user("bob")
	bob := s.as(map[string]any{"sub": "bob"})
	s.exec("UPDATE users SET scim_profile = NULL WHERE subject = 'bob'")
	id := idIn(t, s.scim(http.MethodPost, "/Users", strings.Replace(userBody("bob"), `"active": true`, `"active": false`, 1)))
	assert.Equal(t, "nobody", s.role(bob))
	s.refused("bob")
	require.Equal(t, http.StatusOK, s.patch("/Users/"+id, `{"op": "replace", "path": "active", "value": true}`).Code)
	assert.Equal(t, "nobody", s.role(bob), "the old session doesn't come back")
}

// TestAttack_SCIMDatabaseRefuses lets the database refuse one statement in the middle of a request. The
// identity provider must hear that it failed, so that it tries again, and nothing may be half done.
func TestAttack_SCIMDatabaseRefuses(t *testing.T) {
	s := newProvisioned(t)
	bob, eve := s.user("bob"), s.user("eve")
	s.as(map[string]any{"sub": "bob"})
	shop := s.group("Shop", "", bob)
	s.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused by the database'; END $$`)
	contents := func() (all string) {
		for _, table := range []string{"users", "sessions", "scim_groups", "scim_group_members", "audit_events"} {
			var text string
			require.NoError(t, s.db.Query(t.Context(), scanInto(&text),
				"SELECT coalesce(string_agg(to_jsonb(r)::text, ' ' ORDER BY r::text), '') FROM "+table+" r"))
			all += table + text
		}
		return all
	}
	disable := fmt.Sprintf(patchBody, `{"op": "replace", "path": "active", "value": false}`)
	for _, tt := range []struct{ method, path, body, statement string }{
		{http.MethodPost, "/Users", userBody("new"), "INSERT ON users"},
		{http.MethodPatch, "/Users/" + bob, disable, "UPDATE ON users"},
		{http.MethodPatch, "/Users/" + bob, disable, "DELETE ON sessions"},
		{http.MethodDelete, "/Users/" + bob, "", "DELETE ON sessions"},
		{http.MethodDelete, "/Users/" + bob, "", "DELETE ON scim_group_members"},
		{http.MethodPost, "/Groups", groupBody("New", ""), "INSERT ON scim_groups"},
		{http.MethodPost, "/Groups", groupBody("New", "", bob), "INSERT ON scim_group_members"},
		{http.MethodPut, "/Groups/" + shop, groupBody("Shop", "", eve), "DELETE ON scim_group_members"},
		{http.MethodPut, "/Groups/" + shop, groupBody("Shop", "", bob, eve), "INSERT ON scim_group_members"},
		{http.MethodPut, "/Groups/" + shop, groupBody("Shop 2", "", bob), "UPDATE ON scim_groups"},
		{http.MethodDelete, "/Groups/" + shop, "", "UPDATE ON scim_groups"},
		{http.MethodDelete, "/Groups/" + shop, "", "DELETE ON scim_group_members"},
	} {
		name := tt.method + " " + tt.path + ", " + tt.statement
		_, table, _ := strings.Cut(tt.statement, " ON ")
		s.exec("CREATE TRIGGER refuse BEFORE " + tt.statement + " FOR EACH STATEMENT EXECUTE FUNCTION refuse()")
		before := contents()
		rec := s.scim(tt.method, tt.path, tt.body)
		assert.Equal(t, http.StatusInternalServerError, rec.Code, "%s: %s", name, rec.Body)
		assert.NotContains(t, rec.Body.String(), "refused by the database", name)
		assert.Equal(t, before, contents(), name)
		s.exec("DROP TRIGGER refuse ON " + table)
	}

	// The members can't be read. An empty list would look as if they had left.
	s.exec("ALTER TABLE scim_group_members RENAME TO away")
	for _, r := range [][3]string{
		{http.MethodGet, "/Groups/" + shop}, {http.MethodGet, "/Groups"}, {http.MethodPut, "/Groups/" + shop, groupBody("Shop", "", eve)},
	} {
		assert.Equal(t, http.StatusInternalServerError, s.scim(r[0], r[1], r[2]).Code, "%s %s", r[0], r[1])
	}
	s.exec("ALTER TABLE away RENAME TO scim_group_members")
	assert.Contains(t, s.scim(http.MethodGet, "/Groups/"+shop, "").Body.String(), bob)
}
