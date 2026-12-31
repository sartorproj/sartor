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

package integrationenv

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	_ "github.com/sartorproj/sartor/internal/integration/all"
	"github.com/sartorproj/sartor/internal/messages"
)

const (
	// chatAddress is what slack.com and the host of the workflow lead to in the
	// cluster.
	chatAddress = ":18444"
	slackHost   = "slack.com"
	slackPost   = "/api/chat.postMessage"
	slackUpdate = "/api/chat.update"

	serverName = "sartor-server"
	slackID    = "slack"
	teamsID    = "teams"
)

// TestMessages lets a real server send to a fake Slack and a fake workflow of
// Teams, through the DNS of the cluster and TLS. The parts follow each other,
// because one that is limited or refused affects the others.
func TestMessages(t *testing.T) {
	c := cluster(t)
	rolledOut(t, c, client.ObjectKey{Namespace: namespace, Name: serverName})
	s := &sartor{
		t: t, c: c, address: nodePort(t, c, 30080), key: secretValue(t, c, "sartor-api-keys", "api-key"),
		token: secretValue(t, c, "sartor", "slack-token"), workflow: secretValue(t, c, "sartor", "teams-url"),
		run: time.Now().UTC().Format("150405"),
	}
	s.openStore()
	chat := newFakeChat(t, c, s.token, s.workflow)
	t.Cleanup(func() { s.checkLogs() })

	t.Run("sends, answers and changes", func(t *testing.T) {
		const channel = "C0EXAMPLE1"
		parent := s.message("sent", slackID, channel)
		reply := s.message("reply", slackID, channel)
		reply.ReplyTo = parent.Key
		card := s.message("card", teamsID, "")
		s.put(t, parent, reply, card)
		for _, m := range []messages.Message{parent, reply, card} {
			sent := s.finished(t, m, messages.Sent)
			assert.Equal(t, 1, sent.Attempts)
			assert.Empty(t, sent.Error)
		}
		posts := chat.about(channel)
		require.Len(t, posts, 2)
		assert.Contains(t, posts[0].body, parent.Content.Title)
		assert.Empty(t, posts[0].thread)
		assert.Contains(t, posts[1].body, reply.Content.Title)
		assert.Equal(t, posts[0].ts, posts[1].thread, "the answer is in the thread")
		assert.GreaterOrEqual(t, posts[1].at.Sub(posts[0].at), 900*time.Millisecond, "one message a second")
		cards := chat.about(card.Content.Title)
		require.Len(t, cards, 1)

		parent.Content.State, card.Content.State = integration.Resolved, integration.Resolved
		s.put(t, parent, card)
		eventually(t, "both were told that it is over", time.Minute, func(context.Context) error {
			if n := len(chat.about(channel)); n < 3 {
				return fmt.Errorf("%d requests to Slack", n)
			}
			if n := len(chat.about(card.Content.Title)); n < 2 {
				return fmt.Errorf("%d requests to Teams", n)
			}
			return nil
		})
		s.finished(t, parent, messages.Sent)
		posts = chat.about(channel)
		require.Len(t, posts, 3)
		assert.Equal(t, slackUpdate, posts[2].path, "Slack changes the message")
		assert.Equal(t, posts[0].ts, posts[2].ts)
		cards = chat.about(card.Content.Title)
		require.Len(t, cards, 2, "Teams gets another one")
		assert.GreaterOrEqual(t, cards[1].at.Sub(cards[0].at), 11*time.Second, "one card in 12 seconds")
	})

	t.Run("connection test", func(t *testing.T) {
		assert.Equal(t, "connected", s.test(t).State)

		chat.answerSlack(func(*chatRequest) *chatAnswer { return slackError("token_revoked") })
		defer chat.answerSlack(nil)
		failed := s.test(t)
		assert.Equal(t, "failed", failed.State)
		assert.Contains(t, failed.Message, "token_revoked")
		assert.NotContains(t, failed.Message, s.token)
	})

	t.Run("refused", func(t *testing.T) {
		const channel = "C0EXAMPLE2"
		chat.answerSlack(func(*chatRequest) *chatAnswer { return slackError("not_in_channel") })
		defer chat.answerSlack(nil)
		m := s.message("refused", slackID, channel)
		m.Fallback = &messages.Destination{Integration: teamsID}
		s.put(t, m)
		failed := s.finished(t, m, messages.Failed)
		assert.Equal(t, 1, failed.Attempts)
		assert.Contains(t, failed.Error, "the app isn't a member of the channel")
		eventually(t, "the second destination got it", time.Minute, func(context.Context) error {
			if len(chat.about(m.Content.Title)) < 2 {
				return errors.New("nothing arrived")
			}
			return nil
		})
		assert.Len(t, chat.about(channel), 1, "nobody asks again after a refusal")
	})

	t.Run("limited", func(t *testing.T) {
		const channel, other, wait = "C0EXAMPLE3", "C0EXAMPLE4", 20 * time.Second
		chat.answerSlack(func(*chatRequest) *chatAnswer {
			return &chatAnswer{
				status: http.StatusTooManyRequests, header: http.Header{"Retry-After": {fmt.Sprint(wait.Seconds())}},
				body: `{"ok": false, "error": "ratelimited"}`,
			}
		})
		first, second := s.message("limited", slackID, channel), s.message("behind", slackID, other)
		s.put(t, first)
		waiting := s.attempted(t, first, "")
		chat.answerSlack(nil)
		s.put(t, second)
		assert.Equal(t, messages.Pending, waiting.State)
		assert.Equal(t, 2, s.finished(t, first, messages.Sent).Attempts)
		assert.Equal(t, 1, s.finished(t, second, messages.Sent).Attempts)
		requests := chat.about(channel)
		require.Len(t, requests, 2)
		assert.GreaterOrEqual(t, requests[1].at.Sub(requests[0].at), wait)
		others := chat.about(other)
		require.Len(t, others, 1)
		assert.GreaterOrEqual(t, others[0].at.Sub(requests[0].at), wait-time.Second, "the limit is for all channels")
	})

	t.Run("another certificate", func(t *testing.T) {
		const channel = "C0EXAMPLE5"
		chat.trust(false)
		defer chat.trust(true)
		m := s.message("intercepted", slackID, channel)
		s.put(t, m)
		s.attempted(t, m, "The certificate isn't valid")
		assert.Empty(t, chat.about(channel), "nothing was sent")
		chat.trust(true)
		s.finished(t, m, messages.Sent)
		assert.Len(t, chat.about(channel), 1)
	})

	t.Run("a new server goes on", func(t *testing.T) {
		const channel = "C0EXAMPLE6"
		chat.answerSlack(func(*chatRequest) *chatAnswer { return &chatAnswer{status: http.StatusServiceUnavailable} })
		defer chat.answerSlack(nil)
		m := s.message("outage", slackID, channel)
		s.put(t, m)
		s.attempted(t, m, "503")
		s.checkLogs() // They go with the pod.
		s.replace(t)
		before := len(chat.about(channel))
		chat.answerSlack(nil)
		sent := s.finished(t, m, messages.Sent)
		assert.GreaterOrEqual(t, sent.Attempts, 2)
		assert.Len(t, chat.about(channel), before+1, "it came once")
	})

	t.Run("a server is killed while it sends", func(t *testing.T) {
		const channel = "C0EXAMPLE7"
		sending := make(chan struct{})
		var once sync.Once
		chat.answerSlack(func(r *chatRequest) *chatAnswer {
			once.Do(func() { close(sending) })
			<-r.gone
			return nil
		})
		defer chat.answerSlack(nil)
		m := s.message("killed", slackID, channel)
		s.put(t, m)
		select {
		case <-sending:
		case <-time.After(time.Minute):
			require.Fail(t, "nothing was sent")
		}
		// It could neither give its job back nor save anything.
		s.kill(t)
		chat.answerSlack(nil)
		sent := s.finished(t, m, messages.Sent)
		assert.Equal(t, 2, sent.Attempts, "the attempt that was interrupted counts")
		assert.Len(t, chat.about(channel), 2)
	})
}

// sartor is the server in the cluster.
type sartor struct {
	t                    *testing.T
	c                    client.Client
	address, key         string
	token, workflow, run string

	db    *database.DB
	store *messages.Store
}

// openStore connects to the database of the server. Messages are put there as
// the server itself does it, because nothing in the API sends one yet.
func (s *sartor) openStore() {
	t := s.t
	node, err := url.Parse(nodePort(t, s.c, 30432))
	require.NoError(t, err)
	address := url.URL{
		Scheme: "postgres", User: url.UserPassword("sartor", secretValue(t, s.c, "sartor", "database-password")),
		Host: node.Host, Path: "/sartor", RawQuery: "sslmode=disable",
	}
	s.db, err = database.Open(address.String())
	require.NoError(t, err)
	t.Cleanup(s.db.Close)
	require.NoError(t, s.db.Prepare(t.Context(), logr.Discard()))
	settings := map[string]string{"SARTOR_SLACK_BOT_TOKEN": s.token, "SARTOR_TEAMS_WEBHOOK_URL": s.workflow}
	set := integration.Load(integration.All(), func(name string) (string, bool) {
		value, ok := settings[name]
		return value, ok
	}, integration.Deps{Clock: time.Now, Log: logr.Discard()})
	s.store = messages.NewStore(s.db, set)
}

// message returns one whose title is in no other message, also not of an
// earlier run.
func (s *sartor) message(name, to, channel string) messages.Message {
	name += "-" + s.run
	return messages.Message{
		Key: "integration-env/" + name, To: messages.Destination{Integration: to, Channel: channel},
		Content: integration.Message{
			Severity: integration.Critical, State: integration.Firing, Title: "example-api " + name, Text: "Example",
			Links: []integration.Link{{Text: "Open", URL: "https://sartor.example.com/"}},
		},
	}
}

func (s *sartor) put(t *testing.T, list ...messages.Message) {
	t.Helper()
	require.NoError(t, s.db.InTx(t.Context(), func(tx pgx.Tx) error {
		for _, m := range list {
			if err := s.store.Put(t.Context(), tx, m); err != nil {
				return err
			}
		}
		return nil
	}))
}

type messageStatus struct {
	Title    string `json:"title"`
	State    string `json:"state"`
	Attempts int    `json:"attempts"`
	Error    string `json:"error"`
}

// status is what the API says about the message to its first destination.
func (s *sartor) status(ctx context.Context, m messages.Message) (messageStatus, error) {
	var list struct {
		Items []messageStatus `json:"items"`
	}
	path := "/api/v2/messages?pageSize=100&integration=" + m.To.Integration
	if err := s.request(ctx, http.MethodGet, path, &list); err != nil {
		return messageStatus{}, err
	}
	for _, item := range list.Items {
		if item.Title == m.Content.Title {
			return item, nil
		}
	}
	return messageStatus{}, fmt.Errorf("%q isn't among %d messages", m.Content.Title, len(list.Items))
}

func (s *sartor) finished(t *testing.T, m messages.Message, state string) (found messageStatus) {
	t.Helper()
	// After a kill, nobody sends for two minutes, and then the next attempt can
	// be a minute away.
	eventually(t, m.Content.Title+" is "+state, 5*time.Minute, func(ctx context.Context) (err error) {
		if found, err = s.status(ctx, m); err == nil && found.State != state {
			err = fmt.Errorf("unexpected status %+v", found)
		}
		return err
	})
	return found
}

// attempted waits until the message could not be sent, for this reason.
func (s *sartor) attempted(t *testing.T, m messages.Message, reason string) (found messageStatus) {
	t.Helper()
	eventually(t, m.Content.Title+" was tried", time.Minute, func(ctx context.Context) (err error) {
		if found, err = s.status(ctx, m); err == nil && (found.Error == "" || !strings.Contains(found.Error, reason)) {
			err = fmt.Errorf("unexpected status %+v", found)
		}
		return err
	})
	return found
}

type integrationStatus struct {
	State   string `json:"state"`
	Message string `json:"message"`
}

func (s *sartor) test(t *testing.T) (found integrationStatus) {
	t.Helper()
	require.NoError(t, s.request(t.Context(), http.MethodPost, "/api/v2/integrations/slack/test", &found))
	return found
}

func (s *sartor) request(ctx context.Context, method, path string, into any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, s.address+path, nil)
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+s.key)
	answer, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer func() { _ = answer.Body.Close() }()
	body, err := io.ReadAll(answer.Body)
	if err != nil {
		return err
	}
	if answer.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %s: %s", method, path, answer.Status, body)
	}
	return json.Unmarshal(body, into)
}

func (s *sartor) pods(ctx context.Context) ([]corev1.Pod, error) {
	var list corev1.PodList
	err := s.c.List(ctx, &list, client.InNamespace(namespace), client.MatchingLabels{"app": serverName})
	return list.Items, err
}

// replace rolls out a new pod, as a new version of Sartor does, and waits until
// the old one is gone.
func (s *sartor) replace(t *testing.T) {
	t.Helper()
	old, err := s.pods(t.Context())
	require.NoError(t, err)
	require.Len(t, old, 1)
	key := client.ObjectKey{Namespace: namespace, Name: serverName}
	var d appsv1.Deployment
	require.NoError(t, s.c.Get(t.Context(), key, &d))
	d.Spec.Template.Annotations = map[string]string{"example.com/restarted": time.Now().Format(time.RFC3339Nano)}
	require.NoError(t, s.c.Update(t.Context(), &d))
	rolledOut(t, s.c, key)
	eventually(t, "the old server is gone", time.Minute, func(ctx context.Context) error {
		pods, err := s.pods(ctx)
		if err == nil && (len(pods) != 1 || pods[0].Name == old[0].Name) {
			err = fmt.Errorf("there are %d pods", len(pods))
		}
		return err
	})
}

// kill ends the process of the server without letting it finish anything.
func (s *sartor) kill(t *testing.T) {
	t.Helper()
	pods, err := s.pods(t.Context())
	require.NoError(t, err)
	require.Len(t, pods, 1)
	s.kubectl(t.Context(), "exec", pods[0].Name, "--container=killer", "--", "sh", "-c", "kill -9 $(pidof server)")
	eventually(t, "the server runs again", time.Minute, func(ctx context.Context) error {
		pods, err := s.pods(ctx)
		if err != nil {
			return err
		}
		for _, container := range pods[0].Status.ContainerStatuses {
			if last := container.LastTerminationState.Terminated; container.Name == "server" && container.Ready && last != nil {
				assert.Equal(t, int32(137), last.ExitCode, "it was killed")
				return nil
			}
		}
		return errors.New("it hasn't started again")
	})
}

// checkLogs makes sure that the server never wrote a secret.
func (s *sartor) checkLogs() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pods, err := s.pods(ctx)
	require.NoError(s.t, err)
	signature := s.workflow[strings.LastIndex(s.workflow, "sig=")+len("sig="):]
	for _, pod := range pods {
		logs := s.kubectl(ctx, "logs", pod.Name, "--container=server")
		for _, container := range pod.Status.ContainerStatuses {
			if container.Name == "server" && container.RestartCount > 0 {
				logs += s.kubectl(ctx, "logs", pod.Name, "--container=server", "--previous")
			}
		}
		assert.Contains(s.t, logs, "Integration enabled")
		for name, secret := range map[string]string{"token": s.token, "signature": signature, "API key": s.key} {
			assert.False(s.t, strings.Contains(logs, secret), "the %s is in the log of %s", name, pod.Name)
		}
	}
}

func (s *sartor) kubectl(ctx context.Context, args ...string) string {
	s.t.Helper()
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", os.Getenv(kubeconfigEnv), "--namespace", namespace}, args...)...)
	out, err := cmd.CombinedOutput()
	require.NoError(s.t, err, "kubectl %v: %s", args[0], out)
	return string(out)
}

// fakeChat is Slack and a workflow of Teams. It answers as fake in
// internal/integration/slack does.
type fakeChat struct {
	server          *httptest.Server
	certificate     tls.Certificate
	token, workflow string

	mu        sync.Mutex
	untrusted bool
	slack     func(*chatRequest) *chatAnswer
	requests  []*chatRequest
}

type chatRequest struct {
	at                        time.Time
	path, channel, ts, thread string
	body                      string
	// gone is closed when the client has closed the connection.
	gone <-chan struct{}
}

type chatAnswer struct {
	status int
	header http.Header
	body   string
}

func slackError(code string) *chatAnswer {
	return &chatAnswer{status: http.StatusOK, body: fmt.Sprintf(`{"ok": false, "error": %q}`, code)}
}

func newFakeChat(t *testing.T, c client.Client, token, workflow string) *fakeChat {
	t.Helper()
	certificate, err := tls.X509KeyPair([]byte(secretValue(t, c, "chat-tls", "tls.crt")), []byte(secretValue(t, c, "chat-tls", "tls.key")))
	require.NoError(t, err)
	f := &fakeChat{certificate: certificate, token: token, workflow: workflow}
	listener, err := net.Listen("tcp", chatAddress)
	require.NoError(t, err)
	f.server = httptest.NewUnstartedServer(f)
	require.NoError(t, f.server.Listener.Close())
	f.server.Listener = listener
	f.server.TLS = &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.untrusted {
			return nil, nil // That of httptest, which the server doesn't trust.
		}
		return &f.certificate, nil
	}}
	f.server.StartTLS()
	t.Cleanup(f.server.Close)
	return f
}

// answerSlack replaces the answers of Slack, or restores them with nil. An
// answer of nil is the usual one.
func (f *fakeChat) answerSlack(answer func(*chatRequest) *chatAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.slack = answer
}

func (f *fakeChat) trust(trusted bool) {
	f.mu.Lock()
	f.untrusted = !trusted
	f.mu.Unlock()
	f.server.CloseClientConnections()
}

// about returns the messages to a channel of Slack, or those with a title.
func (f *fakeChat) about(what string) (found []chatRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if r.channel == what || strings.Contains(r.body, what) {
			found = append(found, *r)
		}
	}
	return found
}

func (f *fakeChat) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	request := &chatRequest{at: time.Now(), path: r.URL.Path, body: string(body), gone: r.Context().Done()}
	answer := f.workflowAnswer
	if r.Host == slackHost {
		answer = f.slackAnswer
	}
	reply := answer(r, request)
	for name, values := range reply.header {
		w.Header()[name] = values
	}
	w.WriteHeader(reply.status)
	_, _ = io.WriteString(w, reply.body)
}

func (f *fakeChat) workflowAnswer(r *http.Request, request *chatRequest) *chatAnswer {
	if "https://"+r.Host+r.URL.String() != f.workflow {
		return &chatAnswer{status: http.StatusUnauthorized}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, request)
	return &chatAnswer{status: http.StatusAccepted}
}

func (f *fakeChat) slackAnswer(r *http.Request, request *chatRequest) *chatAnswer {
	var message struct {
		Channel string `json:"channel"`
		TS      string `json:"ts"`
		Thread  string `json:"thread_ts"`
	}
	switch {
	case r.Header.Get("Authorization") != "Bearer "+f.token:
		return slackError("invalid_auth")
	case r.URL.Path == "/api/auth.test":
	case json.Unmarshal([]byte(request.body), &message) != nil:
		return slackError("invalid_json")
	}
	request.channel, request.ts, request.thread = message.Channel, message.TS, message.Thread

	f.mu.Lock()
	custom, known := f.slack, false
	for _, earlier := range f.requests {
		known = known || request.path == slackUpdate && earlier.path == slackPost && earlier.ts == request.ts
	}
	if request.path == slackPost {
		request.ts = fmt.Sprintf("%d.%06d", request.at.Unix(), len(f.requests))
	}
	f.requests = append(f.requests, request)
	f.mu.Unlock()
	if custom != nil {
		if answer := custom(request); answer != nil {
			return answer
		}
	}
	switch {
	case request.path == slackUpdate && !known:
		return slackError("message_not_found")
	case request.path == slackPost, request.path == slackUpdate:
		return &chatAnswer{status: http.StatusOK, body: fmt.Sprintf(`{"ok": true, "channel": %q, "ts": %q}`, request.channel, request.ts)}
	case request.path == "/api/auth.test":
		return &chatAnswer{status: http.StatusOK, header: http.Header{"X-Oauth-Scopes": {"chat:write"}}, body: `{"ok": true}`}
	}
	return slackError("unknown_method")
}
