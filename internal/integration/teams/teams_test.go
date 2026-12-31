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

package teams

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

const address = "https://flows.example.com:443/workflows/w1/triggers/manual/paths/invoke?api-version=1&sig=invented-signature"

// fake answers as Microsoft's pages about webhooks and Workflows for Teams said on
// 2026-12-31. Nothing here was compared with the real service.
var fake = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Query().Get("sig") != "invented-signature" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error": {"code": "DirectApiAuthorizationRequired", "message": "invented"}}`)
		return
	}
	w.WriteHeader(http.StatusAccepted)
})

// shown returns what people see. The text of a TextRun is literal, so characters that are
// markup elsewhere are marked.
func shown(t *testing.T, sent integrationtest.Request) string {
	t.Helper()
	literal := strings.NewReplacer("*", `*\`, "[", `[\`, "<", `<\`)
	assert.Equal(t, address, sent.URL.String())
	var e envelope
	require.NoError(t, json.Unmarshal(sent.Body, &e))
	assert.Equal(t, "message", e.Type)
	require.Len(t, e.Attachments, 1)
	c := e.Attachments[0].Content
	assert.Equal(t, "AdaptiveCard", c.Type)
	assert.LessOrEqual(t, len(c.Actions), 6)
	parts := []string{c.Body[0].Style}
	var read func([]item)
	read = func(items []item) {
		for _, i := range items {
			switch i.Type {
			case "Container":
				read(i.Items)
			case "RichTextBlock":
				require.NotEmpty(t, i.Inlines)
				for _, r := range i.Inlines {
					assert.Equal(t, "TextRun", r.Type)
					assert.NotEmpty(t, r.Text)
					parts = append(parts, literal.Replace(r.Text))
				}
			default:
				t.Errorf("an element of the type %q", i.Type)
			}
		}
	}
	read(c.Body)
	for _, a := range c.Actions {
		assert.Equal(t, "Action.OpenUrl", a.Type)
		parts = append(parts, literal.Replace(a.Title), a.URL)
	}
	return strings.Join(parts, "\n")
}

func TestTeams(t *testing.T) {
	integrationtest.Run(t, integrationtest.Case{
		Provider: Provider, Settings: map[string]string{urlVariable: address}, Service: fake,
		Messaging: &integrationtest.Messaging{
			WrongDestinations: []integration.Destination{{Channel: "General"}}, Text: shown,
			Markup: []string{"**x**", "[x](https://example.com)", "<at>everyone</at>"},
		},
	})
}

func only(url string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		if name == urlVariable {
			return url, true
		}
		return "", false
	}
}

func TestWrongURL(t *testing.T) {
	for _, wrong := range []string{
		"http://flows.example.com/x", "flows.example.com/hunter2", "https://me:hunter2@flows.example.com", "https://", "https://flows.example.com/#hunter2",
		"https://example.webhook.office.com/webhookb2/hunter2", "https://flows.example.com/%zz",
	} {
		c := Provider.Configure(only(wrong), integrationtest.NewFake(t, fake).Deps())
		require.ErrorContains(t, c.Err, urlVariable, wrong)
		assert.NotContains(t, c.Err.Error(), "hunter2")
		assert.Nil(t, c.Instance)
	}
}

func TestHints(t *testing.T) {
	status := 0
	f := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	c := Provider.Configure(only(address), f.Deps())
	require.NoError(t, c.Err)
	for code, want := range map[int]string{400: "turned off", 401: "anyone trigger", 404: "deleted", 410: "deleted", 500: "500"} {
		status = code
		_, err := c.Instance.(integration.Messenger).Post(t.Context(), integration.Destination{}, integration.Message{Title: "x"})
		require.ErrorContains(t, err, want)
		assert.NotContains(t, err.Error(), "invented-signature")
	}
	require.ErrorIs(t, c.Instance.Check(t.Context()), integration.ErrNotSupported)
	assert.False(t, integration.CanCheck(c.Instance))
}
