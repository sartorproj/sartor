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

package gitlab

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/gitops/provider"
)

const (
	requestTimeout = 30 * time.Second
	// maxResponseSize is far above what a manifest or a page of merge
	// requests needs.
	maxResponseSize = 20 << 20
	// maxMessageSize bounds what an error repeats of GitLab's answer.
	maxMessageSize = 500
	// defaultRateLimitWait applies when GitLab does not say how long to wait.
	defaultRateLimitWait = time.Minute
	maxRedirects         = 3
)

// retryDelay is the pause before a read is tried again.
var retryDelay = 500 * time.Millisecond

// client sends requests to one GitLab.
type client struct {
	base  *url.URL
	token string
	http  *http.Client
}

func newClient(base *url.URL, token string, transport http.RoundTripper) *client {
	return &client{base: base, token: token, http: &http.Client{
		Transport: transport, Timeout: requestTimeout, CheckRedirect: checkRedirect,
	}}
}

// redirectError reports a redirect that was not followed.
type redirectError struct{ from, to *url.URL }

func (e *redirectError) Error() string {
	return fmt.Sprintf("GitLab at %s://%s redirects to %s://%s, which is not followed because the token would be sent there; "+
		"check gitProvider.baseURL", e.from.Scheme, e.from.Host, e.to.Scheme, e.to.Host)
}

// checkRedirect follows redirects of reads on the same host, which GitLab
// sends for a renamed project. net/http turns other methods into a GET, which
// would look like a success.
func checkRedirect(req *http.Request, via []*http.Request) error {
	first := via[0]
	if req.URL.Scheme != first.URL.Scheme || req.URL.Host != first.URL.Host {
		return &redirectError{from: first.URL, to: req.URL}
	}
	if first.Method != http.MethodGet {
		return fmt.Errorf("GitLab redirects a %s request, which is not followed; check gitProvider.baseURL", first.Method)
	}
	if len(via) > maxRedirects {
		return errors.New("GitLab redirects too often; check gitProvider.baseURL")
	}
	return nil
}

// statusError is an answer of GitLab with a status other than 2xx.
type statusError struct {
	status int
	// message is GitLab's own explanation; can be empty.
	message string
}

func (e *statusError) Error() string {
	return withDetail(fmt.Sprintf("GitLab answered with status %d", e.status), e.message)
}

// HTTPStatus is for provider.Unavailable.
func (e *statusError) HTTPStatus() int { return e.status }

func withDetail(text, detail string) string {
	if detail == "" {
		return text
	}
	return text + ": " + detail
}

// get reads path, relative to the API root and escaped, into out.
func (c *client) get(ctx context.Context, path string, query url.Values, out any) error {
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	err := c.send(ctx, http.MethodGet, path, nil, out)
	var failed *statusError
	if !errors.As(err, &failed) || !isTemporary(failed.status) {
		return err
	}
	select {
	case <-ctx.Done():
		return err
	case <-time.After(retryDelay):
	}
	return c.send(ctx, http.MethodGet, path, nil, out)
}

// isTemporary reports whether a proxy in front of GitLab gave up on it.
func isTemporary(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// send sends one request with in as its JSON body, if any. Errors wrap a
// *statusError, a *provider.RateLimitError or provider.ErrNotFound where they
// apply, and never contain the token.
func (c *client) send(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+apiPath+path, body)
	if err != nil {
		return err
	}
	// Unlike with PRIVATE-TOKEN, net/http drops this header when a redirect
	// leads to another host.
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "sartor")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return transportError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return fmt.Errorf("GitLab's answer was cut off: %w", err)
	}
	if len(data) > maxResponseSize {
		return fmt.Errorf("GitLab's answer is larger than %d MiB", maxResponseSize>>20)
	}
	if resp.StatusCode/100 != 2 {
		// GitLab does not repeat the token, but a proxy in front of it might.
		return answerError(resp, bytes.ReplaceAll(data, []byte(c.token), []byte("REDACTED")))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("GitLab's answer is not the expected JSON (content type %q); check gitProvider.baseURL and "+
			"whether a proxy or login page answers instead of GitLab", resp.Header.Get("Content-Type"))
	}
	return nil
}

// transportError explains why there was no answer.
func transportError(err error) error {
	var redirected *redirectError
	if errors.As(err, &redirected) {
		return redirected
	}
	var (
		unknownCA x509.UnknownAuthorityError
		wrongHost x509.HostnameError
	)
	switch {
	case errors.As(err, &unknownCA):
		return fmt.Errorf("the certificate of GitLab is not signed by a trusted authority: put the certificate of its authority "+
			"in the key %s of the Git provider's Secret: %w", secretKeyCA, err)
	case errors.As(err, &wrongHost):
		return fmt.Errorf("the certificate of GitLab is for another host; check gitProvider.baseURL: %w", err)
	}
	return fmt.Errorf("GitLab cannot be reached: %w", err)
}

// answerError explains an answer that is not a success.
func answerError(resp *http.Response, data []byte) error {
	answer := parseMessage(data)
	failed := &statusError{status: resp.StatusCode, message: answer.text}
	explained := func(text string, wrapped ...error) error {
		return &explainedError{text: withDetail(text, answer.text), errs: append(wrapped, failed)}
	}

	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return &provider.RateLimitError{ResetAt: rateLimitReset(resp.Header, time.Now()), Err: failed}
	case resp.StatusCode == http.StatusUnauthorized:
		return explained("the GitLab token is invalid, expired or revoked")
	case resp.StatusCode == http.StatusForbidden && answer.code == "insufficient_scope":
		return explained("the GitLab token does not have the api scope")
	case resp.StatusCode == http.StatusForbidden:
		return explained("the GitLab token may not do this; it needs at least the Developer role in the project")
	case resp.StatusCode == http.StatusNotFound:
		return explained("GitLab does not find it", provider.ErrNotFound)
	case resp.StatusCode == http.StatusMethodNotAllowed:
		return explained("the GitLab project was renamed or moved; update spec.writeBack.repository")
	case resp.StatusCode >= http.StatusInternalServerError:
		return explained(fmt.Sprintf("GitLab is not available (status %d)", resp.StatusCode))
	}
	return failed
}

// explainedError has its own text and wraps the errors it explains.
type explainedError struct {
	text string
	errs []error
}

func (e *explainedError) Error() string { return e.text }

func (e *explainedError) Unwrap() []error { return e.errs }

type message struct {
	// code is the OAuth error code, such as "insufficient_scope".
	code string
	text string
}

// parseMessage reads the explanation in an error answer. It is empty for
// anything but JSON, such as the error page of a proxy.
func parseMessage(data []byte) message {
	var body struct {
		// Message is a string, a list, or an object with a list per field.
		Message     json.RawMessage `json:"message"`
		Error       json.RawMessage `json:"error"`
		Description string          `json:"error_description"`
	}
	if json.Unmarshal(data, &body) != nil {
		return message{}
	}
	out := message{code: rawText(body.Error)}
	out.text = cmp.Or(rawText(body.Message), body.Description, out.code)
	if r := []rune(out.text); len(r) > maxMessageSize {
		out.text = string(r[:maxMessageSize]) + "..."
	}
	return out
}

func rawText(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// rateLimitReset returns when GitLab accepts requests again.
func rateLimitReset(h http.Header, now time.Time) time.Time {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(h.Get("Retry-After")), 10, 32); err == nil && seconds >= 0 {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if unix, err := strconv.ParseInt(strings.TrimSpace(h.Get("RateLimit-Reset")), 10, 64); err == nil && unix > now.Unix() {
		return time.Unix(unix, 0)
	}
	return now.Add(defaultRateLimitWait)
}
