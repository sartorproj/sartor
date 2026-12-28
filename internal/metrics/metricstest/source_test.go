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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
)

func TestSource(t *testing.T) {
	ctx := context.Background()
	w := metrics.Workload{Kind: metrics.KindDeployment, Name: "example-api"}
	replicas := int32(3)
	s := &Source{GetReplicasFunc: func(context.Context, string, metrics.Workload) (*int32, error) { return &replicas, nil }}

	require.NoError(t, s.CheckConnection(ctx))
	got, err := s.GetReplicas(ctx, "apps", w)
	require.NoError(t, err)
	assert.Equal(t, int32(3), *got)

	for _, call := range []func() error{
		func() error { _, err := s.GetContainerMetrics(ctx, "apps", w, time.Hour); return err },
		func() error { _, err := s.GetPeakPodMemory(ctx, "apps", w, time.Hour, 95); return err },
		func() error { _, err := s.GetContainerHistory(ctx, "apps", w, time.Hour, time.Minute); return err },
		func() error { _, err := s.GetTimeSeriesMetrics(ctx, "apps", w, "app", "cpu", time.Hour); return err },
		func() error {
			_, err := s.GetUsageSeries(ctx, "apps", w, "app", "cpu", "max", time.Hour, false)
			return err
		},
		func() error { _, err := s.GetScalingSignals(ctx, "apps", w, time.Hour); return err },
		func() error { _, err := s.GetWindowSignals(ctx, "apps", w, time.Hour, 0); return err },
		func() error { _, err := s.GetWorkloadState(ctx, "apps", w); return err },
		func() error { _, err := s.GetLargestNodeMemory(ctx, "example"); return err },
	} {
		assert.ErrorIs(t, call(), metrics.ErrNotSupported)
	}

	calls := s.Calls()
	require.Len(t, calls, 11)
	assert.Equal(t, Call{Method: "GetReplicas", Namespace: "apps", Workload: w}, calls[1])
	assert.Equal(t, Call{Method: "GetLargestNodeMemory", Workload: metrics.Workload{Cluster: "example"}}, calls[10])
}
