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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetCPULoad(t *testing.T) {
	var ranges []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "query_range") {
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
			return
		}
		ranges = append(ranges, r.Form.Get("query"))
		assert.Equal(t, "300", r.Form.Get("step"))
		assert.Equal(t, "300", r.Form.Get("start"))
		assert.Equal(t, "3600", r.Form.Get("end"))
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[300,"1.5"],[600,"NaN"],[900,"2"]]}]}}`))
	}))
	defer server.Close()
	c, err := NewClient(Config{URL: server.URL})
	require.NoError(t, err)
	web := Workload{Kind: "Deployment", Name: "web"}
	at := func(seconds int64) time.Time { return time.Unix(seconds, 0) }

	points, err := c.GetCPULoad(t.Context(), "apps", web, "", at(10), at(3700))
	require.NoError(t, err)
	assert.Equal(t, []TimeSeriesPoint{{Timestamp: 300, Value: 1.5}, {Timestamp: 900, Value: 2}}, points)
	_, err = c.GetCPULoad(t.Context(), "apps", web, "app", at(10), at(3700))
	require.NoError(t, err)
	require.Len(t, ranges, 2)
	assert.Contains(t, ranges[0], `container!="POD"`)
	assert.Contains(t, ranges[1], `container="app"`)

	for _, end := range []int64{10, 299} {
		_, err = c.GetCPULoad(t.Context(), "apps", web, "", at(0), at(end))
		assert.Error(t, err)
	}
	_, err = c.GetCPULoad(t.Context(), "apps", web, `a"}`, at(0), at(3600))
	assert.Error(t, err)
}
