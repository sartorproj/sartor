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
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_Do(t *testing.T) {
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	_, _ = z.Write(make([]byte, MaxResponse+1))
	require.NoError(t, z.Close())
	require.Less(t, compressed.Len(), 10<<10)

	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(r.UserAgent()))
	})
	mux.HandleFunc("/exact", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, MaxResponse)) })
	mux.HandleFunc("/large", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, MaxResponse+1)) })
	mux.HandleFunc("/bomb", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	})
	mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ok", http.StatusFound) })
	mux.HandleFunc("/cut", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("hunter2"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := NewClient(Networks{Allowed: networks(t, "127.0.0.0/8")}, nil, "sartor/test")
	do := func(c *Client, address string) (*Response, error) {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
		require.NoError(t, err)
		return c.Do(r)
	}

	got, err := do(client, server.URL+"/ok")
	require.NoError(t, err)
	assert.Equal(t, http.StatusTooManyRequests, got.Status)
	assert.Equal(t, 7*time.Second, got.RetryAfter)
	assert.Equal(t, "sartor/test", string(got.Body))
	got, err = do(client, server.URL+"/exact")
	require.NoError(t, err)
	assert.Len(t, got.Body, MaxResponse)
	got, err = do(client, server.URL+"/away")
	require.NoError(t, err)
	assert.Equal(t, http.StatusFound, got.Status, "it isn't followed")

	for _, path := range []string{"/large", "/bomb"} {
		_, err = do(client, server.URL+path)
		require.ErrorIs(t, err, ErrTooLarge, path)
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/exact", nil)
	require.NoError(t, err)
	got, err = client.DoUpTo(r, 10)
	require.ErrorIs(t, err, ErrTooLarge)
	assert.Len(t, got.Body, 10, "the beginning")
	_, err = do(client, server.URL+"/cut?token=hunter2")
	var problem *Error
	require.ErrorAs(t, err, &problem)
	assert.NotContains(t, err.Error(), "hunter2")

	_, err = do(NewClient(Networks{}, nil, ""), strings.Replace(server.URL, "http:", "https:", 1)+"/hunter2")
	require.ErrorIs(t, err, ErrAddress)
	assert.NotContains(t, err.Error(), "hunter2")
	_, err = do(NewClient(Networks{}, nil, ""), server.URL)
	require.ErrorContains(t, err, "https://")
}

func TestClient_Limit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	client := NewClient(Networks{Allowed: networks(t, "127.0.0.0/8")}, nil, "")
	client.Limit(strings.TrimPrefix(server.URL, "http://"), 0.001, 1)
	send := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		require.NoError(t, err)
		_, err = client.Do(r)
		return err
	}
	require.NoError(t, send())
	require.ErrorContains(t, send(), "rate limit")
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for text, want := range map[string]time.Duration{
		"": 0, "30": 30 * time.Second, " 1.5 ": 1500 * time.Millisecond, "-1": 0, "0": 0, "soon": 0, "NaN": 0,
		"1e300": maxRetryAfter, "Inf": maxRetryAfter,
		"Fri, 02 Jan 2026 03:05:05 GMT": time.Minute, "Fri, 02 Jan 2026 03:00:00 GMT": 0, "Sat, 02 Jan 2027 03:00:00 GMT": maxRetryAfter,
	} {
		assert.Equal(t, want, RetryAfter(http.Header{"Retry-After": {text}}, now), text)
	}
}

func TestError_KeepsNothingElse(t *testing.T) {
	assert.NoError(t, known(errors.New("secret")))
}

func TestNewClientVia(t *testing.T) {
	asked := []string{}
	c := NewClientVia(roundTrip(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.String()+" "+r.Header.Get("User-Agent"))
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://other.example.com"}}, Body: http.NoBody}, nil
	}), "sartor/test")
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.com/x", nil)
	require.NoError(t, err)
	answer, err := c.Do(r)
	require.NoError(t, err)
	assert.Equal(t, http.StatusFound, answer.Status)
	assert.Equal(t, []string{"https://api.example.com/x sartor/test"}, asked, "it doesn't follow redirects")
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
