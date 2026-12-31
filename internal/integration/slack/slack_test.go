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

package slack

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

const (
	invented = "xoxb-" + "invented-token"
	stamp    = "1503435956.000247"
)

// fake answers as the pages of auth.test, chat.postMessage and chat.update on
// docs.slack.dev said on 2026-12-31. The specification that Slack once published is
// archived and lacks blocks, so it isn't used. Nothing here was compared with the real
// service.
func fake() http.Handler {
	mux := http.NewServeMux()
	answer := func(method string, reply func(r request) string) {
		mux.HandleFunc("POST /api/"+method, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			if r.Host != "slack.com" || r.Header.Get("Authorization") != "Bearer "+invented {
				_, _ = io.WriteString(w, `{"ok": false, "error": "invalid_auth"}`)
				return
			}
			w.Header().Set("X-OAuth-Scopes", "chat:write,channels:read")
			var in request
			if method != "auth.test" && json.NewDecoder(r.Body).Decode(&in) != nil {
				_, _ = io.WriteString(w, `{"ok": false, "error": "invalid_json"}`)
				return
			}
			_, _ = io.WriteString(w, reply(in))
		})
	}
	answer("auth.test", func(request) string {
		return `{"ok": true, "url": "https://chat.example.com/", "team": "Example", "user": "sartor", "team_id": "T1", "user_id": "U1", "bot_id": "B1"}`
	})
	posted := func(r request) string {
		return `{"ok": true, "channel": ` + strconv.Quote(r.Channel) + `, "ts": "` + stamp + `", "message": {"type": "message"}}`
	}
	answer("chat.postMessage", posted)
	answer("chat.update", func(r request) string {
		if r.TS != stamp {
			return `{"ok": false, "error": "message_not_found"}`
		}
		return posted(r)
	})
	return mux
}

// shown checks the limits of each part, and returns what people see. What Slack takes
// literally has a mark between its characters, so that it isn't found as markup.
func shown(t *testing.T, sent integrationtest.Request) string {
	t.Helper()
	var r request
	require.NoError(t, json.Unmarshal(sent.Body, &r))
	assert.NotEmpty(t, r.Channel)
	assert.Equal(t, "none", r.Parse, "names of channels and people would become links")
	assert.LessOrEqual(t, utf8.RuneCountInString(r.Text), 4000)
	assert.LessOrEqual(t, len(r.Blocks), 50)
	parts := []string{}
	fits := func(x text, limit int) {
		assert.Equal(t, "plain_text", x.Type)
		assert.NotEmpty(t, x.Text)
		assert.LessOrEqual(t, utf8.RuneCountInString(x.Text), limit)
		parts = append(parts, x.Text)
	}
	for _, b := range r.Blocks {
		switch b.Type {
		case "header":
			fits(*b.Text, 150)
		case "section":
			require.True(t, b.Text != nil || len(b.Fields) > 0)
			if b.Text != nil {
				fits(*b.Text, 3000)
			}
			assert.LessOrEqual(t, len(b.Fields), 10)
			for _, f := range b.Fields {
				fits(f, 2000)
			}
		case "rich_text":
			for _, e := range b.Elements[0].Elements {
				parts = append(parts, escaper.Replace(e.Text), e.URL)
			}
		default:
			t.Errorf("a block of the type %q", b.Type)
		}
	}
	return strings.Join(parts, "\n")
}

func settings() map[string]string {
	return map[string]string{tokenVariable: invented, channelVariable: "C0123456789"}
}

func TestSlack(t *testing.T) {
	integrationtest.Run(t, integrationtest.Case{
		Provider: Provider, Settings: settings(), Service: fake(), WrongAnswer: `{"ok": false, "error": "token_revoked"}`,
		Messaging: &integrationtest.Messaging{
			Destination: integration.Destination{Channel: "G0"}, Text: shown,
			WrongDestinations: []integration.Destination{{Channel: "#general"}, {Channel: "U0123"}, {Channel: "C1\n"}, {Channel: "c1"}},
			Markup:            []string{"<!channel>", "<@U0123>", "<https://example.com|x>", "&lt;"},
		},
	})
}

func start(t *testing.T, service http.Handler, settings map[string]string) (*client, *integrationtest.Fake) {
	t.Helper()
	f := integrationtest.NewFake(t, service)
	c := Provider.Configure(func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, f.Deps())
	require.NoError(t, c.Err)
	return c.Instance.(*client), f
}

func TestErrors(t *testing.T) {
	var body string
	c, _ := start(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }), settings())
	for code, want := range map[string]struct {
		code integration.Code
		text string
	}{
		"invalid_auth":       {integration.CodeUnauthorized, "Slack says invalid_auth"},
		"token_expired":      {integration.CodeUnauthorized, "Slack says token_expired"},
		"missing_scope":      {integration.CodeUnauthorized, "chat:write"},
		"no_permission":      {integration.CodeRejected, "Invite it to the channel"},
		"org_login_required": {integration.CodeUnavailable, "org_login_required"},
		"not_in_channel":     {integration.CodeRejected, "Invite it there"},
		"is_archived":        {integration.CodeRejected, "archived"},
		"ratelimited":        {integration.CodeRateLimited, ""},
		"internal_error":     {integration.CodeUnavailable, "internal_error"},
		"hunter2_strange":    {integration.CodeUnavailable, "doesn't know"},
		"":                   {integration.CodeUnavailable, "doesn't know"},
	} {
		body = `{"ok": false, "error": "` + code + `"}`
		_, err := c.Post(t.Context(), integration.Destination{}, integration.Message{Title: "x"})
		assert.Equal(t, want.code, integration.CodeOf(err), code)
		require.ErrorContains(t, err, want.text)
		assert.NotContains(t, err.Error(), "hunter2")
	}
	for _, body = range []string{`{"ok": true}`, `{"ok": true, "channel": "C1", "ts": "../x"}`} {
		_, err := c.Post(t.Context(), integration.Destination{}, integration.Message{Title: "x"})
		require.ErrorIs(t, err, integration.ErrUnavailable)
	}
}

func TestCheck_MissingRight(t *testing.T) {
	scopes := "channels:read,chat:write.public"
	c, _ := start(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-OAuth-Scopes", scopes)
		_, _ = io.WriteString(w, `{"ok": true}`)
	}), settings())
	err := c.Check(t.Context())
	require.ErrorIs(t, err, integration.ErrUnauthorized)
	require.ErrorContains(t, err, right)
	scopes = "channels:read, chat:write"
	require.NoError(t, c.Check(t.Context()))
	scopes = ""
	require.NoError(t, c.Check(t.Context()), "it isn't known then")
}

func TestThread(t *testing.T) {
	c, f := start(t, fake(), settings())
	for channel, want := range map[string]string{"C1": stamp, "C2": ""} {
		_, err := c.Post(t.Context(), integration.Destination{Channel: channel}, integration.Message{Title: "x", Thread: "C1/" + stamp})
		require.NoError(t, err)
		var r request
		require.NoError(t, json.Unmarshal(f.Requests()[0].Body, &r))
		assert.Equal(t, want, r.Thread, "a thread of another channel isn't there")
	}
	_, err := c.Post(t.Context(), integration.Destination{}, integration.Message{Title: "x", Thread: "nonsense"})
	require.ErrorIs(t, err, integration.ErrRejected)
	assert.Empty(t, f.Requests())
}

func TestUpdate_NoSuchMessage(t *testing.T) {
	c, f := start(t, fake(), settings())
	require.ErrorIs(t, c.Update(t.Context(), "nonsense", integration.Message{Title: "x"}), integration.ErrRejected)
	assert.Empty(t, f.Requests())
}

func TestWithoutChannel(t *testing.T) {
	c, f := start(t, fake(), map[string]string{tokenVariable: invented})
	require.ErrorContains(t, c.ValidateDestination(integration.Destination{}), channelVariable)
	_, err := c.Post(t.Context(), integration.Destination{}, integration.Message{Title: "x"})
	require.ErrorIs(t, err, integration.ErrRejected)
	assert.Empty(t, f.Requests())
	require.NoError(t, c.ValidateDestination(integration.Destination{Channel: "C1"}))
}

func TestSplit(t *testing.T) {
	assert.Equal(t, []string{"ab", "&", "c"}, split("ab&c", 5))
	assert.Equal(t, []string{"日本", "語"}, split("日本語", 2))
	assert.Equal(t, []string{""}, split("", 2))
}
