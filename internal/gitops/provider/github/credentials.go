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

package github

import (
	"errors"
	"slices"
	"sync"

	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/redact"
)

// maxCredentials is how many credentials are remembered: those of a GitHub App
// change every hour, and an answer can only be about recent ones.
const maxCredentials = 8

// credentials are the tokens a provider authenticates with. Errors end up in
// conditions, logs and answers of the API, so they must not contain them.
type credentials struct {
	mu     sync.Mutex
	values []string
}

func (c *credentials) add(value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if value == "" || slices.Contains(c.values, value) {
		return
	}
	c.values = append(c.values, value)
	if extra := len(c.values) - maxCredentials; extra > 0 {
		c.values = slices.Delete(c.values, 0, extra)
	}
}

// removeFrom returns message without the credentials.
func (c *credentials) removeFrom(message string) string {
	c.mu.Lock()
	values := slices.Clone(c.values)
	c.mu.Unlock()
	return redact.Tokens(message, values...)
}

// clean removes the credentials from *err. Every exported method of Provider
// that returns an error defers it.
func (c *credentials) clean(err *error) { *err = c.cleaned(*err) }

// cleaned returns err itself when it contains no credentials.
func (c *credentials) cleaned(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	clean := c.removeFrom(text)
	if clean == text {
		return err
	}
	out := &cleanedError{text: clean, original: err}
	var limited *provider.RateLimitError
	if errors.As(err, &limited) {
		out.limited = &provider.RateLimitError{ResetAt: limited.ResetAt, Err: errors.New(c.removeFrom(limited.Err.Error()))}
	}
	return out
}

// cleanedError is an error with another text. errors.Is works as with the
// original, but the original itself is out of reach because of its text.
type cleanedError struct {
	text     string
	original error
	limited  *provider.RateLimitError
}

func (e *cleanedError) Error() string { return e.text }

// HTTPStatus is for provider.Status.
func (e *cleanedError) HTTPStatus() int { return provider.Status(e.original) }

func (e *cleanedError) Is(target error) bool { return errors.Is(e.original, target) }

func (e *cleanedError) As(target any) bool {
	limited, ok := target.(**provider.RateLimitError)
	if !ok || e.limited == nil {
		return false
	}
	*limited = e.limited
	return true
}
