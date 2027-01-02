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

package pagerduty

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
	"github.com/sartorproj/sartor/internal/safehttp"
)

func keyOnly(t *testing.T, service http.HandlerFunc, more ...string) (*instance, *integrationtest.Fake) {
	t.Helper()
	fake := integrationtest.NewFake(t, service)
	c := with(t, fake.Deps(), append([]string{varSecret, "", varPrevious, ""}, more...)...)
	require.NoError(t, c.Err)
	return c.Instance.(*instance), fake
}

func TestPolling_Settings(t *testing.T) {
	c := with(t, integrationtest.NewFake(t, http.NotFoundHandler()).Deps(), varEvery, "90s", varLookback, "24h")
	require.NoError(t, c.Err)
	assert.Equal(t, integration.Polling{Every: 90 * time.Second, Lookback: 24 * time.Hour}, c.Instance.(*instance).Polling())

	c = with(t, integration.Deps{}, varEvery, "0")
	require.NoError(t, c.Err, "the key is still for questions")
	assert.Zero(t, c.Instance.(*instance).Polling().Every)
	assert.True(t, c.Instance.(*instance).CanCheck())

	c = with(t, integration.Deps{}, varEvery, "0", varSecret, "", varPrevious, "")
	require.ErrorContains(t, c.Err, varSecret+" must be set")
	c = with(t, integration.Deps{}, varSecret, "")
	require.ErrorContains(t, c.Err, varPrevious)
	c = with(t, integration.Deps{}, varSecret, "", varPrevious, "", varAPIKey, "")
	require.ErrorContains(t, c.Err, varAPIKey+" or "+varSecret+" must be set too")
}

func TestKeyOnly(t *testing.T) {
	i, fake := keyOnly(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "api.eu.pagerduty.com", r.Host)
		_, _ = io.WriteString(w, `{"incidents": [], "more": false}`)
	}, varRegion, "eu")
	assert.False(t, i.Receives())
	require.NoError(t, i.Check(t.Context()))
	assert.Len(t, fake.Requests(), 1)
	body := fixture(t, "triggered.json")
	require.ErrorIs(t, i.Verify(sign(secret, integrationtest.Now, body), body, integrationtest.Now), integration.ErrUnauthorized)
}

func TestPoll(t *testing.T) {
	i, fake := keyOnly(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", "Wed, 04 Mar 2026 05:06:07 GMT")
		switch r.URL.Path {
		case "/incidents":
			_, _ = io.WriteString(w, `{"incidents": [
				{"id": "PEXINC1", "title": "Checkout is down", "status": "triggered", "urgency": "high", "incident_key": "shop/web",
				 "html_url": "https://pagerduty.example.com/incidents/PEXINC1", "created_at": "2026-03-04T04:30:00Z", "updated_at": "2026-03-04T04:35:00Z"},
				{"id": ""}
			], "more": false}`)
		case "/log_entries":
			_, _ = io.WriteString(w, `{"log_entries": [
				{"created_at": "2026-03-04T05:00:00Z", "incident": {"id": "PEXINC2", "title": "Old incident", "status": "resolved", "urgency": "low",
				 "html_url": "https://pagerduty.example.com/incidents/PEXINC2", "created_at": "2025-12-01T00:00:00Z", "last_status_change_at": "2026-03-04T05:00:00Z", "resolved_at": "2026-03-04T05:00:00Z"}},
				{"created_at": "2026-03-04T04:50:00Z", "incident": {"id": "PEXINC2", "title": "Old incident", "status": "acknowledged", "urgency": "low",
				 "html_url": "https://pagerduty.example.com/incidents/PEXINC2", "created_at": "2025-12-01T00:00:00Z", "last_status_change_at": "2026-03-04T04:50:00Z"}}
			], "more": false}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	since := *at("2026-03-04T04:00:00Z")
	page, err := i.Poll(t.Context(), integration.PollFrom{Since: since})
	require.NoError(t, err)
	assert.Equal(t, "log:0", page.Next)
	assert.Equal(t, 1, page.Unreadable)
	require.Len(t, page.Signals, 1)
	assert.Equal(t, "PEXINC1", page.Signals[0].Fingerprint)
	assert.Equal(t, "shop/web", page.Signals[0].Key)
	assert.Equal(t, *at("2026-03-04T05:06:07Z"), page.At)

	page, err = i.Poll(t.Context(), integration.PollFrom{Since: since, Cursor: page.Next})
	require.NoError(t, err)
	assert.Empty(t, page.Next)
	require.Len(t, page.Signals, 1, "deduplicated within page, newest wins")
	assert.Equal(t, integration.Resolved, page.Signals[0].State)
	assert.Equal(t, at("2026-03-04T05:00:00Z"), page.Signals[0].EndsAt)

	sent := fake.Requests()
	require.Len(t, sent, 2)
	assert.Equal(t, "all", sent[0].URL.Query().Get("date_range"))
	assert.Equal(t, "created_at:asc", sent[0].URL.Query().Get("sort_by"))
	assert.Equal(t, []string{"triggered", "acknowledged"}, sent[0].URL.Query()["statuses[]"])
	assert.Equal(t, "true", sent[1].URL.Query().Get("is_overview"))
	assert.Equal(t, []string{"incidents"}, sent[1].URL.Query()["include[]"])

	_, err = i.Poll(t.Context(), integration.PollFrom{Since: since, Cursor: "bad"})
	require.ErrorIs(t, err, integration.ErrRejected)
	_, err = with(t, integration.Deps{}, varAPIKey, "").Instance.(*instance).Poll(t.Context(), integration.PollFrom{})
	require.ErrorIs(t, err, integration.ErrNotSupported)
}

func TestPoll_Failures(t *testing.T) {
	status, body := 0, ""
	i, _ := keyOnly(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Ratelimit-Reset", "9")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	i.listing.SetLimit(1000)
	for _, c := range []struct {
		status int
		body   string
		code   integration.Code
	}{
		{401, "", integration.CodeUnauthorized}, {403, "", integration.CodeUnauthorized}, {422, "", integration.CodeRejected}, {500, "", integration.CodeUnavailable},
		{200, "<html>", integration.CodeUnavailable}, {200, "{}", integration.CodeUnavailable}, {200, `{"incidents": [{}]}`, integration.CodeUnavailable},
	} {
		status, body = c.status, c.body
		_, err := i.Poll(t.Context(), integration.PollFrom{})
		assert.Equal(t, c.code, integration.CodeOf(err), c)
	}
	status, body = 429, ""
	_, err := i.Poll(t.Context(), integration.PollFrom{})
	var limited *integration.RateLimited
	require.ErrorAs(t, err, &limited)
	assert.Equal(t, 9*time.Second, limited.After)
}

func TestPoll_LargeIncidents(t *testing.T) {
	size := safehttp.MaxResponse / 30
	i, fake := keyOnly(t, func(w http.ResponseWriter, r *http.Request) {
		var n int
		_, _ = fmt.Sscan(r.URL.Query().Get("limit"), &n)
		one, err := json.Marshal(map[string]any{"id": "P1", "title": strings.Repeat("x", size), "status": "triggered", "created_at": "2026-03-04T05:05:00Z"})
		assert.NoError(t, err)
		_, _ = fmt.Fprintf(w, `{"incidents": [%s], "more": false}`, strings.Join(strings.Fields(strings.Repeat(string(one)+" ", n)), ","))
	})
	page, err := i.Poll(t.Context(), integration.PollFrom{})
	require.NoError(t, err)
	assert.Len(t, page.Signals, 25)
	assert.Len(t, fake.Requests(), 3)
	size = safehttp.MaxResponse
	_, err = i.Poll(t.Context(), integration.PollFrom{})
	require.ErrorIs(t, err, integration.ErrRejected)
}

func TestPoll_PaginationAndCursors(t *testing.T) {
	i, _ := keyOnly(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/incidents":
			_, _ = io.WriteString(w, `{"incidents": [{"id": "P1", "title": "Open", "status": "triggered", "created_at": "2026-03-04T04:00:00Z"}], "more": true}`)
		case "/log_entries":
			switch r.URL.Query().Get("offset") {
			case "0":
				_, _ = io.WriteString(w, `{"log_entries": [
					{"created_at": "2026-03-04T05:00:00Z", "incident": {"id": "P2", "title": "Two", "status": "resolved", "created_at": "2026-03-04T04:00:00Z", "last_status_change_at": "2026-03-04T05:00:00Z"}},
					{"created_at": "2026-03-04T04:59:00Z", "incident": {"id": "P3"}},
					{"created_at": "2026-03-04T04:58:00Z"},
					7
				], "more": true}`)
			case "9999":
				_, _ = io.WriteString(w, `{"log_entries": [
					{"created_at": "2026-03-04T04:30:00Z", "incident": {"id": "P4", "title": "Four", "status": "resolved", "created_at": "2026-03-04T04:00:00Z", "last_status_change_at": "2026-03-04T04:30:00Z"}}
				], "more": true}`)
			default:
				_, _ = io.WriteString(w, `{}`)
			}
		}
	})
	i.listing.SetLimit(1000)
	since := *at("2026-03-04T04:00:00Z")

	for _, bad := range []string{"bad", "open:-1", "open:10000", "log:abc", "log:0@not-a-time"} {
		_, err := i.Poll(t.Context(), integration.PollFrom{Since: since, Cursor: bad})
		require.ErrorIs(t, err, integration.ErrRejected, bad)
	}

	page, err := i.Poll(t.Context(), integration.PollFrom{Since: since})
	require.NoError(t, err)
	assert.Equal(t, "open:1", page.Next)

	page, err = i.Poll(t.Context(), integration.PollFrom{Since: since, Cursor: "log:0@2026-03-04T05:05:00Z"})
	require.NoError(t, err)
	assert.Equal(t, "log:4@2026-03-04T05:05:00Z", page.Next)
	assert.Equal(t, 2, page.Unreadable)
	assert.Len(t, page.Signals, 1)

	page, err = i.Poll(t.Context(), integration.PollFrom{Since: since, Cursor: "log:9999"})
	require.NoError(t, err)
	assert.Equal(t, "log:0@2026-03-04T04:30:01Z", page.Next)

	_, err = i.Poll(t.Context(), integration.PollFrom{Since: since, Cursor: "log:5"})
	require.ErrorIs(t, err, integration.ErrUnavailable)
}
