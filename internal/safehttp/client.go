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

package safehttp

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// MaxResponse is the largest answer that is read, after decompression.
	MaxResponse = 1 << 20
	// maxRetryAfter is for servers that ask for more than makes sense.
	maxRetryAfter = 24 * time.Hour
)

// ErrTooLarge is the error of an answer that is larger than MaxResponse.
var ErrTooLarge = errors.New("the answer is too large")

// Error is what went wrong with a request that got no usable answer. Its text never
// has parts of the URL, of a header or of an answer, so it can be shown. Only
// ErrAddress and ErrTooLarge can be found in it.
type Error struct {
	text  string
	cause error
}

func (e *Error) Error() string { return e.text }

func (e *Error) Unwrap() error { return e.cause }

// Response is an answer that was read completely.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	// RetryAfter is how long the server asks to wait, or 0.
	RetryAfter time.Duration
}

// Client sends requests to the services that are integrated. It connects only to
// addresses that are permitted, follows no redirects, uses no proxy, and reads no more
// than MaxResponse. It is safe for concurrent use.
type Client struct {
	networks  Networks
	userAgent string
	clients   map[string]*http.Client

	mu     sync.Mutex
	limits map[string]*rate.Limiter
}

// NewClient returns a client for these networks. A nil resolver is that of the system.
func NewClient(networks Networks, resolver *net.Resolver, userAgent string) *Client {
	c := &Client{networks: networks, userAgent: userAgent, clients: map[string]*http.Client{}, limits: map[string]*rate.Limiter{}}
	for _, scheme := range []string{schemeHTTP, schemeHTTPS} {
		transport := networks.transport(scheme, resolver)
		transport.MaxIdleConnsPerHost, transport.IdleConnTimeout = 4, 30*time.Second
		c.clients[scheme] = newClient(transport)
	}
	return c
}

// NewClientVia returns a client that sends everything through transport instead of to
// the address in the URL. Nothing checks addresses then, so it is only for tests.
func NewClientVia(transport http.RoundTripper, userAgent string) *Client {
	client := &http.Client{Timeout: Timeout, Transport: transport, CheckRedirect: noRedirect}
	return &Client{
		userAgent: userAgent, clients: map[string]*http.Client{schemeHTTP: client, schemeHTTPS: client}, limits: map[string]*rate.Limiter{},
	}
}

// Limit makes requests to the host wait, so that there are never more than this. The
// host is as in the URL, with its port if it has one.
func (c *Client) Limit(host string, perSecond float64, burst int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limits[strings.ToLower(host)] = rate.NewLimiter(rate.Limit(perSecond), burst)
}

func (c *Client) limiter(host string) *rate.Limiter {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.limits[strings.ToLower(host)]
}

// Do sends r and reads the answer, whatever its status is. Every error is an *Error.
func (c *Client) Do(r *http.Request) (*Response, error) {
	answer, err := c.DoUpTo(r, MaxResponse)
	if err != nil {
		return nil, err
	}
	return answer, nil
}

// DoUpTo is Do for an answer that can have up to limit bytes. With ErrTooLarge it also
// returns the beginning of the answer.
func (c *Client) DoUpTo(r *http.Request, limit int) (*Response, error) {
	if _, err := c.networks.ParseURL(r.URL.String()); err != nil {
		return nil, &Error{text: "The URL can't be used: " + err.Error(), cause: known(err)}
	}
	if limit := c.limiter(r.URL.Host); limit != nil {
		if err := limit.Wait(r.Context()); err != nil {
			return nil, &Error{text: "There was no time left to wait for the rate limit"}
		}
	}
	if r.Header.Get("User-Agent") == "" {
		r = r.Clone(r.Context())
		r.Header.Set("User-Agent", c.userAgent)
	}
	answer, err := c.clients[r.URL.Scheme].Do(r)
	if err != nil {
		return nil, &Error{text: Describe(err), cause: known(err)}
	}
	defer func() { _ = answer.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(answer.Body, int64(limit)+1))
	if err != nil {
		return nil, &Error{text: Describe(err)}
	}
	response := &Response{
		Status: answer.StatusCode, Header: answer.Header, Body: body,
		RetryAfter: RetryAfter(answer.Header, time.Now()),
	}
	if len(body) > limit {
		response.Body = body[:limit]
		return response, &Error{text: fmt.Sprintf("The answer is larger than %d MiB", limit>>20), cause: ErrTooLarge}
	}
	return response, nil
}

func known(err error) error {
	if errors.Is(err, ErrAddress) {
		return ErrAddress
	}
	return nil
}

// RetryAfter returns how long the header Retry-After asks to wait, or 0 without a
// usable one. It can have seconds or a date.
func RetryAfter(h http.Header, now time.Time) time.Duration {
	text := strings.TrimSpace(h.Get("Retry-After"))
	if seconds, err := strconv.ParseFloat(text, 64); err == nil {
		if !(seconds > 0) {
			return 0
		}
		if seconds > maxRetryAfter.Seconds() {
			return maxRetryAfter
		}
		return time.Duration(seconds * float64(time.Second))
	}
	at, err := http.ParseTime(text)
	if err != nil {
		return 0
	}
	return min(max(at.Sub(now), 0), maxRetryAfter)
}
