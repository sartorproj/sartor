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

// Package integrationtest has what the tests of all providers share: a fake of their
// service that can fail in every way, and tests for each interface.
package integrationtest

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/safehttp"
)

// leaked is in every answer that reports a failure. No error may quote it.
const leaked = "text-of-the-answer"

// Now is the time of Deps.
var Now = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// Fake is a service on this machine that gets every request of a provider, whatever
// address that has.
type Fake struct {
	server *httptest.Server

	mu       sync.Mutex
	requests []Request
	failure  *failure
}

// Request is what a provider sent.
type Request struct {
	Method string
	// URL is the one that the provider asked for.
	URL    *url.URL
	Header http.Header
	Body   []byte
}

// NewFake starts a fake that answers like service. What it gets is as it would be at the
// real service, also r.Host.
func NewFake(t testing.TB, service http.Handler) *Fake {
	t.Helper()
	f := &Fake{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		failure := f.failure
		f.mu.Unlock()
		if failure == nil || failure.answer == nil {
			service.ServeHTTP(w, r)
			return
		}
		failure.answer(w, r, service)
	}))
	t.Cleanup(f.server.Close)
	return f
}

// RoundTrip implements http.RoundTripper.
func (f *Fake) RoundTrip(r *http.Request) (*http.Response, error) {
	sent := Request{Method: r.Method, URL: r.URL, Header: r.Header.Clone()}
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return nil, err
		}
		sent.Body = body
	}
	f.mu.Lock()
	f.requests = append(f.requests, sent)
	failure := f.failure
	f.mu.Unlock()

	redirected := r.Clone(r.Context())
	redirected.Host = r.URL.Host
	redirected.URL.Scheme, redirected.URL.Host = "http", f.server.Listener.Addr().String()
	redirected.Body = io.NopCloser(bytes.NewReader(sent.Body))
	redirected.ContentLength = int64(len(sent.Body))
	answer, err := f.server.Client().Transport.RoundTrip(redirected)
	if err != nil || failure == nil || failure.change == nil {
		return answer, err
	}
	body, err := io.ReadAll(answer.Body)
	_ = answer.Body.Close()
	if err != nil {
		return nil, err
	}
	body = failure.change(body)
	answer.Body, answer.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	answer.Header.Del("Content-Length")
	return answer, nil
}

// Deps returns what a provider needs to talk to the fake.
func (f *Fake) Deps() integration.Deps {
	return integration.Deps{
		HTTP: safehttp.NewClientVia(f, "sartor/test"), Clock: func() time.Time { return Now }, Log: logr.Discard(),
	}
}

// Requests returns what was sent since the last call.
func (f *Fake) Requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	sent := f.requests
	f.requests = nil
	return sent
}

func (f *Fake) fail(how *failure) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failure = how
}

// failure is a way in which a service can fail.
type failure struct {
	name string
	// code is what the provider has to make of it.
	code integration.Code
	// answer is instead of that of the service, unless it is nil.
	answer func(w http.ResponseWriter, r *http.Request, service http.Handler)
	// change is what becomes of the answer on its way.
	change func([]byte) []byte
}

func status(code int, header ...string) func(http.ResponseWriter, *http.Request, http.Handler) {
	return func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"error": "`+leaked+`", "message": "`+leaked+`", "errors": ["`+leaked+`"]}`)
	}
}

// smaller refuses what has more bytes.
func smaller(limit int) func(http.ResponseWriter, *http.Request, http.Handler) {
	return func(w http.ResponseWriter, r *http.Request, service http.Handler) {
		body, _ := io.ReadAll(r.Body)
		if len(body) > limit {
			status(http.StatusRequestEntityTooLarge)(w, r, service)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		service.ServeHTTP(w, r)
	}
}

const retryAfter = 7 * time.Second

// failures don't include an answer that can't be read, because some services answer with
// nothing that matters.
var failures = []failure{
	{name: "401", code: integration.CodeUnauthorized, answer: status(http.StatusUnauthorized)},
	{name: "403", code: integration.CodeUnauthorized, answer: status(http.StatusForbidden)},
	{name: "404", code: integration.CodeRejected, answer: status(http.StatusNotFound)},
	{name: "429", code: integration.CodeRateLimited, answer: status(http.StatusTooManyRequests, "Retry-After", strconv.Itoa(int(retryAfter.Seconds())))},
	{name: "429 without a time", code: integration.CodeRateLimited, answer: status(http.StatusTooManyRequests)},
	{name: "500", code: integration.CodeUnavailable, answer: status(http.StatusInternalServerError)},
	{name: "503", code: integration.CodeUnavailable, answer: status(http.StatusServiceUnavailable)},
	{name: "redirect", code: integration.CodeRejected, answer: status(http.StatusFound, "Location", "https://elsewhere.example.com/"+leaked)},
	{name: "too large", code: integration.CodeRejected, answer: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		_, _ = io.WriteString(w, `"`+strings.Repeat("x", safehttp.MaxResponse)+`"`)
	}},
	{name: "cut off", code: integration.CodeUnavailable, answer: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, `{"error": "`)
	}},
	{name: "no answer", code: integration.CodeUnavailable, answer: func(http.ResponseWriter, *http.Request, http.Handler) { panic(http.ErrAbortHandler) }},
}

var unreadable = map[string]string{
	"not JSON": "<html>" + leaked + "</html>", "half of it": `{"ok": true, "x`, "empty": "", null: null, "another type": `["` + leaked + `"]`,
}

func answerWith(body string) *failure {
	return &failure{answer: func(w http.ResponseWriter, _ *http.Request, _ http.Handler) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}}
}

// extended adds fields to the answers, as services do without asking.
var extended = &failure{change: extend}

// extend adds a field to every object of a JSON text, and returns others as they are.
func extend(text []byte) []byte {
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.UseNumber()
	var v any
	if decoder.Decode(&v) != nil {
		return text
	}
	var add func(any)
	add = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, name := range slices.Collect(maps.Keys(v)) {
				add(v[name])
			}
			v["zz_new_field"] = map[string]any{"a": []any{1, nil}}
		case []any:
			for _, item := range v {
				add(item)
			}
		}
	}
	add(v)
	out, err := json.Marshal(v)
	if err != nil {
		return text
	}
	return out
}
