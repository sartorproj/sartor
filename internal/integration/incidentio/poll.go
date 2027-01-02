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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/hosted"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	// incident.io allows 60 lists of incidents a minute for everybody who has a key. This
	// leaves others a third of them.
	listEvery  = 2 * time.Second
	listAtOnce = 10

	// maxPage is less than what incident.io allows, because an answer has everything about
	// each incident, and answers have a limit here.
	maxPage = 100
)

// Polling implements integration.Poller.
func (i *instance) Polling() integration.Polling { return i.polling }

// Poll implements integration.Poller. incident.io documents its filters for incidents only
// with whole days, so that is what it gets: everything since the beginning of that day, in
// UTC, comes again each time.
func (i *instance) Poll(ctx context.Context, from integration.PollFrom) (integration.PollPage, error) {
	if i.api == nil {
		return integration.PollPage{}, integration.ErrNotSupported
	}
	query := url.Values{"updated_at[gte]": {from.Since.UTC().Format(time.DateOnly)}}
	if from.Cursor != "" {
		if err := hosted.CheckID(from.Cursor); err != nil {
			return integration.PollPage{}, err
		}
		query.Set("after", from.Cursor)
	}
	page, empty, err := i.list(ctx, query)
	if err != nil {
		return page, err
	}
	if page.Account, err = i.accountOf(ctx); err != nil {
		return page, err
	}
	if empty && from.Cursor != "" {
		// Nobody says what incident.io answers when the one before this page is gone, and this
		// can be it.
		err = i.stillThere(ctx, from.Cursor)
	}
	return page, err
}

// accountOf asks only once which account the key is for, because that never changes. It can
// also be that nobody knows, because the incidents matter more.
func (i *instance) accountOf(ctx context.Context) (string, error) {
	if known := i.account.Load(); known != nil {
		return *known, nil
	}
	var answer struct {
		Identity struct {
			URL string `json:"dashboard_url"`
		} `json:"identity"`
	}
	var limited *integration.RateLimited
	switch err := i.api.Get(ctx, "/v1/identity", &answer); {
	case errors.As(err, &limited):
		return "", err
	case err != nil:
		return "", nil
	}
	i.account.Store(&answer.Identity.URL)
	return answer.Identity.URL, nil
}

func (i *instance) stillThere(ctx context.Context, id string) error {
	var answer struct{}
	err := i.api.Get(ctx, "/v2/incidents/"+id, &answer)
	if errors.Is(err, integration.ErrGone) {
		return fmt.Errorf("%w: the incident before the next page is gone", integration.ErrRejected)
	}
	if errors.Is(err, safehttp.ErrTooLarge) {
		return nil // It is there. Sartor only can't read all of it.
	}
	return err
}

func (i *instance) list(ctx context.Context, query url.Values) (page integration.PollPage, empty bool, err error) {
	var answer struct {
		Incidents *[]json.RawMessage `json:"incidents"`
		Meta      struct {
			After string `json:"after"`
		} `json:"pagination_meta"`
	}
	at, start, err := i.pages.Get(ctx, maxPage, func(size int) (string, error) {
		if err := i.listing.Wait(ctx); err != nil {
			return "", fmt.Errorf("%w: there was no time left to ask it", integration.ErrUnavailable)
		}
		query.Set("page_size", strconv.Itoa(size))
		return "/v2/incidents?" + query.Encode(), nil
	}, &answer)
	if id := firstID(start); errors.Is(err, safehttp.ErrTooLarge) && hosted.CheckID(id) == nil {
		return integration.PollPage{At: at, Next: id, Unreadable: 1}, false, nil
	}
	if err != nil {
		return page, false, err
	}
	if answer.Incidents == nil {
		return page, false, hosted.ErrAnswer
	}
	page.At, page.Next = at, answer.Meta.After
	for _, raw := range *answer.Incidents {
		var c incident
		if json.Unmarshal(raw, &c) != nil || c.ID == "" {
			page.Unreadable++
			continue
		}
		s := incidentSignal(c, time.Time{})
		switch {
		case s.At.IsZero():
			page.Unreadable++
		case !practice(c.Mode):
			page.Signals = append(page.Signals, s)
		}
	}
	return page, len(*answer.Incidents) == 0 && page.Next == "", nil
}

// firstID returns the id of the first incident in the beginning of a list, or "".
func firstID(start []byte) string {
	d := json.NewDecoder(bytes.NewReader(start))
	into := func(name string) bool {
		if t, err := d.Token(); err != nil || t != json.Delim('{') {
			return false
		}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return false
			}
			if key == name {
				return true
			}
			var other json.RawMessage
			if d.Decode(&other) != nil {
				return false
			}
		}
		return false
	}
	if !into("incidents") {
		return ""
	}
	if t, err := d.Token(); err != nil || t != json.Delim('[') {
		return ""
	}
	var id string
	if !into("id") || d.Decode(&id) != nil {
		return ""
	}
	return id
}
