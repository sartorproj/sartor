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

package incidentio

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

// keyOnly are the settings without a webhook.
func keyOnly(t *testing.T, service http.HandlerFunc) (*instance, *integrationtest.Fake) {
	t.Helper()
	fake := integrationtest.NewFake(t, service)
	c := with(t, fake.Deps(), varSecret, "", varPrevious, "")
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

// Without webhooks, only the permission for incidents matters, and nothing is accepted.
func TestKeyOnly(t *testing.T) {
	i, fake := keyOnly(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/identity" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, `{"identity": {"name": "Sartor", "roles": ["viewer"]}}`)
	})
	assert.False(t, i.Receives())
	require.NoError(t, i.Check(t.Context()))
	assert.Len(t, fake.Requests(), 1)
	body := fixture(t, "incident-created.json")
	for _, s := range []string{"", secret} {
		require.ErrorIs(t, i.Verify(sign(s, integrationtest.Now, body), body, integrationtest.Now), integration.ErrUnauthorized)
	}
}

func TestPoll(t *testing.T) {
	public := part(t, "incident-status.json", "incident")
	change := func(pairs ...string) string {
		body := string(public)
		for i := 0; i < len(pairs); i += 2 {
			require.Contains(t, body, pairs[i])
			body = strings.Replace(body, pairs[i], pairs[i+1], 1)
		}
		return body
	}
	i, fake := keyOnly(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/identity" {
			_, _ = io.WriteString(w, `{"identity": {"dashboard_url": "https://app.example.com/one"}}`)
			return
		}
		w.Header().Set("Date", "Wed, 04 Mar 2026 05:06:07 GMT")
		_, _ = fmt.Fprintf(w, `{"incidents": [%s], "pagination_meta": {"after": "01NEXT", "page_size": 100, "total_record_count": 238}}`, strings.Join([]string{
			string(public), change(`"visibility": "public"`, `"visibility": "private"`), change(`"standard"`, `"test"`),
			change(`"updated_at": "2026-03-04T05:05:00Z"`, `"updated_at": null`, `"created_at": "2026-03-04T04:30:00Z"`, `"created_at": 7`), `{"id": ""}`, `7`,
		}, ","))
	})
	page, err := i.Poll(t.Context(), integration.PollFrom{Since: time.Date(2026, 3, 4, 1, 0, 0, 0, time.FixedZone("", 2*60*60))})
	require.NoError(t, err)
	hidden := integration.Signal{
		Type: integration.IncidentSignal, Fingerprint: down.Fingerprint, State: integration.UnknownState, Restricted: true, At: *at("2026-03-04T05:05:00Z"),
	}
	assert.Equal(t, integration.PollPage{
		Signals: []integration.Signal{over(down, *at("2026-03-04T05:05:00Z")), hidden}, Next: "01NEXT", At: *at("2026-03-04T05:06:07Z"), Account: "https://app.example.com/one", Unreadable: 3,
	}, page, "the same as with webhooks")

	_, err = i.Poll(t.Context(), integration.PollFrom{Since: integrationtest.Now, Cursor: "01NEXT"})
	require.NoError(t, err)
	_, err = i.Poll(t.Context(), integration.PollFrom{Since: integrationtest.Now, Cursor: "a&b=c"})
	require.ErrorIs(t, err, integration.ErrRejected)
	sent := fake.Requests()
	require.Len(t, sent, 3)
	assert.Equal(t, "/v2/incidents", sent[0].URL.Path)
	assert.Equal(t, "/v1/identity", sent[1].URL.Path, "only once")
	assert.Equal(t, map[string][]string{"updated_at[gte]": {"2026-03-03"}, "page_size": {"100"}}, map[string][]string(sent[0].URL.Query()), "the day in UTC")
	assert.Equal(t, []string{"01NEXT"}, sent[2].URL.Query()["after"])

	_, err = with(t, integration.Deps{}, varAPIKey, "").Instance.(*instance).Poll(t.Context(), integration.PollFrom{})
	require.ErrorIs(t, err, integration.ErrNotSupported)
}

func TestPoll_Failures(t *testing.T) {
	status, body := 0, ""
	i, fake := keyOnly(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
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
		{200, "<html>", integration.CodeUnavailable}, {200, "{}", integration.CodeUnavailable}, {200, `{"incidents": [{}, 7]}`, ""},
	} {
		status, body = c.status, c.body
		_, err := i.Poll(t.Context(), integration.PollFrom{})
		assert.Equal(t, c.code, integration.CodeOf(err), c)
	}
	status, body = 429, ""
	_, err := i.Poll(t.Context(), integration.PollFrom{})
	var limited *integration.RateLimited
	require.ErrorAs(t, err, &limited)
	assert.Equal(t, 7*time.Second, limited.After)
	assert.Len(t, fake.Requests(), 9, "once each, and the account")
	status, body = 200, `{"incidents": []}`
	page, err := i.Poll(t.Context(), integration.PollFrom{})
	require.NoError(t, err)
	assert.Empty(t, page.Signals)
	assert.Empty(t, page.Next)
}

// Incidents can have long texts.
func TestPoll_LargeIncidents(t *testing.T) {
	size := safehttp.MaxResponse / 30
	i, fake := keyOnly(t, func(w http.ResponseWriter, r *http.Request) {
		var n int
		_, _ = fmt.Sscan(r.URL.Query().Get("page_size"), &n)
		one, err := json.Marshal(map[string]any{"id": "01X", "name": "x", "updated_at": "2026-03-04T05:05:00Z", "summary": strings.Repeat("x", size)})
		assert.NoError(t, err)
		_, _ = fmt.Fprintf(w, `{"incidents": [%s]}`, strings.Join(strings.Fields(strings.Repeat(string(one)+" ", n)), ","))
	})
	page, err := i.Poll(t.Context(), integration.PollFrom{})
	require.NoError(t, err)
	assert.Len(t, page.Signals, 25)
	assert.Len(t, fake.Requests(), 4)
	_, err = i.Poll(t.Context(), integration.PollFrom{})
	require.NoError(t, err)
	assert.Len(t, fake.Requests(), 1, "it remembers that")
	size = safehttp.MaxResponse
	page, err = i.Poll(t.Context(), integration.PollFrom{})
	require.NoError(t, err)
	assert.Len(t, page.Signals, 1, "one alone can be larger")
	fake.Requests()
	size = 8 * safehttp.MaxResponse
	page, err = i.Poll(t.Context(), integration.PollFrom{})
	require.NoError(t, err)
	assert.Equal(t, integration.PollPage{Next: "01X", Unreadable: 1, At: page.At}, page, "the next one comes after it")
	size = 1
	page, err = i.Poll(t.Context(), integration.PollFrom{})
	require.NoError(t, err)
	assert.Len(t, page.Signals, 100, "one that is left out doesn't make the others slow")
}

func TestFirstID(t *testing.T) {
	for start, want := range map[string]string{
		`{"pagination_meta": {"id": "no"}, "incidents": [{"creator": {"id": "no"}, "id": "01A", "summary": "xxx`: "01A",
		`{"incidents": [{"creator": {"id": "no"}, "summary": "xxx`:                                               "", `{"incidents": [{"id": 7`: "", `{"incidents": []}`: "", `{"incidents": {}`: "",
		`[`: "", `{"incidents": [{"id": "01`: "", `{"other": 1}`: "", `{"other`: "", "": "",
	} {
		assert.Equal(t, want, firstID([]byte(start)), start)
	}
}

// Nobody says whether incident.io also answers with nothing when the incident before the page
// is gone.
func TestPoll_EmptyPage(t *testing.T) {
	status := http.StatusOK
	i, fake := keyOnly(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/incidents/01BEFORE" {
			w.WriteHeader(status)
		}
		_, _ = io.WriteString(w, `{"incidents": []}`)
	})
	from := integration.PollFrom{Cursor: "01BEFORE"}
	page, err := i.Poll(t.Context(), from)
	require.NoError(t, err)
	assert.Empty(t, page.Next)
	status = http.StatusNotFound
	_, err = i.Poll(t.Context(), from)
	require.ErrorIs(t, err, integration.ErrRejected)
	status = http.StatusBadGateway
	_, err = i.Poll(t.Context(), from)
	require.ErrorIs(t, err, integration.ErrUnavailable)
	fake.Requests()
	_, err = i.Poll(t.Context(), integration.PollFrom{})
	require.NoError(t, err)
	assert.Len(t, fake.Requests(), 1, "a first page can be empty")
}

// The incident before an empty page can itself be too large for one answer. That it
// doesn't fit says that it is there, so the page is the end of the list.
func TestPoll_EmptyPageAfterLargeIncident(t *testing.T) {
	i, _ := keyOnly(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/incidents/01BEFORE" {
			_, _ = fmt.Fprintf(w, `{"incident": {"id": "01BEFORE", "summary": "%s"}}`, strings.Repeat("x", 2<<20))
			return
		}
		_, _ = io.WriteString(w, `{"incidents": []}`)
	})
	page, err := i.Poll(t.Context(), integration.PollFrom{Cursor: "01BEFORE"})
	require.NoError(t, err)
	assert.Empty(t, page.Next)
}

func TestPoll_AccountUnknown(t *testing.T) {
	status := http.StatusBadGateway
	i, _ := keyOnly(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/identity" {
			w.WriteHeader(status)
		}
		_, _ = io.WriteString(w, `{"incidents": []}`)
	})
	page, err := i.Poll(t.Context(), integration.PollFrom{})
	require.NoError(t, err, "the incidents matter more")
	assert.Empty(t, page.Account)
	status = http.StatusTooManyRequests
	_, err = i.Poll(t.Context(), integration.PollFrom{})
	assert.Equal(t, integration.CodeRateLimited, integration.CodeOf(err))
}
