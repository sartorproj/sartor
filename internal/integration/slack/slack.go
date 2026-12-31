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

// Package slack posts messages with an app in a Slack workspace.
package slack

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	api = "https://slack.com/api/"

	tokenVariable   = "SARTOR_SLACK_BOT_TOKEN"
	channelVariable = "SARTOR_SLACK_CHANNEL"
	right           = "chat:write"

	// maxBytes is for the whole request. Slack only documents limits for each part, but
	// refuses messages whose blocks are too long together.
	maxBytes = 12_000
	// maxFallback is below the length from which Slack splits a text, which is 4000.
	maxFallback = 3000
)

// Provider is Slack.
var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "slack", Name: "Slack", Kinds: []integration.Kind{integration.Messaging},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/messages.md#slack",
		Settings: []integration.Setting{
			{Variable: tokenVariable, Secret: true, Required: true, Help: "The bot token of the Slack app, which starts with xoxb-"},
			{Variable: channelVariable, Help: "The id of the channel for messages that don't name one, such as C0123456789. The app has to be a member of it"},
		},
		Rights: []string{right},
	},
	New: newClient,
}

var (
	tokenRE   = regexp.MustCompile(`^xoxb-[A-Za-z0-9-]+$`)
	channelRE = regexp.MustCompile(`^[CGD][A-Z0-9]{1,30}$`)
	refRE     = regexp.MustCompile(`^([CGD][A-Z0-9]{1,30})/([0-9]{1,20}\.[0-9]{1,20})$`)
)

type client struct {
	http           *safehttp.Client
	token, channel string
}

func newClient(env integration.Env, deps integration.Deps) (integration.Instance, error) {
	c := &client{http: deps.HTTP, token: env.Get(tokenVariable), channel: env.Get(channelVariable)}
	if !tokenRE.MatchString(c.token) {
		return nil, errors.New(tokenVariable + " isn't a bot token, which starts with xoxb-")
	}
	if c.channel != "" && !channelRE.MatchString(c.channel) {
		return nil, errors.New(channelVariable + " isn't the id of a channel, such as C0123456789. Slack shows it in the details of the channel")
	}
	return c, nil
}

type answer struct {
	OK      *bool  `json:"ok"`
	Error   string `json:"error"`
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

func (c *client) call(ctx context.Context, method string, body []byte) (a answer, header http.Header, err error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, api+method, bytes.NewReader(body))
	if err != nil {
		return a, nil, fmt.Errorf("%w: the request can't be made", integration.ErrRejected)
	}
	r.Header.Set("Authorization", "Bearer "+c.token)
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	response, err := c.http.Do(r)
	if err := integration.Answered(response, err); err != nil {
		return a, nil, err
	}
	if json.Unmarshal(response.Body, &a) != nil || a.OK == nil {
		return a, nil, fmt.Errorf("%w: the answer of Slack can't be read", integration.ErrUnavailable)
	}
	if !*a.OK {
		return a, nil, problem(a.Error, response.RetryAfter)
	}
	return a, response.Header, nil
}

// reasons say what people can do about an error of Slack. Those without a text are named
// as they are. Slack answers with the status 200 to all of them.
var (
	unauthorized = map[string]string{
		"missing_scope":          "the app lacks the right " + right,
		"not_allowed_token_type": tokenVariable + " isn't a bot token",
		"account_inactive":       "the app was removed from the workspace",
		"invalid_auth":           "", "not_authed": "", "token_expired": "", "token_revoked": "", "access_denied": "", "accesslimited": "",
		"app_access_restricted": "", "ekm_access_denied": "", "enterprise_is_restricted": "",
		"team_access_not_granted": "", "two_factor_setup_required": "", "team_not_found": "",
	}
	rejected = map[string]string{
		"not_in_channel":          "the app isn't a member of the channel. Invite it there",
		"no_permission":           "the app can't write there. Invite it to the channel",
		"channel_not_found":       "there is no such channel, or the app isn't a member of it",
		"is_archived":             "the channel is archived",
		"message_not_found":       "the message was deleted",
		"cannot_reply_to_message": "", "cant_update_message": "", "edit_window_closed": "", "invalid_arguments": "", "invalid_blocks": "",
		"invalid_blocks_format": "", "is_inactive": "", "messages_tab_disabled": "", "msg_blocks_too_long": "", "msg_too_long": "", "no_text": "",
		"posting_to_channel_denied": "", "restricted_action": "", "restricted_action_non_threadable_channel": "",
		"restricted_action_read_only_channel": "", "restricted_action_thread_locked": "", "restricted_action_thread_only_channel": "",
	}
	limited     = []string{"ratelimited", "rate_limited", "message_limit_exceeded"}
	unavailable = []string{"fatal_error", "internal_error", "org_login_required", "request_timeout", "service_unavailable"}
)

// problem only quotes codes that it knows.
func problem(code string, after time.Duration) error {
	if slices.Contains(limited, code) {
		return &integration.RateLimited{After: after}
	}
	for err, reasons := range map[error]map[string]string{integration.ErrUnauthorized: unauthorized, integration.ErrRejected: rejected} {
		if reason, ok := reasons[code]; ok {
			return fmt.Errorf("%w: %s", err, cmp.Or(reason, "Slack says "+code))
		}
	}
	if slices.Contains(unavailable, code) {
		return fmt.Errorf("%w: Slack says %s", integration.ErrUnavailable, code)
	}
	return fmt.Errorf("%w: Slack answered with an error that Sartor doesn't know", integration.ErrUnavailable)
}

func (c *client) Check(ctx context.Context) error {
	_, header, err := c.call(ctx, "auth.test", nil)
	if err != nil {
		return err
	}
	if scopes := header.Get("X-OAuth-Scopes"); scopes != "" {
		has := strings.FieldsFunc(scopes, func(r rune) bool { return r == ',' || r == ' ' })
		if !slices.Contains(has, right) {
			return problem("missing_scope", 0)
		}
	}
	return nil
}

func (c *client) Limits() integration.MessageLimits {
	return integration.MessageLimits{Bytes: maxBytes, Every: time.Second, CanUpdate: true, CanThread: true}
}

func (c *client) ValidateDestination(d integration.Destination) error {
	switch {
	case d.Channel == "" && c.channel == "":
		return errors.New("a channel is needed, because " + channelVariable + " isn't set")
	case d.Channel != "" && !channelRE.MatchString(d.Channel):
		return errors.New("that isn't the id of a channel, such as C0123456789")
	}
	return nil
}

func (c *client) Post(ctx context.Context, to integration.Destination, m integration.Message) (integration.Ref, error) {
	if err := c.ValidateDestination(to); err != nil {
		return "", fmt.Errorf("%w: %w", integration.ErrRejected, err)
	}
	target := request{Channel: cmp.Or(to.Channel, c.channel)}
	if m.Thread != "" {
		parent := refRE.FindStringSubmatch(string(m.Thread))
		if parent == nil {
			return "", fmt.Errorf("%w: there is no such thread", integration.ErrRejected)
		}
		// A thread is only in the channel of its message.
		if parent[1] == target.Channel {
			target.Thread = parent[2]
		}
	}
	body, err := render(target, m)
	if err != nil {
		return "", err
	}
	a, _, err := c.call(ctx, "chat.postMessage", body)
	if err != nil {
		return "", err
	}
	ref := a.Channel + "/" + a.TS
	if !refRE.MatchString(ref) {
		return "", fmt.Errorf("%w: the answer of Slack doesn't name the message", integration.ErrUnavailable)
	}
	return integration.Ref(ref), nil
}

func (c *client) Update(ctx context.Context, ref integration.Ref, m integration.Message) error {
	message := refRE.FindStringSubmatch(string(ref))
	if message == nil {
		return fmt.Errorf("%w: there is no such message", integration.ErrRejected)
	}
	body, err := render(request{Channel: message[1], TS: message[2]}, m)
	if err != nil {
		return err
	}
	_, _, err = c.call(ctx, "chat.update", body)
	return err
}
