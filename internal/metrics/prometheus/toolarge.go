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

package prometheus

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	"github.com/sartorproj/sartor/internal/metrics"
)

// queryAPI returns a metrics.TooLargeError for a query that is over a limit of the backend.
type queryAPI struct{ promv1.API }

// Query implements promv1.API.
func (a queryAPI) Query(ctx context.Context, query string, at time.Time, opts ...promv1.Option) (model.Value, promv1.Warnings, promv1.Infos, error) {
	v, warnings, infos, err := a.API.Query(ctx, query, at, opts...)
	return v, warnings, infos, tooLarge(err)
}

// QueryRange implements promv1.API.
func (a queryAPI) QueryRange(ctx context.Context, query string, r promv1.Range, opts ...promv1.Option) (model.Value, promv1.Warnings, promv1.Infos, error) {
	v, warnings, infos, err := a.API.QueryRange(ctx, query, r, opts...)
	return v, warnings, infos, tooLarge(err)
}

// overLimit matches what Prometheus, VictoriaMetrics, Thanos and Mimir say about a query
// that needs too much memory or too many samples. They can quote the query, in which
// "memory" is only a part of the names of metrics, and limits are in other braces.
var overLimit = regexp.MustCompile(`(?i)too many samples|(not enough|out of|exceed(ed|s)?) memory|-search\.max(memory|samples|unique|points)` +
	`|\b(memory|samples|series|chunks|bytes)\b[^{}]{0,120}\b(limit|exceed(ed|s)?)\b|\b(limit|exceed(ed|s)?)\b[^{}]{0,120}\b(memory|samples|series|chunks|bytes)\b`)

// unexplained is the message of the client library for an answer without one.
const unexplained = "client error: 422"

func tooLarge(err error) error {
	var e *promv1.Error
	if !errors.As(err, &e) || e.Type == promv1.ErrTimeout || e.Type == promv1.ErrCanceled {
		return err
	}
	if overLimit.MatchString(e.Msg) || overLimit.MatchString(e.Detail) {
		return &metrics.TooLargeError{Cause: err}
	}
	if e.Msg == unexplained && strings.TrimSpace(e.Detail) == "" {
		return &metrics.TooLargeError{Cause: err, Unexplained: true}
	}
	return err
}

// offStep returns a time that is not on a step of 5 minutes, so that no step is at the edge
// of two parts of a window. Prometheus 2 counts such a step for both of them, and Prometheus
// 3 only for the older one.
func offStep(at time.Time) time.Time {
	at = at.Truncate(time.Second)
	if at.Equal(at.Truncate(5 * time.Minute)) {
		return at.Add(time.Second)
	}
	return at
}
