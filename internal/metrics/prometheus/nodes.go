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
	"context"
	"fmt"
	"math"
	"time"

	"github.com/prometheus/common/model"
	"k8s.io/apimachinery/pkg/api/resource"
)

// largestNodeMemoryQuery returns the query for the largest allocatable
// memory of any node, scoped to the cluster when a cluster label is set.
func largestNodeMemoryQuery(clusterLabel, cluster string) string {
	scope := ""
	if clusterLabel != "" {
		scope = clusterLabel + "=" + promString(cluster) + ", "
	}
	return fmt.Sprintf(`max(kube_node_status_allocatable{%sresource="memory"})`, scope)
}

// GetLargestNodeMemory returns the largest allocatable memory of any node
// (from kube-state-metrics), or nil when no node series exists.
func (c *Client) GetLargestNodeMemory(ctx context.Context, cluster string) (*resource.Quantity, error) {
	if err := ValidateCluster(c.config.ClusterLabel, cluster); err != nil {
		return nil, err
	}
	result, _, _, err := c.api.Query(ctx, largestNodeMemoryQuery(c.config.ClusterLabel, cluster), time.Now())
	if err != nil {
		return nil, fmt.Errorf("failed to query node allocatable memory: %w", err)
	}
	vector, ok := result.(model.Vector)
	if !ok || len(vector) == 0 {
		return nil, nil
	}
	v := float64(vector[0].Value)
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 1<<60 {
		return nil, nil
	}
	return resource.NewQuantity(int64(v), resource.BinarySI), nil
}
