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

package integration

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/safehttp"
)

// Providers wrap one of these. Their texts are shown to people, so they never quote a
// URL, a credential or an answer.
var (
	// ErrNotSupported means that the provider can't do or tell this at all. Whoever
	// asked shows it as unknown, and never as zero or healthy.
	ErrNotSupported = metrics.ErrNotSupported
	// ErrUnauthorized means that the credential is refused or lacks a right. It isn't
	// tried again before somebody changes that.
	ErrUnauthorized = errors.New("the credential was refused")
	// ErrUnavailable means that there was no answer, or that the service has a problem.
	// Trying it again later can help.
	ErrUnavailable = errors.New("the service is not available")
	// ErrRejected means that the service doesn't accept this request. Trying the same
	// again won't help, but others can work.
	ErrRejected = errors.New("the service refused the request")
	// ErrGone is the ErrRejected for something that the service doesn't have, or not any
	// more. A redirect or an answer that is too large doesn't mean that.
	ErrGone = fmt.Errorf("%w: it was not found", ErrRejected)
)

// RateLimited means that the service wants fewer requests.
type RateLimited struct {
	// After is how long to wait, or 0 if the service doesn't say.
	After time.Duration
}

func (e *RateLimited) Error() string {
	if e.After <= 0 {
		return "the service wants fewer requests"
	}
	return fmt.Sprintf("the service wants fewer requests, and to wait for %s", e.After.Round(time.Second))
}

// Code is the short name of an error in the database and in the API.
type Code string

// The codes.
const (
	CodeNotSupported Code = "notSupported"
	CodeUnauthorized Code = "unauthorized"
	CodeRateLimited  Code = "rateLimited"
	CodeUnavailable  Code = "unavailable"
	CodeRejected     Code = "rejected"
)

// CodeOf returns the code of an error of a provider, or "" for nil. One that it doesn't
// know is CodeUnavailable, which is tried again.
func CodeOf(err error) Code {
	var limited *RateLimited
	switch {
	case err == nil:
		return ""
	case errors.As(err, &limited):
		return CodeRateLimited
	case errors.Is(err, ErrNotSupported):
		return CodeNotSupported
	case errors.Is(err, ErrUnauthorized):
		return CodeUnauthorized
	case errors.Is(err, ErrRejected):
		return CodeRejected
	}
	return CodeUnavailable
}

// Answered returns the error for what safehttp.Client.Do returned, or nil if the status
// is from 200 to 299. Services that say more in their answers need more than this.
func Answered(r *safehttp.Response, err error) error {
	switch {
	case errors.Is(err, safehttp.ErrAddress), errors.Is(err, safehttp.ErrTooLarge):
		return fmt.Errorf("%w: %w", ErrRejected, err)
	case err != nil:
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	case r.Status >= 200 && r.Status < 300:
		return nil
	case r.Status == http.StatusUnauthorized, r.Status == http.StatusForbidden:
		return fmt.Errorf("%w with the status %d", ErrUnauthorized, r.Status)
	case r.Status == http.StatusNotFound, r.Status == http.StatusGone:
		return fmt.Errorf("%w (status %d)", ErrGone, r.Status)
	case r.Status == http.StatusTooManyRequests:
		return &RateLimited{After: r.RetryAfter}
	case r.Status >= 500, r.Status == http.StatusRequestTimeout:
		return fmt.Errorf("%w: it answered with the status %d", ErrUnavailable, r.Status)
	}
	return fmt.Errorf("%w with the status %d", ErrRejected, r.Status)
}
