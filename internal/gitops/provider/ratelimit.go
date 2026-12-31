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

package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/google/go-github/v93/github"
)

// RateLimitError reports that the provider refuses requests for now.
type RateLimitError struct {
	// ResetAt is when requests are accepted again; zero when the provider did not say.
	ResetAt time.Time
	// Err is the provider's own error.
	Err error
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("rate limit reached: %v", e.Err)
}

// Unwrap returns the provider's own error.
func (e *RateLimitError) Unwrap() error { return e.Err }

// Unavailable tells whether err means that the provider can't be reached or has a
// problem of its own, so that trying again later can help.
func Unavailable(err error) bool {
	var network net.Error
	if errors.As(err, &network) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return Status(err) >= http.StatusInternalServerError
}

// Status returns the HTTP status that err is about, or 0 without an answer.
func Status(err error) int {
	var answer *github.ErrorResponse
	if errors.As(err, &answer) && answer.Response != nil {
		return answer.Response.StatusCode
	}
	var other interface{ HTTPStatus() int }
	if errors.As(err, &other) {
		return other.HTTPStatus()
	}
	return 0
}

// RateLimited tells whether err only means that the provider wants fewer requests.
func RateLimited(err error) bool {
	var (
		limited   *RateLimitError
		primary   *github.RateLimitError
		secondary *github.AbuseRateLimitError
	)
	return errors.As(err, &limited) || errors.As(err, &primary) || errors.As(err, &secondary) || Status(err) == http.StatusTooManyRequests
}
