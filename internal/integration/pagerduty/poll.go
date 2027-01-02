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
	"maps"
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
	i.mu.Lock()
	i.page = from.Cursor
	// A page that is read again counts again, because nobody knows whether it was saved.
	maps.DeleteFunc(i.unreadable, func(_, page string) bool { return i.page == "" || page == i.page })
	i.mu.Unlock()
	if kind == cursorOpen {
		return i.pollOpen(ctx, offset)
	}
	return i.pollLogs(ctx, from.Since, offset, until)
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

// list reads the page of a list that begins at offset. It returns where the next one
// begins, or 0 after the last one.
func (i *instance) list(ctx context.Context, path string, query url.Values, offset int, into any, count func() (n int, more bool)) (page integration.PollPage, next int, err error) {
	asked := 0
	page.At, _, err = i.pages.Get(ctx, maxOffset-offset, func(size int) (string, error) {
		if err := i.listing.Wait(ctx); err != nil {
			return "", fmt.Errorf("%w: there was no time left to ask it", integration.ErrUnavailable)
		}
		asked = size
		query.Set("limit", strconv.Itoa(size))
		query.Set("offset", strconv.Itoa(offset))
		return path + "?" + query.Encode(), nil
	}, into)
	if errors.Is(err, safehttp.ErrTooLarge) {
		page.Unreadable = 1
		return page, offset + 1, nil
	}
	if err != nil {
		return page, 0, err
	}
	n, more := count()
	switch {
	case !more:
		return page, 0, nil
	case n == 0:
		// It says that there is more, so something is missing here.
		page.CutOff = true
		return page, offset + asked, nil
	}
	return page, offset + n, nil
}

// count counts an incident that can't be read, once in a pass.
func (i *instance) count(page *integration.PollPage, id string) {
	if id != "" {
		i.mu.Lock()
		_, known := i.unreadable[id]
		if !known {
			i.unreadable[id] = i.page
		}
		i.mu.Unlock()
		if known {
			return
		}
	}
	page.Unreadable++
}

// add takes one incident of a page.
func (i *instance) add(page *integration.PollPage, c incident) {
	s, ok := apiSignal(c)
	if !ok {
		i.count(page, c.ID)
		return
	}
	if u, err := url.Parse(s.SourceURL); err == nil && page.Account == "" {
		page.Account = strings.ToLower(u.Host) // Each account has its own.
	}
	page.Signals = append(page.Signals, s)
}

// pollOpen has the newest ones first, so that what is new is there also when the list is cut
// off or changes between two pages.
func (i *instance) pollOpen(ctx context.Context, offset int) (integration.PollPage, error) {
	var answer struct {
		Incidents *[]json.RawMessage `json:"incidents"`
		More      bool               `json:"more"`
	}
	page, next, err := i.list(ctx, "/incidents", url.Values{
		"date_range": {"all"}, "statuses[]": {"triggered", "acknowledged"}, "sort_by": {"created_at:desc"},
	}, offset, &answer, func() (int, bool) { return len(rows(answer.Incidents)), answer.More })
	if err != nil {
		return page, err
	}
	if answer.Incidents == nil && page.Unreadable == 0 {
		return page, hosted.ErrAnswer
	}
	for _, raw := range rows(answer.Incidents) {
		var c incident
		if json.Unmarshal(raw, &c) != nil {
			var ref struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &ref)
			i.count(&page, ref.ID)
			continue
		}
		i.add(&page, c)
	}
	switch {
	case next == 0:
		page.Next = cursorLog + ":0"
	case next >= maxOffset:
		page.Next, page.CutOff = cursorLog+":0", true
	default:
		page.Next = fmt.Sprintf("%s:%d", cursorOpen, next)
	}
	return page, nil
}

func rows(l *[]json.RawMessage) []json.RawMessage {
	if l == nil {
		return nil
	}
	return *l
}

func (i *instance) pollLogs(ctx context.Context, since time.Time, offset int, until string) (integration.PollPage, error) {
	query := url.Values{"since": {since.UTC().Format(time.RFC3339)}, "is_overview": {"true"}, "include[]": {"incidents"}}
	if until != "" {
		query.Set("until", until)
	}
	var answer struct {
		Entries *[]json.RawMessage `json:"log_entries"`
		More    bool               `json:"more"`
	}
	page, next, err := i.list(ctx, "/log_entries", query, offset, &answer, func() (int, bool) { return len(rows(answer.Entries)), answer.More })
	if err != nil {
		return page, err
	}
	if answer.Entries == nil && page.Unreadable == 0 {
		return page, hosted.ErrAnswer
	}
	seen := map[string]bool{}
	var first, last time.Time
	for _, raw := range rows(answer.Entries) {
		var entry struct {
			CreatedAt hosted.Time `json:"created_at"`
			Incident  *incident   `json:"incident"`
		}
		if json.Unmarshal(raw, &entry) != nil {
			var ref struct {
				Incident *struct {
					ID string `json:"id"`
				} `json:"incident"`
			}
			_ = json.Unmarshal(raw, &ref)
			id := ""
			if ref.Incident != nil {
				id = ref.Incident.ID
			}
			i.count(&page, id)
			continue
		}
		if at := entry.CreatedAt.Time; at != nil {
			if last = *at; first.IsZero() {
				first = last
			}
		}
		switch c := entry.Incident; {
		case c == nil: // It isn't about one.
		case c.ID != "" && seen[c.ID]: // All have the incident as it is now.
		case c.ID != "" && c.Status == "":
			seen[c.ID] = true
			page.Changed = append(page.Changed, c.ID)
		default:
			seen[c.ID] = true
			i.add(&page, *c)
		}
	}
	switch {
	case next == 0:
	case next < maxOffset:
		page.Next = fmt.Sprintf("%s:%d", cursorLog, next)
		if until != "" {
			page.Next += "@" + until
		}
	default:
		next, cutOff := before(until, first, last)
		page.Next, page.CutOff = next, page.CutOff || cutOff
	}
	return page, nil
}

// before returns the cursor for what is older than the last entry of a list that PagerDuty
// cuts off, and whether something in between is missing. The second of that entry comes
// again, because there can be more in it. But each list has to begin earlier than the one
// before, or it would never end.
func before(until string, first, last time.Time) (next string, cutOff bool) {
	if last.IsZero() || first.Before(last) {
		return "", true // Nothing says where to go on, or the oldest ones come first.
	}
	to := last.Truncate(time.Second).Add(time.Second)
	if limit, err := time.Parse(time.RFC3339, until); err == nil && !to.Before(limit) {
		to, cutOff = limit.Add(-time.Second), true
	}
	return fmt.Sprintf("%s:0@%s", cursorLog, to.UTC().Format(time.RFC3339)), cutOff
}
