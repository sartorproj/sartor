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

package clickhouse

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

func loadSamples(n naming) []sample {
	first := n.usage("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "app", 0.2, 100*mib, 3*time.Hour)
	sidecar := n.usage("apps", "example-api", "example-api-5d4f8c7b9-bcdfg", "proxy", 0.1, 100*mib, 3*time.Hour)
	second := n.usage("apps", "example-api", "example-api-5d4f8c7b9-hjklm", "app", 0.6, 300*mib, 40*time.Minute)
	return slices.Concat(first, sidecar, second)
}

func TestCPULoad(t *testing.T) {
	forEachPreset(t, func(t *testing.T, n naming, database string) {
		insert(t, database, loadSamples(n))
		c := newTestClient(t, Config{Database: database, Preset: n.preset})
		for container, want := range map[string][2]float64{"": {0.3, 0.9}, "app": {0.2, 0.8}, "proxy": {0.1, 0.1}, "absent": {}} {
			points, err := c.GetCPULoad(t.Context(), "apps", exampleAPI, container, testNow.Add(-2*time.Hour), testNow)
			require.NoError(t, err)
			if container == "absent" {
				assert.Empty(t, points)
				continue
			}
			require.Len(t, points, 24)
			assert.Equal(t, testNow.Truncate(metrics.LoadStep).Unix(), points[23].Timestamp)
			assert.InDelta(t, want[0], points[0].Value, 1e-6)
			assert.InDelta(t, want[1], points[23].Value, 1e-6)
		}
	})
}

func TestCPULoadMatchesPromQL(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		if os.Getenv("SARTOR_REQUIRE_PROMTOOL") != "" {
			t.Fatal(err)
		}
		t.Skip("promtool is not in PATH")
	}
	database := newDatabase(t, schemaOf(PresetPrometheusNames))
	samples := loadSamples(namings[slices.IndexFunc(namings, func(n naming) bool { return n.preset == PresetPrometheusNames })])
	insert(t, database, samples)
	get := func(s metrics.LoadReader, end time.Time) []metrics.TimeSeriesPoint {
		points, err := s.GetCPULoad(t.Context(), "apps", exampleAPI, "", end.Add(-2*time.Hour), end)
		require.NoError(t, err)
		require.Len(t, points, 24)
		return points
	}
	fromProm := get(promRangeClient(t, promtool, samples, time.Hour), time.Now())
	fromClickHouse := get(newTestClient(t, Config{Database: database, Preset: PresetPrometheusNames}), testNow)
	for i := range fromProm {
		// promtool gets the samples 20 seconds too early, which matters in the step in
		// which the second pod starts.
		assert.InDelta(t, fromProm[i].Value, fromClickHouse[i].Value, 0.6*20/300+1e-6, "step %d", i)
	}
}

type oldAgent struct{ versions map[string]int32 }

func (o oldAgent) RunQuery(context.Context, Query) (int, []byte, error) {
	body, err := json.Marshal(o.versions)
	return 200, body, err
}

// An agent that can't add up the load yet can still do everything else.
func TestOldAgentWithoutCPULoad(t *testing.T) {
	versions := remoteVersions()
	delete(versions, queryCPULoad)
	c := NewRemoteClient(oldAgent{versions})
	require.NoError(t, c.checkVersions(t.Context()))
	delete(versions, queryUsageSeries)
	assert.ErrorContains(t, c.checkVersions(t.Context()), queryUsageSeries)
}
