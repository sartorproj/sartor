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
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/safehttp"
)

// chat is a provider of every kind, for a service that doesn't exist. It shows that the
// tests of this package can be passed, and how.
type chat struct {
	http                             *safehttp.Client
	clock                            func() time.Time
	token, channel, secret, previous string
}

const (
	chatAPI   = "https://api.chat.example.com"
	chatBytes = 3000
	chatAge   = 5 * time.Minute
)

var chatProvider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "chat", Name: "Chat", Kinds: []integration.Kind{integration.Messaging, integration.Alerts, integration.Logs},
		DocsURL: "https://docs.example.com/chat",
		Settings: []integration.Setting{
			{Variable: "SARTOR_CHAT_TOKEN", Secret: true, Required: true, Help: "The token of the app"},
			{Variable: "SARTOR_CHAT_CHANNEL", Default: "C0", Help: "Where messages go"},
			{Variable: "SARTOR_CHAT_SIGNING_SECRET", Secret: true, Help: "What deliveries are signed with"},
			{Variable: "SARTOR_CHAT_SIGNING_SECRET_PREVIOUS", Secret: true, Help: "The one before, while it is replaced"},
		},
		Rights: []string{"messages:write", "logs:read"},
	},
	New: func(env integration.Env, deps integration.Deps) (integration.Instance, error) {
		c := &chat{
			http: deps.HTTP, clock: deps.Clock, token: env.Get("SARTOR_CHAT_TOKEN"), channel: env.Get("SARTOR_CHAT_CHANNEL"),
			secret: env.Get("SARTOR_CHAT_SIGNING_SECRET"), previous: env.Get("SARTOR_CHAT_SIGNING_SECRET_PREVIOUS"),
		}
		switch {
		case !tokenRE.MatchString(c.token):
			return nil, errors.New("SARTOR_CHAT_TOKEN isn't a token")
		case !channelRE.MatchString(c.channel):
			return nil, errors.New("SARTOR_CHAT_CHANNEL isn't the id of a channel")
		}
		return c, nil
	},
}

var (
	tokenRE   = regexp.MustCompile(`^[a-z-]+$`)
	channelRE = regexp.MustCompile(`^C[0-9A-Z]+$`)
	idRE      = regexp.MustCompile(`^[a-z0-9_]+$`)
)

// ask sends a request and reads the answer into out, unless that is nil.
func (c *chat) ask(ctx context.Context, method, path string, in, out any) error {
	var body bytes.Buffer
	if in != nil {
		encoder := json.NewEncoder(&body)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(in); err != nil {
			return integration.ErrRejected
		}
	}
	r, err := http.NewRequestWithContext(ctx, method, chatAPI+path, &body)
	if err != nil {
		return integration.ErrRejected
	}
	r.Header.Set("Authorization", "Bearer "+c.token)
	answer, err := c.http.Do(r)
	if err := integration.Answered(answer, err); err != nil || out == nil {
		return err
	}
	if json.Unmarshal(answer.Body, out) != nil {
		return fmt.Errorf("%w: its answer can't be read", integration.ErrUnavailable)
	}
	return nil
}

func (c *chat) Check(ctx context.Context) error {
	var me struct{ Name string }
	if err := c.ask(ctx, http.MethodGet, "/me", nil, &me); err != nil {
		return err
	}
	if me.Name == "" {
		return fmt.Errorf("%w: its answer can't be read", integration.ErrUnavailable)
	}
	return nil
}

func (c *chat) Limits() integration.MessageLimits {
	return integration.MessageLimits{Bytes: chatBytes, Every: time.Second, CanUpdate: true, CanThread: true}
}

func (c *chat) ValidateDestination(d integration.Destination) error {
	if d.Channel != "" && !channelRE.MatchString(d.Channel) {
		return errors.New("that isn't the id of a channel")
	}
	return nil
}

type chatMessage struct {
	Channel, Thread, Text string
}

// render leaves out what doesn't fit, but never the links.
func (c *chat) render(channel string, m integration.Message) chatMessage {
	line := func(limit int, parts ...string) string {
		text := []rune(strings.Join(parts, ""))
		return html.EscapeString(string(text[:min(len(text), limit)])) + "\n"
	}
	head := line(100, "[", cmp.Or(string(m.State), "note"), "] ", m.Title)
	links := ""
	for _, l := range m.Links {
		links += "<a href=\"" + html.EscapeString(l.URL) + "\">" + line(50, l.Text) + "</a>"
	}
	body := append(make([]string, 0, 1+len(m.Facts)+len(m.Changes)), line(100, m.Text))
	for _, f := range m.Facts {
		body = append(body, line(100, f.Label, ": ", f.Value))
	}
	for _, change := range m.Changes {
		body = append(body, line(100, change.At.Format(time.TimeOnly), " ", change.Text))
	}
	out := chatMessage{Channel: cmp.Or(channel, c.channel), Thread: string(m.Thread)}
	for n := len(body); n >= 0; n-- {
		out.Text = head + strings.Join(body[:n], "") + links
		if encoded, _ := json.Marshal(out); len(encoded) < chatBytes {
			break
		}
	}
	return out
}

func (c *chat) Post(ctx context.Context, to integration.Destination, m integration.Message) (integration.Ref, error) {
	var posted struct{ ID string }
	err := c.ask(ctx, http.MethodPost, "/messages", c.render(to.Channel, m), &posted)
	return integration.Ref(posted.ID), err
}

func (c *chat) Update(ctx context.Context, ref integration.Ref, m integration.Message) error {
	if !idRE.MatchString(string(ref)) {
		return integration.ErrRejected
	}
	return c.ask(ctx, http.MethodPost, "/messages/"+string(ref), c.render("", m), nil)
}

func sign(secret string, at time.Time, body []byte) http.Header {
	stamp := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(stamp + "." + string(body)))
	return http.Header{"X-Chat-Time": {stamp}, "X-Chat-Signature": {hex.EncodeToString(mac.Sum(nil))}}
}

func (c *chat) Verify(h http.Header, body []byte, now time.Time) error {
	seconds, err := strconv.ParseInt(h.Get("X-Chat-Time"), 10, 64)
	at := time.Unix(seconds, 0)
	if err != nil || now.Sub(at).Abs() > chatAge {
		return fmt.Errorf("%w: the delivery has no time or is too old", integration.ErrUnauthorized)
	}
	for _, secret := range []string{c.secret, c.previous} {
		want := sign(secret, at, body).Get("X-Chat-Signature")
		if secret != "" && hmac.Equal([]byte(want), []byte(h.Get("X-Chat-Signature"))) {
			return nil
		}
	}
	return fmt.Errorf("%w: the signature is wrong", integration.ErrUnauthorized)
}

type chatAlert struct {
	ID, Title, State, URL string
}

func (a chatAlert) signal() integration.Signal {
	s := integration.Signal{
		Type: integration.AlertSignal, Fingerprint: a.ID, State: integration.Firing, Severity: integration.UnknownSeverity, Title: a.Title, SourceURL: a.URL,
	}
	if a.State == "done" {
		s.State = integration.Resolved
	}
	return s
}

func (c *chat) Parse(_ http.Header, body []byte) (integration.Delivery, error) {
	var event struct {
		ID, Type string
		Alert    chatAlert
	}
	if json.Unmarshal(body, &event) != nil {
		return integration.Delivery{}, errors.New("the body can't be read")
	}
	d := integration.Delivery{ID: event.ID}
	if event.Type == "alert" {
		d.Signals = []integration.Signal{event.Alert.signal()}
	}
	return d, nil
}

func (c *chat) Refresh(ctx context.Context, _ integration.SignalType, fingerprint string) (integration.Signal, error) {
	if !idRE.MatchString(fingerprint) {
		return integration.Signal{}, integration.ErrRejected
	}
	var a chatAlert
	err := c.ask(ctx, http.MethodGet, "/alerts/"+url.PathEscape(fingerprint), nil, &a)
	if err == nil && a.ID == "" {
		err = integration.ErrUnavailable
	}
	if err != nil {
		return integration.Signal{}, err
	}
	return a.signal(), nil
}

func (c *chat) Logs(ctx context.Context, q integration.LogQuery) (out integration.LogResult, err error) {
	if len(q.Pods) == 0 || len(q.Pods) > integration.MaxLogPods || q.To.Before(q.From) || q.To.Sub(q.From) > integration.MaxLogTime {
		return out, integration.ErrRejected
	}
	var answer struct{ Lines []integration.LogLine }
	if err := c.ask(ctx, http.MethodGet, "/logs", nil, &answer); err != nil {
		return out, err
	}
	if answer.Lines == nil {
		return out, integration.ErrUnavailable
	}
	size := 0
	for _, line := range slices.Backward(answer.Lines) {
		if line.Time.Before(q.From) || line.Time.After(q.To) || !slices.Contains(q.Pods, line.Pod) {
			continue
		}
		if clean := strings.ReplaceAll(line.Text, "hunter2", "REDACTED"); clean != line.Text {
			line.Text = clean
			out.Redacted++
		}
		line.Text = line.Text[:min(len(line.Text), integration.MaxLogLine)]
		size += len(line.Text)
		if len(out.Lines) == min(q.MaxLines, integration.MaxLogLines) || size > min(q.MaxBytes, integration.MaxLogBytes) {
			out.Truncated = true
			break
		}
		out.Lines = append(out.Lines, line)
	}
	slices.Reverse(out.Lines)
	return out, nil
}

func chatCase() Case {
	settings := map[string]string{
		"SARTOR_CHAT_TOKEN": "invented-token", "SARTOR_CHAT_CHANNEL": "C1",
		"SARTOR_CHAT_SIGNING_SECRET": "invented-secret", "SARTOR_CHAT_SIGNING_SECRET_PREVIOUS": "invented-before",
	}
	service := http.NewServeMux()
	answer := func(pattern string, v any) {
		service.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Host != "api.chat.example.com" || r.Header.Get("Authorization") != "Bearer invented-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(v)
		})
	}
	alert := chatAlert{ID: "a1", Title: "It is slow", State: "open", URL: "https://chat.example.com/a1"}
	answer("GET /me", map[string]string{"name": "sartor"})
	answer("POST /messages", map[string]string{"id": "m1"})
	answer("POST /messages/m1", map[string]string{})
	answer("GET /alerts/a1", alert)
	lines := make([]integration.LogLine, 0, 300)
	for i := range 300 {
		lines = append(lines, integration.LogLine{Time: Now.Add(time.Duration(i-300) * time.Second), Pod: "web-1", Text: fmt.Sprintf("line %d password=hunter2", i)})
	}
	answer("GET /logs", map[string]any{"lines": lines})
	refreshed := integration.Signal{
		Type: integration.AlertSignal, Fingerprint: "a1", State: integration.Firing, Severity: integration.UnknownSeverity,
		Title: "It is slow", SourceURL: "https://chat.example.com/a1",
	}
	return Case{
		Provider: chatProvider, Settings: settings, Service: service,
		Messaging: &Messaging{
			Destination: integration.Destination{Channel: "C2"}, WrongDestinations: []integration.Destination{{Channel: "#general"}, {Channel: "C2\n"}},
			Markup: []string{"<b>x</b>", "<!channel>"},
			Text: func(t *testing.T, r Request) string {
				var m chatMessage
				require.NoError(t, json.Unmarshal(r.Body, &m))
				assert.Equal(t, http.MethodPost, r.Method)
				return m.Text
			},
		},
		Alerts: &Alerts{
			Sign: sign, Secret: "SARTOR_CHAT_SIGNING_SECRET", Previous: "SARTOR_CHAT_SIGNING_SECRET_PREVIOUS", SignsBody: true, MaxAge: chatAge,
			Deliveries: []Delivery{{
				Name: "open", Body: []byte(`{"id": "d1", "type": "alert", "alert": {"id": "a1", "title": "It is slow", "state": "open", "url": "https://chat.example.com/a1"}}`),
				Want: []integration.Signal{refreshed},
			}},
			Unknown: []byte(`{"id": "d2", "type": "party"}`), Refresh: &refreshed,
		},
		Logs: &Logs{
			Query:   integration.LogQuery{Cluster: "a", Namespace: "shop", Pods: []string{"web-1"}, From: Now.Add(-time.Minute), To: Now, MaxLines: 100, MaxBytes: 10_000},
			Secrets: []string{"hunter2"},
		},
	}
}

func TestRun(t *testing.T) { Run(t, chatCase()) }

func TestReal(t *testing.T) {
	for _, invented := range []string{
		`{"url": "https://alerts.example.com/x", "host": "http://prometheus.monitoring.svc:9090", "by": "a@example.org"}`,
		`{"u": "http:\/\/web:8080\/", "generatorURL": "http://prometheus-0:9090/graph", "x": "https://api.pagerduty.com/incidents/P1"}`,
	} {
		assert.Empty(t, Real(invented), invented)
	}
	for _, real := range []string{
		`xo` + `xb-1`, `glp` + `at-abc`, `AK` + `IAABCDEFGHIJKL`, "Bearer " + "abcdefghijklmnopqrst",
		`https://ac` + `me.pager` + `duty.com/x`, `https:\/\/ac` + `me.io\/x`, `somebody@ac` + `me.io`, `https://user@ac` + `me.io`, `https://example.com.acme.io`,
	} {
		assert.NotEmpty(t, Real(real), real)
	}
}

// Fixtures are public, so nothing in them may come from a real account.
func TestFixtures_AreInvented(t *testing.T) {
	for _, root := range []string{"..", "../../metrics"} {
		require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Ext(path) == ".md" || !strings.Contains(filepath.ToSlash(path), "/testdata/") {
				return err
			}
			content, err := os.ReadFile(path)
			for _, found := range Real(string(content)) {
				t.Errorf("%s has %s", path, found)
			}
			return err
		}))
	}
}
