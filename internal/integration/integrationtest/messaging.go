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

package integrationtest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

// Messaging is what the tests have to know about a Messenger.
type Messaging struct {
	Destination integration.Destination
	// WrongDestinations can't exist.
	WrongDestinations []integration.Destination
	// Text returns what people see of a request that posts or changes a message, with the
	// markup of the service. It fails the test if the service wouldn't accept it.
	Text func(t *testing.T, r Request) string
	// Markup are texts that would become a mention, a link or something else in the
	// service if they weren't escaped.
	Markup []string
}

const (
	messageText   = "It was killed twice"
	messageChange = "The image changed to 1.2.4"
)

func message() integration.Message {
	return integration.Message{
		Key: "alert_1/1", Severity: integration.Critical, State: integration.Firing,
		Title: "Memory of web is high", Text: messageText,
		Facts:   []integration.Fact{{Label: "Cluster", Value: "east"}, {Label: "Workload", Value: "shop/web"}},
		Changes: []integration.ChangeLine{{At: Now.Add(-4 * time.Minute), Text: messageChange}},
		Links:   []integration.Link{{Text: "Open in Sartor", URL: "https://sartor.example.com/alerts/alert_1"}},
	}
}

func (r *run) messaging(t *testing.T, m integration.Messenger) {
	c := r.Messaging
	limits := m.Limits()
	assert.Positive(t, limits.Bytes)
	assert.Positive(t, limits.Every)
	require.NotEmpty(t, c.Markup, "Messaging.Markup is needed")

	require.NoError(t, m.ValidateDestination(c.Destination))
	for _, d := range c.WrongDestinations {
		assert.Error(t, m.ValidateDestination(d), "%q", d.Channel)
	}
	assert.Empty(t, r.fake.Requests(), "ValidateDestination must not send anything")

	post := func(t *testing.T, msg integration.Message) (integration.Ref, string) {
		t.Helper()
		ref, err := m.Post(t.Context(), c.Destination, msg)
		require.NoError(t, err)
		return ref, r.text(t, limits)
	}
	ref, text := post(t, message())
	for _, part := range []string{
		"Memory of web is high", messageText, "Cluster", "east", "shop/web", messageChange,
		"Open in Sartor", "https://sartor.example.com/alerts/alert_1",
	} {
		assert.Contains(t, text, part)
	}

	if c.Destination != (integration.Destination{}) {
		_, err := m.Post(t.Context(), c.Destination, message())
		require.NoError(t, err)
		_, err = m.Post(t.Context(), integration.Destination{}, message())
		require.NoError(t, err, "without a destination it goes to the one in the settings")
		sent := r.fake.Requests()
		require.Len(t, sent, 2)
		assert.False(t, sent[0].URL.String() == sent[1].URL.String() && string(sent[0].Body) == string(sent[1].Body), "the destination isn't used")
	}

	t.Run("states and severities", func(t *testing.T) {
		seen := map[string]bool{}
		for _, state := range []integration.State{integration.Firing, integration.Resolved, integration.NoState} {
			msg := message()
			msg.State = state
			_, text := post(t, msg)
			assert.False(t, seen[text], "people have to see the state %q", state)
			seen[text] = true
		}
		for _, severity := range []integration.Severity{integration.Warning, integration.Info, integration.UnknownSeverity, "new"} {
			msg := message()
			msg.Severity = severity
			post(t, msg)
		}
		post(t, integration.Message{Key: "k", Title: "Only a title"})
	})
	t.Run("markup", func(t *testing.T) {
		for _, markup := range c.Markup {
			msg := message()
			msg.Title, msg.Text = "a "+markup+" b", markup
			msg.Facts = []integration.Fact{{Label: markup, Value: markup}}
			msg.Changes[0].Text = markup
			msg.Links[0].Text = markup
			_, text := post(t, msg)
			assert.NotContains(t, text, markup)
		}
	})
	t.Run("too long", func(t *testing.T) {
		msg := message()
		msg.Title, msg.Text = strings.Repeat("ü", limits.Bytes), strings.Repeat("\"<&\n", limits.Bytes)
		msg.Facts, msg.Changes = nil, nil
		for i := range 10 {
			msg.Facts = append(msg.Facts, integration.Fact{Label: fmt.Sprint(i), Value: strings.Repeat("語", limits.Bytes/4)})
		}
		for range 5 {
			msg.Changes = append(msg.Changes, integration.ChangeLine{At: Now, Text: strings.Repeat("x", limits.Bytes/4)})
		}
		_, text := post(t, msg)
		assert.Contains(t, text, msg.Links[0].URL, "the link is what is needed most")
	})
	t.Run("update", func(t *testing.T) {
		msg := message()
		msg.State = integration.Resolved
		err := m.Update(t.Context(), ref, msg)
		if !limits.CanUpdate {
			require.ErrorIs(t, err, integration.ErrNotSupported)
			assert.Empty(t, r.fake.Requests())
			return
		}
		require.NoError(t, err)
		require.NotEmpty(t, ref)
		assert.Contains(t, r.text(t, limits), msg.Title)
		require.Error(t, m.Update(t.Context(), "", msg), "there is no such message")
		for _, strange := range strangeIDs {
			_ = m.Update(t.Context(), integration.Ref(strange), msg)
			r.staysInPath(t, strange)
		}
		r.fake.Requests()
		r.fails(t, false, func(ctx context.Context) error { return m.Update(ctx, ref, msg) })
	})
	if limits.CanThread {
		t.Run("thread", func(t *testing.T) {
			require.NotEmpty(t, ref)
			msg := message()
			msg.Thread = ref
			_, inThread := post(t, msg)
			assert.Equal(t, text, inThread)
		})
	}
	t.Run("failures", func(t *testing.T) {
		r.fails(t, false, func(ctx context.Context) error {
			_, err := m.Post(ctx, c.Destination, message())
			return err
		})
	})
}

// text returns what people see of the only request.
func (r *run) text(t *testing.T, limits integration.MessageLimits) string {
	t.Helper()
	sent := r.fake.Requests()
	require.Len(t, sent, 1)
	assert.LessOrEqual(t, len(sent[0].Body), limits.Bytes)
	assert.True(t, utf8.Valid(sent[0].Body), "a character was cut in two")
	return r.Messaging.Text(t, sent[0])
}
