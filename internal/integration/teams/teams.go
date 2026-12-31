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

// Package teams posts messages to Microsoft Teams, through a workflow that a person made
// there.
package teams

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/messages/compose"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	urlVariable = "SARTOR_TEAMS_WEBHOOK_URL"

	// maxBytes leaves room for what the workflow adds. Teams refuses more than about 28 KB,
	// and nobody would notice, because the workflow has already accepted the message then.
	maxBytes = 24 << 10
	// every keeps to what a workflow can post: 25 cards in 5 minutes.
	every = 12 * time.Second
)

// Provider is Microsoft Teams.
var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "teams", Name: "Microsoft Teams", Kinds: []integration.Kind{integration.Messaging},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/messages.md#microsoft-teams",
		Settings: []integration.Setting{
			{Variable: urlVariable, Secret: true, Required: true, Help: "The URL of a workflow that posts to a channel when a webhook request is received. Who has it can post there"},
		},
		Rights: []string{"A workflow that anyone can trigger"},
	},
	New: newClient,
}

type client struct {
	http *safehttp.Client
	url  string
}

func newClient(env integration.Env, deps integration.Deps) (integration.Instance, error) {
	raw := env.Get(urlVariable)
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.Contains(raw, "#") || len(raw) > safehttp.MaxURL:
		return nil, errors.New(urlVariable + " isn't the URL of a workflow, which starts with https://")
	case strings.HasSuffix(strings.ToLower(u.Hostname()), ".webhook.office.com"):
		return nil, errors.New(urlVariable + " is the URL of a connector. Microsoft has turned those off, so make a workflow instead")
	}
	return &client{http: deps.HTTP, url: raw}, nil
}

// CanCheck is false: the only thing that a workflow can be asked for is to post something.
func (c *client) CanCheck() bool { return false }

func (c *client) Check(context.Context) error {
	return fmt.Errorf("%w: only a message shows whether the workflow works", integration.ErrNotSupported)
}

func (c *client) Limits() integration.MessageLimits {
	return integration.MessageLimits{Bytes: maxBytes, Every: every}
}

func (c *client) ValidateDestination(d integration.Destination) error {
	if d.Channel != "" {
		return errors.New("a channel can't be chosen here, because the workflow in " + urlVariable + " always posts to the same one")
	}
	return nil
}

func (c *client) Post(ctx context.Context, to integration.Destination, m integration.Message) (integration.Ref, error) {
	if err := c.ValidateDestination(to); err != nil {
		return "", fmt.Errorf("%w: %w", integration.ErrRejected, err)
	}
	body, err := compose.Fit(m, maxBytes, render)
	if err != nil {
		return "", err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("%w: the request can't be made", integration.ErrRejected)
	}
	r.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(r)
	if err := integration.Answered(response, err); err != nil {
		if response != nil {
			err = explain(response.Status, err)
		}
		return "", err
	}
	return "", nil
}

func explain(status int, err error) error {
	hint := ""
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		hint = "Copy the URL of the workflow again, and let anyone trigger it"
	case http.StatusBadRequest:
		hint = "The workflow may be turned off"
	case http.StatusNotFound, http.StatusGone:
		hint = "The workflow may have been deleted"
	default:
		return err
	}
	return fmt.Errorf("%w. %s", err, hint)
}

// Update isn't possible, because a workflow doesn't tell which message it posted.
func (c *client) Update(context.Context, integration.Ref, integration.Message) error {
	return integration.ErrNotSupported
}
