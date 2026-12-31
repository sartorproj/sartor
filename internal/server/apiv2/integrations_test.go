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
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/visible"
)

// What isn't there yet says so, and isn't in the features of the server.
func TestNotYet(t *testing.T) {
	c := newTester(t, Options{}, atelier(prometheus(t)))
	for _, path := range []string{
		"/integrations", "/integrations/slack", "/alerts", "/alerts/a", "/alerts/a/evidence", "/alerts/a/logs", "/incidents", "/incidents/a",
		"/alert-routes", "/alert-routes/a", "/messages", "/cluster-changes?type=rollout&cluster=a&namespace=b", "/promotions", "/promotion-stages",
		"/alerts?state=firing&state=lost&severity=critical&since=2026-01-02T03:04:05Z&kind=Deployment&name=web",
	} {
		c.problem(path, http.StatusNotImplemented, auth.CodeInternal)
	}
	c.problem("/alerts?state=on", http.StatusBadRequest, auth.CodeInvalidParameter)
	c.problem("/cluster-changes?status=x", http.StatusBadRequest, auth.CodeInvalidParameter)
	for _, r := range [][3]string{
		{http.MethodPost, "/integrations/slack/test", ""},
		{http.MethodPost, "/alerts/a/fix", `{"version": "x"}`},
		{http.MethodPut, "/alert-routes/a", `{"position": 1, "destinations": []}`},
		{http.MethodDelete, "/alert-routes/a", ""},
		{http.MethodPost, "/alert-routes/a/test", ""},
	} {
		c.problemOf(c.sendBody(r[0], r[1], r[2], "Content-Type", "application/json"), r[1], http.StatusNotImplemented, auth.CodeInternal)
	}
}

// Services send alerts without an API key. Nothing else can be reached without one.
func TestAlertReceivers_NeedNoKey(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	newKey(t, db, "admin")
	c.problem("/alerts", http.StatusUnauthorized, auth.CodeKeyRequired)
	for _, body := range []string{"{}", "not JSON", strings.Repeat("x", maxBody+1)} {
		rec := c.sendBody(http.MethodPost, "/alert-receivers/alertmanager", body)
		c.problemOf(rec, "/alert-receivers/alertmanager", http.StatusNotImplemented, auth.CodeInternal)
	}
	for _, r := range [][2]string{
		{http.MethodGet, "/alert-receivers/alertmanager"},
		{http.MethodPut, "/alert-receivers/alertmanager"},
		{http.MethodPost, "/alert-receivers/"},
		{http.MethodPost, "/alert-receivers/a/b"},
		{http.MethodPost, "/alert-receivers/../clusters"},
		{http.MethodPost, "/alert-receivers/..%2Fclusters"},
		{http.MethodPost, "/alert-receivers/A"},
		{http.MethodPost, "//alert-receivers/a"},
		{http.MethodPost, "/alerts/a/fix"},
	} {
		rec := c.send(r[0], r[1])
		assert.Equal(t, http.StatusUnauthorized, rec.Code, r)
	}
}

func TestAlertReceivers_LimitOfTheBody(t *testing.T) {
	h := newHandler(Options{})
	r := httptest.NewRequest(http.MethodPost, auth.PathReceivers+"a", nil)
	rec := httptest.NewRecorder()
	h.routes().ServeHTTP(rec, r)
	assert.Equal(t, http.StatusNotImplemented, rec.Code)
	rec = httptest.NewRecorder()
	h.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, auth.PathReceivers+"a", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "POST", rec.Header().Get("Allow"))
}

func TestVisibleTo(t *testing.T) {
	assert.Equal(t, visible.Everything(), visibleTo(auth.Caller{}))
	assert.True(t, visibleTo(auth.Caller{Clusters: []string{}}).Nowhere())
	assert.True(t, visibleTo(auth.Caller{Clusters: []string{"a"}}).Some("a"))
	assert.False(t, visibleTo(auth.Caller{Clusters: []string{"a"}}).Some("b"))
}
