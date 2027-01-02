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

package pagerduty

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/hosted"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	// PagerDuty allows 960 requests a minute per key. Stay well below that.
	listEvery  = 200 * time.Millisecond
	listAtOnce = 10

	// maxPage is PagerDuty's maximum classic pagination limit, and maxOffset is the
	// documented upper bound on offset + limit.
	maxPage   = 100
	maxOffset = 10000

	cursorOpen = "open"
	cursorLog  = "log"
)

// Polling implements integration.Poller.
func (i *instance) Polling() integration.Polling { return i.polling }

// Poll implements integration.Poller. PagerDuty's /incidents filters only by creation time,
// so a poll reads open incidents first (cursor "" or "open:<offset>") and then recent
// overview log entries with embedded incidents (cursor "log:<offset>" or
// "log:<offset>@<until>") to catch state changes, merges, and priority updates on older
// incidents as well as new ones.
func (i *instance) Poll(ctx context.Context, from integration.PollFrom) (integration.PollPage, error) {
	if i.api == nil {
		return integration.PollPage{}, integration.ErrNotSupported
	}
	kind, offset, until, err := parseCursor(from.Cursor)
	if err != nil {
		return integration.PollPage{}, err
	}
	for {
		size := int(i.pageSize.Load())
		var page integration.PollPage
		if kind == cursorOpen {
			page, err = i.pollOpen(ctx, offset, size)
		} else {
			page, err = i.pollLogs(ctx, from.Since, offset, size, until)
		}
		if !errors.Is(err, safehttp.ErrTooLarge) || size == 1 {
			return page, err
		}
		i.pageSize.CompareAndSwap(int32(size), max(1, int32(size/2)))
	}
}

func parseCursor(cursor string) (kind string, offset int, until string, err error) {
	if cursor == "" {
		return cursorOpen, 0, "", nil
	}
	kind, rest, ok := strings.Cut(cursor, ":")
	if !ok || (kind != cursorOpen && kind != cursorLog) {
		return "", 0, "", fmt.Errorf("%w: unknown cursor", integration.ErrRejected)
	}
	num, until, hasUntil := strings.Cut(rest, "@")
	offset, err = strconv.Atoi(num)
	if err != nil || offset < 0 || offset >= maxOffset {
		return "", 0, "", fmt.Errorf("%w: invalid cursor offset", integration.ErrRejected)
	}
	if hasUntil {
		if _, err := time.Parse(time.RFC3339, until); err != nil {
			return "", 0, "", fmt.Errorf("%w: invalid cursor time", integration.ErrRejected)
		}
	}
	return kind, offset, until, nil
}

func (i *instance) pollOpen(ctx context.Context, offset, size int) (page integration.PollPage, err error) {
	if err := i.listing.Wait(ctx); err != nil {
		return page, fmt.Errorf("%w: there was no time left to ask it", integration.ErrUnavailable)
	}
	size = min(size, maxOffset-offset)
	query := url.Values{
		"date_range": {"all"},
		"statuses[]": {"triggered", "acknowledged"},
		"sort_by":    {"created_at:asc"},
		"limit":      {strconv.Itoa(size)},
		"offset":     {strconv.Itoa(offset)},
	}
	var answer struct {
		Incidents *[]json.RawMessage `json:"incidents"`
		More      bool               `json:"more"`
	}
	if page.At, err = i.api.GetAt(ctx, "/incidents?"+query.Encode(), &answer); err != nil {
		return page, err
	}
	if answer.Incidents == nil {
		return page, hosted.ErrAnswer
	}
	for _, raw := range *answer.Incidents {
		var c incident
		if json.Unmarshal(raw, &c) != nil {
			page.Unreadable++
			continue
		}
		s, ok := apiSignal(c)
		if !ok {
			page.Unreadable++
			continue
		}
		page.Signals = append(page.Signals, s)
	}
	if page.Unreadable > 0 && page.Unreadable == len(*answer.Incidents) {
		return page, hosted.ErrAnswer
	}
	nextOffset := offset + len(*answer.Incidents)
	if answer.More && len(*answer.Incidents) > 0 && nextOffset < maxOffset {
		page.Next = fmt.Sprintf("open:%d", nextOffset)
	} else {
		page.Next = "log:0"
	}
	return page, nil
}

func (i *instance) pollLogs(ctx context.Context, since time.Time, offset, size int, until string) (page integration.PollPage, err error) {
	if err := i.listing.Wait(ctx); err != nil {
		return page, fmt.Errorf("%w: there was no time left to ask it", integration.ErrUnavailable)
	}
	size = min(size, maxOffset-offset)
	query := url.Values{
		"since":       {since.UTC().Format(time.RFC3339)},
		"is_overview": {"true"},
		"include[]":   {"incidents"},
		"limit":       {strconv.Itoa(size)},
		"offset":      {strconv.Itoa(offset)},
	}
	if until != "" {
		query.Set("until", until)
	}
	var answer struct {
		Entries *[]json.RawMessage `json:"log_entries"`
		More    bool               `json:"more"`
	}
	if page.At, err = i.api.GetAt(ctx, "/log_entries?"+query.Encode(), &answer); err != nil {
		return page, err
	}
	if answer.Entries == nil {
		return page, hosted.ErrAnswer
	}
	seen := map[string]int{}
	var oldest time.Time
	for _, raw := range *answer.Entries {
		var entry struct {
			CreatedAt hosted.Time `json:"created_at"`
			Incident  *incident   `json:"incident"`
		}
		if json.Unmarshal(raw, &entry) != nil {
			page.Unreadable++
			continue
		}
		if entry.CreatedAt.Time != nil && (oldest.IsZero() || entry.CreatedAt.Before(oldest)) {
			oldest = *entry.CreatedAt.Time
		}
		if entry.Incident == nil || entry.Incident.Status == "" {
			if entry.Incident != nil {
				page.Unreadable++
			}
			continue
		}
		s, ok := apiSignal(*entry.Incident)
		if !ok {
			page.Unreadable++
			continue
		}
		if idx, exists := seen[s.Fingerprint]; exists {
			if s.At.After(page.Signals[idx].At) {
				page.Signals[idx] = s
			}
			continue
		}
		seen[s.Fingerprint] = len(page.Signals)
		page.Signals = append(page.Signals, s)
	}
	if !answer.More || len(*answer.Entries) == 0 {
		return page, nil
	}
	nextOffset := offset + len(*answer.Entries)
	if nextOffset < maxOffset {
		page.Next = fmt.Sprintf("log:%d", nextOffset)
		if until != "" {
			page.Next += "@" + until
		}
		return page, nil
	}
	if !oldest.IsZero() {
		nextUntil := oldest.Add(time.Second).UTC().Format(time.RFC3339)
		if nextUntil != until {
			page.Next = "log:0@" + nextUntil
		}
	}
	return page, nil
}
