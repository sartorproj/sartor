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

// Package hosted has what the providers for services on the internet have in common.
package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	// Both services allow at least 960 requests a minute, which others need too.
	perSecond = 5
	atOnce    = 20

	maxWait = 5 * time.Minute
)

// API is that of a service.
type API struct {
	client *safehttp.Client
	base   string
	header http.Header
}

// NewAPI returns the API at this address. The header has the credential.
func NewAPI(client *safehttp.Client, base string, header http.Header) *API {
	if u, err := url.Parse(base); err == nil && client != nil {
		client.Limit(u.Host, perSecond, atOnce)
	}
	return &API{client: client, base: base, header: header}
}

// Get reads the JSON at a path.
func (a *API) Get(ctx context.Context, path string, into any) error {
	_, err := a.GetAt(ctx, path, into)
	return err
}

// GetAt is Get, and returns the time of the service when it answered, or the zero time if
// it doesn't say that.
func (a *API) GetAt(ctx context.Context, path string, into any) (time.Time, error) {
	at, _, err := a.get(ctx, path, into, safehttp.MaxResponse)
	return at, err
}

func (a *API) get(ctx context.Context, path string, into any, limit int) (at time.Time, start []byte, err error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+path, nil)
	if err != nil {
		return time.Time{}, nil, fmt.Errorf("%w: it has no such address", integration.ErrRejected)
	}
	r.Header = a.header.Clone()
	answer, err := a.client.DoUpTo(r, limit)
	if answer != nil {
		at, _ = http.ParseTime(answer.Header.Get("Date"))
	}
	if errors.Is(err, safehttp.ErrTooLarge) {
		if failed := integration.Answered(answer, nil); failed == nil {
			return at, answer.Body, integration.Answered(nil, err)
		}
		err = nil // The page of an error says nothing about the size of what was asked for.
	}
	err = integration.Answered(answer, err)
	var limited *integration.RateLimited
	switch {
	case errors.As(err, &limited) && limited.After == 0:
		return time.Time{}, nil, &integration.RateLimited{After: resetAfter(answer.Header)}
	case err != nil:
		return time.Time{}, nil, err
	}
	if json.Unmarshal(answer.Body, into) != nil {
		return time.Time{}, nil, ErrAnswer // The error of json can quote the answer.
	}
	return at, nil, nil
}

// ErrAnswer is for answers that aren't what the service documents.
var ErrAnswer = fmt.Errorf("%w: its answer can't be read", integration.ErrUnavailable)

// resetAfter reads the header of PagerDuty for how many seconds are left.
func resetAfter(h http.Header) time.Duration {
	seconds, err := strconv.Atoi(h.Get("Ratelimit-Reset"))
	if err != nil || seconds < 0 {
		return 0
	}
	return time.Duration(min(seconds, int(maxWait.Seconds()))) * time.Second
}

// The limits of how often a service is asked for what changed, and how far back. What ended
// longer ago than maxLookback isn't kept.
const (
	minEvery    = 30 * time.Second
	maxEvery    = time.Hour
	minLookback = time.Hour
	maxLookback = 90 * 24 * time.Hour
)

// Polling reads the settings for it. The interval can be 0, which turns it off.
func Polling(env integration.Env, varEvery, varLookback string) (integration.Polling, error) {
	every, err := time.ParseDuration(env.Get(varEvery))
	if err != nil || every != 0 && (every < minEvery || every > maxEvery) {
		return integration.Polling{}, fmt.Errorf("%s must be from 30s to 1h, or 0 to turn polling off", varEvery)
	}
	lookback, err := time.ParseDuration(env.Get(varLookback))
	if err != nil || lookback < minLookback || lookback > maxLookback {
		return integration.Polling{}, fmt.Errorf("%s must be from 1h to 2160h", varLookback)
	}
	return integration.Polling{Every: every, Lookback: lookback}, nil
}

var idRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// CheckID refuses ids that can't be part of an address. Both services only have letters
// and digits in theirs.
func CheckID(id string) error {
	if !idRE.MatchString(id) {
		return fmt.Errorf("%w: it has no such id", integration.ErrRejected)
	}
	return nil
}

// A credential is sent as a header.
var credentialRE = regexp.MustCompile(`^[!-~]{8,}$`)

// CheckCredential returns an error if the value of this variable can't be a credential.
func CheckCredential(variable, value string) error {
	if len(value) > 1024 || !credentialRE.MatchString(value) {
		return fmt.Errorf("%s must be from 8 to 1024 characters without spaces", variable)
	}
	return nil
}

// Time is one that is nil if it is missing or can't be read, because nothing may get
// lost over it.
type Time struct{ *time.Time }

// UnmarshalJSON implements json.Unmarshaler.
func (t *Time) UnmarshalJSON(data []byte) error {
	t.Time = nil
	var s string
	if json.Unmarshal(data, &s) != nil {
		return nil
	}
	if at, err := time.Parse(time.RFC3339, s); err == nil && at.Year() >= 1970 {
		at = at.UTC()
		t.Time = &at
	}
	return nil
}

// First returns the first of the values that isn't empty.
func First(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// Secure returns an address that can be a link, or "".
func Secure(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	u.User = nil
	return u.String()
}

var (
	wordRE     = regexp.MustCompile(`[a-z]+ ?[0-9]*`)
	severities = map[string]integration.Severity{}
	ranks      = map[integration.Severity]int{integration.Critical: 3, integration.Warning: 2, integration.Info: 1}
)

func init() {
	for severity, words := range map[integration.Severity]string{
		integration.Critical: "critical fatal emergency urgent page error high highest major sev0 sev1 p0 p1",
		integration.Warning:  "warning warn medium moderate minor sev2 sev3 p2 p3",
		integration.Info:     "info information informational notice low lowest none trivial sev4 sev5 p4 p5",
	} {
		for word := range strings.FieldsSeq(words) {
			severities[word] = severity
		}
	}
}

// SeverityOf reads the name of a severity or a priority, which everybody can choose. The
// highest one in it counts, such as in "SEV-1 (Major)".
func SeverityOf(name string) integration.Severity {
	name = strings.Join(strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}), " ")
	found := integration.UnknownSeverity
	for _, word := range wordRE.FindAllString(name, -1) {
		letters, _, _ := strings.Cut(word, " ")
		for _, w := range []string{strings.ReplaceAll(word, " ", ""), letters} {
			if s, ok := severities[w]; ok && ranks[s] > ranks[found] {
				found = s
			}
		}
	}
	return found
}
