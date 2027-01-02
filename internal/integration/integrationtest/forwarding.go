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
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

// Forwarding is what the tests have to know about a Forwarder.
type Forwarding struct {
	// Bytes is the most that is sent for one alert.
	Bytes int
	// Read returns what the service understands of a request. It fails the test if the service
	// wouldn't accept it.
	Read func(t *testing.T, r Request) Forwarded
}

// Forwarded is what a service understands of an alert.
type Forwarded struct {
	Key, Title string
	Resolved   bool
	// Text is everything that people see besides the title, with the markup of the service.
	Text string
}

// ForwardedAlert is one with everything in it.
func ForwardedAlert() integration.ForwardedAlert {
	m := message()
	m.Key = ""
	started := Now.Add(-1)
	return integration.ForwardedAlert{
		Key: integration.ForwardKey("alt_1", 3), ID: "alt_1", Message: m, URL: "https://sartor.example.com/alerts/alt_1", StartsAt: &started,
		Cluster: "example-cluster", Namespace: "shop", Kind: "Deployment", Name: "web",
		Labels: map[string]string{"alertname": "MemoryHigh", "team": "payments"},
		Logs:   []integration.LogExcerpt{{From: "web-1/app", Lines: []string{"starting", "out of memory"}}},
	}
}

func (r *run) forwarding(t *testing.T, f integration.Forwarder) {
	rules := f.Rules()
	assert.NotEmpty(t, rules.Receiver)
	assert.Positive(t, rules.Every)
	require.NotNil(t, rules.Matches)
	assert.False(t, integration.CanCheck(r.instance), "a check can't tell whether alerts arrive, and would hide that they don't")

	forward := func(t *testing.T, a integration.ForwardedAlert) (Forwarded, string) {
		t.Helper()
		require.NoError(t, f.Forward(t.Context(), a))
		sent := r.fake.Requests()
		require.Len(t, sent, 1)
		assert.LessOrEqual(t, len(sent[0].Body), r.Forwarding.Bytes)
		assert.True(t, utf8.Valid(sent[0].Body), "a character was cut in two")
		require.True(t, json.Valid(sent[0].Body))
		r.withoutSecrets(t, sent[0].URL.String())
		got := r.Forwarding.Read(t, sent[0])
		assert.Equal(t, a.Key, got.Key)
		assert.Equal(t, a.Message.State == integration.Resolved, got.Resolved)
		return got, string(sent[0].Body)
	}
	got, body := forward(t, ForwardedAlert())
	body = strings.ReplaceAll(body, `\`, "") // It can be escaped.
	assert.Equal(t, "Memory of web is high", got.Title)
	for _, part := range []string{
		messageText, messageChange, "example-cluster", "shop", "web", "MemoryHigh", "payments", "out of memory",
		"https://sartor.example.com/alerts/alt_1",
	} {
		assert.Contains(t, body, part)
	}
	over := ForwardedAlert()
	over.Message.State = integration.Resolved
	forward(t, over)

	t.Run("little is known", func(t *testing.T) {
		for _, state := range []integration.State{integration.Firing, integration.Resolved} {
			forward(t, integration.ForwardedAlert{Key: "sartor-alt_1-1", ID: "alt_1", Message: integration.Message{Title: "Deleted", State: state}})
		}
	})
	t.Run("severities", func(t *testing.T) {
		for _, s := range []integration.Severity{integration.Critical, integration.Warning, integration.Info, integration.UnknownSeverity, "", "new"} {
			a := ForwardedAlert()
			a.Message.Severity = s
			forward(t, a)
		}
	})
	t.Run("credentials in logs", func(t *testing.T) {
		a := ForwardedAlert()
		a.Logs[0].Lines = append(a.Logs[0].Lines, "password=invented-password-1", "broken \xff\xfe")
		_, body := forward(t, a)
		assert.NotContains(t, body, "invented-password-1")
	})
	t.Run("too long", func(t *testing.T) {
		n := r.Forwarding.Bytes
		for name, change := range map[string]func(*integration.ForwardedAlert){
			"title":   func(a *integration.ForwardedAlert) { a.Message.Title = strings.Repeat("語", n) },
			"text":    func(a *integration.ForwardedAlert) { a.Message.Text = strings.Repeat("\"<&\n", n) },
			"changes": func(a *integration.ForwardedAlert) { a.Message.Changes = many(n, a.Message.Changes[0]) },
			"labels": func(a *integration.ForwardedAlert) {
				for i := range 5000 {
					a.Labels[fmt.Sprint("label", i)] = strings.Repeat("\x01", 3000)
				}
			},
			"logs": func(a *integration.ForwardedAlert) {
				a.Logs = many(20, integration.LogExcerpt{From: strings.Repeat("c", 500), Lines: many(200, strings.Repeat("\\`", 4000))})
			},
		} {
			a := ForwardedAlert()
			change(&a)
			_, body := forward(t, a)
			assert.Contains(t, body, a.URL, name)
			assert.Contains(t, body, "MemoryHigh", name)
		}
		all := ForwardedAlert()
		all.Message.Title, all.Message.Text = strings.Repeat("ü", n), strings.Repeat("&\n", n)
		all.Labels = maps.Clone(all.Labels)
		for i := range 500 {
			all.Labels[fmt.Sprint(i)] = strings.Repeat("語", 3000)
		}
		all.Cluster, all.Namespace, all.Kind, all.Name = strings.Repeat("a", 300), strings.Repeat("b", 300), strings.Repeat("c", 300), strings.Repeat("d", 300)
		all.Logs = many(50, integration.LogExcerpt{From: "a", Lines: many(1000, strings.Repeat("\\", 9000))})
		forward(t, all)
	})
	t.Run("the service accepts less", func(t *testing.T) {
		r.fake.fail(&failure{answer: smaller(r.Forwarding.Bytes / 4)})
		defer r.fake.fail(nil)
		a := ForwardedAlert()
		for i := range 60 {
			a.Labels[fmt.Sprint("label", i)] = strings.Repeat("x", 1000)
		}
		a.Logs[0].Lines = many(50, strings.Repeat("x ", 250))
		require.NoError(t, f.Forward(t.Context(), a))
		sent := r.fake.Requests()
		assert.LessOrEqual(t, len(sent), 2)
		r.fake.fail(&failure{answer: smaller(1)})
		assert.Equal(t, integration.CodeRejected, integration.CodeOf(f.Forward(t.Context(), a)))
		assert.LessOrEqual(t, len(r.fake.Requests()), 5, "it can't go on for ever")
	})
	t.Run("failures", func(t *testing.T) {
		r.fails(t, false, func(ctx context.Context) error { return f.Forward(ctx, ForwardedAlert()) })
	})
	if s, ok := f.(integration.StateReader); ok && s.CanRead() {
		t.Run("state", func(t *testing.T) {
			_, err := s.Fires(t.Context(), "sartor-alt_1-1&x=y")
			require.NoError(t, err)
			for _, sent := range r.fake.Requests() {
				assert.False(t, sent.URL.Query().Has("x"))
				assert.Equal(t, "GET", sent.Method)
			}
			r.fails(t, true, func(ctx context.Context) error { _, err := s.Fires(ctx, "sartor-alt_1-1"); return err })
		})
	}
}

func many[T any](n int, one T) []T {
	all := make([]T, n)
	for i := range all {
		all[i] = one
	}
	return all
}
