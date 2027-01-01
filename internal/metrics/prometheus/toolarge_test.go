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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"
	"time"

	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

const memoryAnswer = `{"status":"error","errorType":"execution","error":"query processing would load too many samples into memory in query execution"}`

type partQuery struct {
	quantile string
	window   time.Duration
	at       float64
}

var partRE = regexp.MustCompile(`^\(?quantile_over_time\(([0-9.]+), .*\[(\w+):5m\]\)$`)

// limited answers queries over at most allowed, and refuses the others. value returns the
// usage in a part that ends that long before the first query.
func limited(t *testing.T, allowed time.Duration, status int, refusal string, value func(before time.Duration) float64) (*Client, *[]partQuery) {
	t.Helper()
	var asked []partQuery
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := partRE.FindStringSubmatch(r.FormValue("query"))
		if m == nil {
			writeVector(w)
			return
		}
		window, err := model.ParseDuration(m[2])
		assert.NoError(t, err)
		at, err := strconv.ParseFloat(r.FormValue("time"), 64)
		assert.NoError(t, err)
		q := partQuery{m[1], time.Duration(window), at}
		asked = append(asked, q)
		if q.window > allowed {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, refusal)
			return
		}
		before := time.Duration(asked[0].at-at) * time.Second
		writeVector(w, sample{map[string]string{"container": "app"}, fmt.Sprint(value(before))})
	}))
	t.Cleanup(server.Close)
	c, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)
	return c, &asked
}

func TestClient_ReadsInParts(t *testing.T) {
	const day = 24 * time.Hour
	// The peak is in the oldest part, which must not be left out.
	usage := func(before time.Duration) float64 {
		if before >= 5*day {
			return 3
		}
		return 1
	}
	for name, tt := range map[string]struct {
		status int
		answer string
	}{
		"with a reason":             {http.StatusUnprocessableEntity, memoryAnswer},
		"without a body":            {http.StatusUnprocessableEntity, ""},
		"with a reason as text":     {http.StatusUnprocessableEntity, "query exceeded memory"},
		"another status":            {http.StatusServiceUnavailable, "the query exceeded the maximum amount of memory"},
		"what VictoriaMetrics says": {http.StatusUnprocessableEntity, `{"status":"error","errorType":"422","error":"cannot execute query: not enough memory for processing 1 data points; -search.maxMemoryPerQuery=1"}`},
	} {
		t.Run(name, func(t *testing.T) {
			c, asked := limited(t, 2*day, tt.status, tt.answer, usage)
			got, err := c.GetContainerMetrics(t.Context(), "default", testWorkload, 7*day)
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.True(t, got[0].InParts)
			assert.Equal(t, int64(3000), got[0].P95CPU.MilliValue())
			assert.Equal(t, int64(3), got[0].P99Memory.Value())

			// The first query finds the length, and the others start with it.
			assert.Len(t, *asked, 2+4*4)
			covered := map[string]time.Duration{}
			for i, q := range (*asked)[2:] {
				covered[q.quantile] += q.window
				if i%4 > 0 {
					previous := (*asked)[2+i-1]
					assert.InDelta(t, previous.at-previous.window.Seconds(), q.at, 1, "there is a gap")
				}
				assert.NotContains(t, []string{"0.95", "0.99"}, q.quantile)
			}
		})
	}
}

func TestClient_PeakPodMemoryInParts(t *testing.T) {
	c, _ := limited(t, 6*time.Hour, http.StatusUnprocessableEntity, memoryAnswer, func(before time.Duration) float64 { return before.Hours() + 1 })
	got, err := c.GetPeakPodMemory(t.Context(), "default", testWorkload, 24*time.Hour, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(19), got["app"].Value())
}

func TestClient_NotInParts(t *testing.T) {
	c, asked := limited(t, 7*24*time.Hour, 0, "", func(time.Duration) float64 { return 1 })
	got, err := c.GetContainerMetrics(t.Context(), "default", testWorkload, 7*24*time.Hour)
	require.NoError(t, err)
	assert.False(t, got[0].InParts)
	require.Len(t, *asked, 4)
	assert.Equal(t, "0.95", (*asked)[0].quantile)
}

// TestClient_TooLargeForAnyPart gives up soon, with a reason instead of the answer.
func TestClient_TooLargeForAnyPart(t *testing.T) {
	c, asked := limited(t, 0, http.StatusUnprocessableEntity, memoryAnswer, nil)
	_, err := c.GetContainerMetrics(t.Context(), "default", testWorkload, 7*24*time.Hour)
	var tooLarge *metrics.TooLargeError
	require.ErrorAs(t, err, &tooLarge)
	assert.Equal(t, "failed to query P95 CPU: the query needs more memory than the metrics backend allows", err.Error())
	assert.Contains(t, tooLarge.Cause.Error(), "too many samples")
	assert.Less(t, len(*asked), 8)
}

// TestClient_OtherErrors aren't tried again.
func TestClient_OtherErrors(t *testing.T) {
	c, asked := limited(t, 0, http.StatusUnprocessableEntity,
		`{"status":"error","errorType":"execution","error":"found duplicate series for the match group in max by (container) (container_memory_working_set_bytes{container!=\"\"})"}`, nil)
	_, err := c.GetContainerMetrics(t.Context(), "default", testWorkload, 7*24*time.Hour)
	require.ErrorContains(t, err, "found duplicate series")
	assert.Len(t, *asked, 1)
}

func TestTooLarge(t *testing.T) {
	require.NoError(t, tooLarge(nil))
	for message, want := range map[string]bool{
		"query processing would load too many samples into memory in query execution":                                   true,
		"cannot select more than -search.maxSamplesPerQuery=1000000000 samples":                                         true,
		"the query exceeded the maximum allowed estimated amount of memory consumed by a single query (limit: 1 bytes)": true,
		"the query hit the max number of chunks limit":                                                                  true,
		"exceeded samples limit": true,
		"query exceeded memory":  true,
		`many-to-many matching not allowed in container_memory_working_set_bytes{container="a"} / kube_limits{resource="memory"}`: false,
		"invalid parameter \"query\": unexpected end of input":                                                                    false,
	} {
		err := tooLarge(&promv1.Error{Type: promv1.ErrExec, Msg: message})
		var e *metrics.TooLargeError
		assert.Equal(t, want, errors.As(err, &e), message)
	}
}
