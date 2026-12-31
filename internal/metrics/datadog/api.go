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

// Package datadog reads usage metrics and logs from Datadog.
//
// Datadog keeps the points that its Agent sent, but answers a query with one value for
// each interval, which is the average unless the query says otherwise. Every query here
// therefore names its aggregation, and what sizes a workload is always a maximum: see
// series.go.
package datadog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	timeseriesPath = "/api/v2/query/timeseries"
	logsPath       = "/api/v2/logs/events/search"

	// The scopes that the application key needs.
	metricsScope = "timeseries_query"
	logsScope    = "logs_read_data"

	maxRateLimitReset = 24 * time.Hour
)

// Sites are where Datadog runs. An organization is at one of them.
var Sites = []string{
	"datadoghq.com", "us3.datadoghq.com", "us5.datadoghq.com", "datadoghq.eu", "ap1.datadoghq.com", "ap2.datadoghq.com",
	"uk1.datadoghq.com", "ddog-gov.com", "us2.ddog-gov.com",
}

// Keys are the credentials. Both are needed to read anything.
type Keys struct {
	API, Application string
}

// keyRE is what fits into a header. The formats of the keys have changed before.
var keyRE = regexp.MustCompile(`^[!-~]{8,256}$`)

var (
	errSite    = fmt.Errorf("the site must be one of %s", strings.Join(Sites, ", "))
	errKey     = errors.New("the key can't be used: it is empty, too short, or has characters that no key has")
	errPartial = fmt.Errorf("%w: Datadog could only answer a part", integration.ErrUnavailable)
	errAnswer  = fmt.Errorf("%w: the answer can't be read", integration.ErrUnavailable)
)

type api struct {
	http *safehttp.Client
	site string
	keys Keys
}

func newAPI(client *safehttp.Client, site string, keys Keys) (*api, error) {
	switch {
	case !slices.Contains(Sites, site):
		return nil, errSite
	case !keyRE.MatchString(keys.API), !keyRE.MatchString(keys.Application):
		return nil, errKey
	}
	return &api{http: client, site: site, keys: keys}, nil
}

// post sends a query and decodes the answer into out, a pointer to a pointer. scope is
// the right that it needs. Errors never quote the answer.
func post[T any](ctx context.Context, a *api, path, scope string, query any) (*T, error) {
	body, err := json.Marshal(query)
	if err != nil {
		return nil, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api."+a.site+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	r.Header.Set("DD-API-KEY", a.keys.API)
	r.Header.Set("DD-APPLICATION-KEY", a.keys.Application)
	answer, err := a.http.Do(r)
	if err := answered(answer, err, a.site, scope); err != nil {
		return nil, fmt.Errorf("failed to ask Datadog: %w", err)
	}
	var out *T
	if err := json.Unmarshal(answer.Body, &out); err != nil || out == nil {
		return nil, fmt.Errorf("failed to ask Datadog: %w", errAnswer)
	}
	return out, nil
}

func answered(r *safehttp.Response, err error, site, scope string) error {
	err = integration.Answered(r, err)
	var limited *integration.RateLimited
	switch {
	case errors.As(err, &limited) && limited.After == 0:
		return &integration.RateLimited{After: rateLimitReset(r.Header)}
	case errors.Is(err, integration.ErrUnauthorized):
		return fmt.Errorf("%w: the keys must be valid, belong to the site %s, and the application key needs the scope %s", err, site, scope)
	}
	return err
}

// rateLimitReset is how long to wait. Datadog doesn't use the header Retry-After.
func rateLimitReset(h http.Header) time.Duration {
	seconds, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64)
	if err != nil || seconds <= 0 {
		return 0
	}
	return time.Duration(min(seconds, int64(maxRateLimitReset/time.Second))) * time.Second
}
