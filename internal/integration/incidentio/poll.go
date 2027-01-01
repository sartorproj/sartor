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
	for {
		size := i.pageSize.Load()
		query.Set("page_size", strconv.Itoa(int(size)))
		page, err := i.list(ctx, "/v2/incidents?"+query.Encode())
		if !errors.Is(err, safehttp.ErrTooLarge) || size == 1 {
			return page, err
		}
		i.pageSize.CompareAndSwap(size, max(1, size/2))
	}
}

func (i *instance) list(ctx context.Context, path string) (page integration.PollPage, err error) {
	if err := i.listing.Wait(ctx); err != nil {
		return page, fmt.Errorf("%w: there was no time left to ask it", integration.ErrUnavailable)
	}
	var answer struct {
		Incidents *[]json.RawMessage `json:"incidents"`
		Meta      struct {
			After string `json:"after"`
		} `json:"pagination_meta"`
	}
	if page.At, err = i.api.GetAt(ctx, path, &answer); err != nil {
		return page, err
	}
	if answer.Incidents == nil {
		return page, hosted.ErrAnswer
	}
	page.Next = answer.Meta.After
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
	if page.Unreadable > 0 && page.Unreadable == len(*answer.Incidents) {
		return page, hosted.ErrAnswer
	}
	return page, nil
}
