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

package metricstest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

// SourceCase describes a kind of metrics source for RunSource.
type SourceCase struct {
	// New makes a source that reads from this address.
	New func(t *testing.T, url string) metrics.Source
	// Workload is one that the source can be asked for.
	Workload metrics.Workload
	// Empty answers like the backend when it knows nothing.
	Empty http.HandlerFunc
	// Secrets are the credentials that New uses. No error may have them.
	Secrets []string
}

// RunSource checks what has to be the same for every metrics source: that nothing found
// isn't an error, and that an error is never taken for nothing found or not supported,
// because values would be recommended from it.
func RunSource(t *testing.T, c SourceCase) {
	// A source may ask several things at once, and leave some of it when one fails.
	var answer atomic.Pointer[http.HandlerFunc]
	answer.Store(&c.Empty)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*answer.Load())(w, r) }))
	defer server.Close()
	source := c.New(t, server.URL)

	t.Run("nothing found", func(t *testing.T) {
		for name, ask := range reads(source, c.Workload) {
			empty, err := ask(t.Context())
			require.NoError(t, err, name)
			assert.True(t, empty, "%s has to say that there is nothing", name)
		}
	})
	for name, failure := range map[string]http.HandlerFunc{
		"refused": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"broken":  func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"redirect": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "/login")
			w.WriteHeader(http.StatusFound)
		},
		"unreadable": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"cut off": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte("{"))
		},
		"hung up": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		t.Run(name, func(t *testing.T) {
			answer.Store(&failure)
			c.fails(t, source, t.Context())
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		c.fails(t, source, ctx)
	})
	t.Run("unreachable", func(t *testing.T) {
		server.Close()
		c.fails(t, source, t.Context())
	})
}

func (c SourceCase) fails(t *testing.T, source metrics.Source, ctx context.Context) {
	t.Helper()
	asks := reads(source, c.Workload)
	asks["CheckConnection"] = func(ctx context.Context) (bool, error) { return true, source.CheckConnection(ctx) }
	for name, ask := range asks {
		_, err := ask(ctx)
		require.Error(t, err, name)
		require.NotErrorIs(t, err, metrics.ErrNotSupported, name)
		for _, secret := range c.Secrets {
			assert.NotContains(t, err.Error(), secret, name)
		}
	}
}

// reads returns what a source can be asked for. Each tells whether the answer is empty.
func reads(s metrics.Source, w metrics.Workload) map[string]func(context.Context) (empty bool, err error) {
	const namespace, window = "apps", 24 * time.Hour
	return map[string]func(context.Context) (bool, error){
		"GetContainerMetrics": func(ctx context.Context) (bool, error) {
			got, err := s.GetContainerMetrics(ctx, namespace, w, window)
			return len(got) == 0, err
		},
		"GetPeakPodMemory": func(ctx context.Context) (bool, error) {
			got, err := s.GetPeakPodMemory(ctx, namespace, w, window, 95)
			return len(got) == 0, err
		},
		"GetContainerHistory": func(ctx context.Context) (bool, error) {
			got, err := s.GetContainerHistory(ctx, namespace, w, window, time.Hour)
			return len(got) == 0, err
		},
		"GetTimeSeriesMetrics": func(ctx context.Context) (bool, error) {
			got, err := s.GetTimeSeriesMetrics(ctx, namespace, w, "app", "cpu", window)
			return len(got) == 0, err
		},
		"GetUsageSeries": func(ctx context.Context) (bool, error) {
			got, err := s.GetUsageSeries(ctx, namespace, w, "app", "memory", metrics.AggregationMax, window, true)
			return got == nil || len(got.Points)+len(got.PodCount) == 0, err
		},
		"GetScalingSignals": func(ctx context.Context) (bool, error) {
			got, err := s.GetScalingSignals(ctx, namespace, w, window)
			return got == nil || len(got.Containers) == 0, err
		},
		"GetReplicas": func(ctx context.Context) (bool, error) {
			got, err := s.GetReplicas(ctx, namespace, w)
			return got == nil, err
		},
		"GetLargestNodeMemory": func(ctx context.Context) (bool, error) {
			got, err := s.GetLargestNodeMemory(ctx, w.Cluster)
			return got == nil, err
		},
	}
}
