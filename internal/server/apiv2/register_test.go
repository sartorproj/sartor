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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func TestCreateCluster(t *testing.T) {
	db := databasetest.New(t)
	store := clusters.NewStore(db)
	found := AgentAccess{CAHash: "sha256:abc", Servers: []string{"grpcs://sartor.test:8443", "wss://sartor.test"}}
	c := newTester(t, Options{Database: db, Agents: store, AgentAccess: found})
	admin, limited := newKey(t, db, apikey.Admin), newKey(t, db, apikey.Admin, "shop")

	post := func(path, body string, key []string) ClusterRegistration {
		t.Helper()
		var r ClusterRegistration
		c.answer(http.MethodPost, path, c.sendBody(http.MethodPost, path, body, key...), http.StatusCreated, &r)
		return r
	}
	refused := func(path, body string, key []string, status int, code string) {
		t.Helper()
		c.problemOf(c.sendBody(http.MethodPost, path, body, key...), path, status, code)
	}
	r := post("/clusters", `{"name": "shop", "metricsSource": "central", "metricsLabel": "shop-1", "tokenMinutes": 5}`, admin)
	assert.Equal(t, "shop", r.Cluster)
	assert.Equal(t, found.CAHash, r.CaHash)
	assert.Equal(t, found.Servers, r.Servers)
	assert.WithinDuration(t, time.Now().Add(5*time.Minute), r.TokenExpiresAt, time.Minute)
	require.Len(t, r.Commands, 3)
	for _, command := range r.Commands {
		assert.NotContains(t, command.Command, "shop", "the token says which cluster it is")
	}
	assert.Contains(t, r.Commands[1].Command, r.Token)
	assert.Contains(t, r.Commands[2].Command, "config/agent?ref=v1.2.3")
	assert.Contains(t, r.Commands[2].Command, "#--server=grpcs://sartor.test:8443,wss://sartor.test#")
	assert.Contains(t, r.Commands[2].Command, "#/sartor-agent:1.2.3#")
	list, err := store.List(t.Context(), access.Everything())
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, clusters.MetricsCentral, list[0].Metrics.Source)
	assert.Equal(t, "shop-1", list[0].Metrics.Label)

	again := post("/clusters/shop/bootstrap-tokens", `{"replaces": true}`, limited)
	assert.NotEqual(t, r.Token, again.Token)

	refused("/clusters", `{"name": "shop"}`, admin, http.StatusConflict, auth.CodeClusterExists)
	for _, name := range []string{"", " x", "BAD!", "Prod", "a b", "it's", "$(id)", "a/b", "..", strings.Repeat("x", 64)} {
		refused("/clusters", `{"name": "`+name+`"}`, admin, http.StatusBadRequest, auth.CodeInvalidParameter)
	}
	refused("/clusters", `{"name": "x", "tokenMinutes": 0}`, admin, http.StatusBadRequest, auth.CodeInvalidParameter)
	refused("/clusters", `{"name": "x", "tokenMinutes": 10081}`, admin, http.StatusBadRequest, auth.CodeInvalidParameter)
	refused("/clusters", `{"name": "x", "metricsSource": "none"}`, admin, http.StatusBadRequest, auth.CodeInvalidParameter)
	body := c.sendBody(http.MethodPost, "/clusters", `{"name": "x", "metricsSource": "none"}`, admin...).Body.String()
	assert.Contains(t, body, "metricsSource must be auto, agent or central")
	refused("/clusters", `{"name": "x"}`, limited, http.StatusForbidden, auth.CodeForbidden)
	refused("/clusters", `{"name": "x"}`, newKey(t, db, apikey.Operator), http.StatusForbidden, auth.CodeForbidden)
	refused("/clusters/other/bootstrap-tokens", `{}`, admin, http.StatusNotFound, auth.CodeNotFound)
	refused("/clusters/other/bootstrap-tokens", `{}`, limited, http.StatusNotFound, auth.CodeNotFound)
	if list, err = store.List(t.Context(), access.Everything()); assert.NoError(t, err) {
		assert.Len(t, list, 1, "what is refused adds nothing")
	}

	none := newTester(t, Options{Database: db})
	none.problemOf(none.sendBody(http.MethodPost, "/clusters", `{"name": "x"}`, admin...), "/clusters", http.StatusNotImplemented, auth.CodeAgentsRequired)
}

func TestServerAddress(t *testing.T) {
	good := []string{"grpcs://sartor.example.com:8443", "wss://sartor.example.com", "wss://10.0.0.1:443/sartor", "grpcs://[::1]:8443"}
	bad := []string{"grpcs://sartor.example.com", "https://x", "wss://x'; rm -rf /", "wss://x#", "wss://$(id)", "wss://x\n", strings.Repeat("x", 9)}
	for _, a := range slices.Concat(good, bad) {
		assert.Equal(t, slices.Contains(good, a), ServerAddress.MatchString(a), a)
	}
}
