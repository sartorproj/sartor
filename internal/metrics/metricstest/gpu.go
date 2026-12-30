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

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.GPUReader = (*GPUSource)(nil)

// GPUSource is a Source that is also a metrics.GPUReader.
type GPUSource struct {
	Source
	GetGPUClustersFunc func(ctx context.Context) (*metrics.GPUClusters, error)
	GetGPUSnapshotFunc func(ctx context.Context, q metrics.GPUQuery) (*metrics.GPUSnapshot, error)
}

// GetGPUClusters implements metrics.GPUReader.
func (s *GPUSource) GetGPUClusters(ctx context.Context) (*metrics.GPUClusters, error) {
	s.record("GetGPUClusters", "", metrics.Workload{})
	if s.GetGPUClustersFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetGPUClustersFunc(ctx)
}

// GetGPUSnapshot implements metrics.GPUReader.
func (s *GPUSource) GetGPUSnapshot(ctx context.Context, q metrics.GPUQuery) (*metrics.GPUSnapshot, error) {
	s.record("GetGPUSnapshot", "", metrics.Workload{})
	if s.GetGPUSnapshotFunc == nil {
		return nil, metrics.ErrNotSupported
	}
	return s.GetGPUSnapshotFunc(ctx, q)
}
