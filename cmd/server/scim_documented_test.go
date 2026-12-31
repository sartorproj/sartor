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
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// documented is a request as the documentation of an identity provider has it. {user}, {other} and
// {group} are the ids of what the test has sent.
type documented struct {
	name, method, path, body string
	code                     int
	// active is whether the person is active afterwards.
	active bool
	// has is in the answer, or for one without a body in what a GET of the same path says then.
	has string
}

func (s *provisioned) documented(user, other, group string, requests []documented) {
	s.Helper()
	ids := strings.NewReplacer("{user}", user, "{other}", other, "{group}", group)
	for _, r := range requests {
		path, body := ids.Replace(r.path), ids.Replace(r.body)
		if r.method == http.MethodPatch {
			body = `{"schemas": ["urn:ietf:params:scim:api:messages:2.0:PatchOp"], "Operations": [` + body + `]}`
		}
		rec := s.scim(r.method, path, body)
		require.Equal(s, r.code, rec.Code, "%s: %s", r.name, rec.Body)
		answer := rec.Body.String()
		if rec.Code == http.StatusNoContent && r.method == http.MethodPatch {
			answer = s.scim(http.MethodGet, path, "").Body.String()
		}
		assert.Contains(s, answer, ids.Replace(r.has), r.name)
		is := into[struct{ Active bool }](s.T, s.scim(http.MethodGet, "/Users/"+user, "")).Active
		assert.Equal(s, r.active, is, r.name)
	}
}

// TestSCIM_DocumentedByEntra has the requests from the documentation of Microsoft Entra ID, with and
// without its flag aadOptscim062020.
// https://learn.microsoft.com/entra/identity/app-provisioning/use-scim-to-provision-users-and-groups
// https://learn.microsoft.com/entra/identity/app-provisioning/application-provisioning-config-problem-scim-compatibility
func TestSCIM_DocumentedByEntra(t *testing.T) {
	s := newProvisioned(t)
	const flagged = `"urn:ietf:params:scim:schemas:extension:enterprise:2.0:User:employeeNumber"`
	user := idIn(t, s.scim(http.MethodPost, "/Users", `{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:User",
		"urn:ietf:params:scim:schemas:extension:enterprise:2.0:User"], "externalId": "object-1", "userName": "test@testuser.com",
		"active": true, "emails": [{"primary": true, "type": "work", "value": "test@testuser.com"}], "meta": {"resourceType": "User"},
		"name": {"formatted": "givenName familyName", "familyName": "familyName", "givenName": "givenName"}, "roles": []}`))
	other := idIn(t, s.scim(http.MethodPost, "/Users", `{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:User",
		"urn:ietf:params:scim:schemas:extension:enterprise:2.0User"], "externalId": "jyoung", "userName": "jyoung@testuser.com",
		"active": true, "addresses": null, "displayName": "Joy Young", "emails": [{"type": "work", "value": "jyoung@Contoso.com",
		"primary": true}], "meta": {"resourceType": "User"}, "name": {"familyName": "Young", "givenName": "Joy"},
		"phoneNumbers": null, "preferredLanguage": null, "title": null, "department": null, "manager": null}`))
	group := idIn(t, s.scim(http.MethodPost, "/Groups", `{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:Group",
		"http://schemas.microsoft.com/2006/11/ResourceManagement/ADSCIM/2.0/Group"], "externalId": "group-1",
		"displayName": "displayName", "meta": {"resourceType": "Group"}}`))
	s.documented(user, other, group, []documented{
		{"get", http.MethodGet, "/Users/{user}", "", 200, true, `"object-1"`},
		{"get nobody", http.MethodGet, "/Users/5171a35d82074e068ce2", "", 404, true, ""},
		{"find", http.MethodGet, "/Users?filter=" + url.QueryEscape(`userName eq "test@testuser.com"`), "", 200, true, "{user}"},
		{"find by id", http.MethodGet, "/Users?filter=" + url.QueryEscape(`externalId eq "jyoung"`), "", 200, true, "{other}"},
		{"find nobody", http.MethodGet, "/Users?filter=" + url.QueryEscape(`userName eq "non-existent user"`), "", 200, true, `"totalResults":0`},
		{"schemas", http.MethodGet, "/Schemas", "", 200, true, "core:2.0:User"},
		{"values", http.MethodPatch, "/Users/{user}", `{"op": "Replace", "path": "emails[type eq \"work\"].value", "value": "updated@microsoft.com"},
			{"op": "Replace", "path": "name.familyName", "value": "updatedFamilyName"}`, 200, true, "updated@microsoft.com"},
		{"user name", http.MethodPatch, "/Users/{user}", `{"op": "Replace", "path": "userName", "value": "5b50@testuser.com"}`, 200, true, "5b50@"},
		{"manager", http.MethodPatch, "/Users/{user}", `{"op": "Add", "path": "manager", "value": [
			{"$ref": "http://x/scim/Users/{other}", "value": "{other}"}]}`, 200, true, ""},
		{"nickName", http.MethodPatch, "/Users/{user}", `{"op": "Add", "path": "nickName", "value": "Babs"}`, 200, true, ""},
		{"nickName, with the flag", http.MethodPatch, "/Users/{user}", `{"op": "add", "path": "nickName", "value": "Babs"}`, 200, true, ""},
		{"many values", http.MethodPatch, "/Users/{user}", `{"op": "Replace", "path": "displayName", "value": "Pvlo"},
			{"op": "Replace", "path": "emails[type eq \"work\"].value", "value": "TestBc@test.microsoft.com"},
			{"op": "Replace", "path": "name.givenName", "value": "Gtfd"}, {"op": "Replace", "path": "name.familyName", "value": "Pkqf"},
			{"op": "Replace", "path": "externalId", "value": "object-1"}, {"op": "Replace", "path": ` + flagged + `, "value": "Eqpj"}`,
			200, true, "Pvlo"},
		{"many values, with the flag", http.MethodPatch, "/Users/{user}", `{"op": "replace", "path": "emails[type eq \"work\"].value",
			"value": "TestMh@test.microsoft.com"}, {"op": "replace", "value": {"displayName": "Bjfe", "name.givenName": "Kkom",
			"name.familyName": "Unua", ` + flagged + `: "Aklq"}}`, 200, true, "Bjfe"},
		{"disable as a text", http.MethodPatch, "/Users/{user}", `{"op": "Replace", "path": "active", "value": "False"}`, 200, false, ""},
		{"enable as a text", http.MethodPatch, "/Users/{user}", `{"op": "Replace", "path": "active", "value": "True"}`, 200, true, ""},
		{"disable", http.MethodPatch, "/Users/{user}", `{"op": "Replace", "path": "active", "value": false}`, 200, false, ""},
		{"enable", http.MethodPatch, "/Users/{user}", `{"op": "Replace", "path": "active", "value": true}`, 200, true, ""},
		{"disable, with the flag", http.MethodPatch, "/Users/{user}", `{"op": "replace", "path": "active", "value": false}`, 200, false, ""},

		{"get a group", http.MethodGet, "/Groups/{group}?excludedAttributes=members", "", 200, false, `"group-1"`},
		{"find a group", http.MethodGet, "/Groups?excludedAttributes=members&filter=" + url.QueryEscape(`displayName eq "displayName"`), "",
			200, false, "{group}"},
		{"group name", http.MethodPatch, "/Groups/{group}", `{"op": "Replace", "path": "displayName", "value": "1879updated"}`, 204, false, "1879updated"},
		{"add a member", http.MethodPatch, "/Groups/{group}", `{"op": "Add", "path": "members", "value": [{"$ref": null, "value": "{other}"}]}`,
			204, false, "{other}"},
		{"remove a member", http.MethodPatch, "/Groups/{group}", `{"op": "Remove", "path": "members", "value": [{"$ref": null, "value": "{other}"}]}`,
			204, false, ""},
		{"remove without $ref", http.MethodPatch, "/Groups/{group}", `{"op": "Remove", "path": "members", "value": [{"value": "{other}"}]}`, 204, false, ""},
		{"remove, with the flag", http.MethodPatch, "/Groups/{group}", `{"op": "remove", "path": "members[value eq \"{other}\"]"}`, 204, false, ""},
		{"delete a group", http.MethodDelete, "/Groups/{group}", "", 204, false, ""},
		{"delete", http.MethodDelete, "/Users/{other}", "", 204, false, ""},
	})
}

// TestSCIM_DocumentedByOkta has the requests from the documentation of Okta.
// https://developer.okta.com/docs/api/openapi/okta-scim/guides/scim-20
func TestSCIM_DocumentedByOkta(t *testing.T) {
	s := newProvisioned(t)
	create := func(name string) string {
		return idIn(t, s.scim(http.MethodPost, "/Users", strings.ReplaceAll(`{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:User"],
			"userName": "NAME@okta.local", "name": {"givenName": "Test", "familyName": "User"}, "emails": [{"primary": true,
			"value": "NAME@okta.local", "type": "work"}], "displayName": "Test User", "locale": "en-US", "externalId": "00u-NAME",
			"groups": [], "password": "1mz050nq", "active": true}`, "NAME", name)))
	}
	user, other := create("test.user"), create("another")
	group := idIn(t, s.scim(http.MethodPost, "/Groups",
		`{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:Group"], "displayName": "Test SCIMv2", "members": []}`))
	put := func(active string) string {
		return `{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:User"], "id": "{user}", "userName": "test.user@okta.local",
			"name": {"givenName": "Another", "middleName": "Excited", "familyName": "User"}, "emails": [{"primary": true,
			"value": "test.user@okta.local", "type": "work", "display": "test.user@okta.local"}], "active": ` + active + `,
			"groups": [], "meta": {"resourceType": "User"}}`
	}
	s.documented(user, other, group, []documented{
		{"find", http.MethodGet, "/Users?filter=userName%20eq%20%22test.user%40okta.local%22&startIndex=1&count=100", "", 200, true, "{user}"},
		{"list", http.MethodGet, "/Users?startIndex=1&count=2", "", 200, true, "{user}"},
		{"get", http.MethodGet, "/Users/{user}", "", 200, true, "{user}"},
		{"update", http.MethodPut, "/Users/{user}", put("true"), 200, true, "{user}"},
		{"disable", http.MethodPatch, "/Users/{user}", `{"op": "replace", "value": {"active": false}}`, 200, false, "{user}"},
		{"enable", http.MethodPatch, "/Users/{user}", `{"op": "replace", "value": {"active": true}}`, 200, true, "{user}"},
		{"disable an integration of the wizard", http.MethodPut, "/Users/{user}", put("false"), 200, false, "{user}"},

		{"groups", http.MethodGet, "/Groups?startIndex=1&count=100", "", 200, false, "{group}"},
		{"find a group", http.MethodGet, "/Groups?filter=displayName%20eq%20%22Test%20SCIMv2%22&startIndex=1&count=100", "", 200, false, "{group}"},
		{"get a group", http.MethodGet, "/Groups/{group}", "", 200, false, "{group}"},
		{"group name", http.MethodPatch, "/Groups/{group}", `{"op": "replace", "value": {"id": "{group}", "displayName": "Test SCIMv20"}}`,
			204, false, "Test SCIMv20"},
		{"everything", http.MethodPut, "/Groups/{group}", `{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:Group"], "id": "{group}",
			"displayName": "Tour Guides", "members": [{"value": "{user}", "display": "Babs Jensen"}]}`, 200, false, "Tour Guides"},
		{"members", http.MethodPatch, "/Groups/{group}", `{"op": "remove", "path": "members[value eq \"{user}\"]"},
			{"op": "add", "path": "members", "value": [{"value": "{other}", "display": "another@okta.local"}]}`, 204, false, "{other}"},
		{"members of the wizard", http.MethodPut, "/Groups/{group}", `{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:Group"],
			"displayName": "Test SCIMv2", "members": [{"value": "{user}", "display": "test.user@okta.local"}]}`, 200, false, "{user}"},
		{"all members", http.MethodPatch, "/Groups/{group}", `{"op": "replace", "path": "members", "value": [
			{"value": "{user}", "display": "test.user@okta.local"}, {"value": "{other}", "display": "test.user@okta.local"}]}`, 204, false, "{other}"},
		{"delete a group", http.MethodDelete, "/Groups/{group}", "", 204, false, ""},
	})
}
