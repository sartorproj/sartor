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
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.PodRequestReader = (*Client)(nil)

const (
	srcSidecars = "sidecars"
	aggCount    = "count"
)

// GetPodRequests implements metrics.PodRequestReader with series of
// kube-state-metrics. Versions without the restart_policy label on
// kube_pod_init_container_info report no native sidecars.
func (c *Client) GetPodRequests(ctx context.Context, namespace string, w Workload) (*metrics.PodRequests, error) {
	sel, err := c.newSelector(ctx, namespace, w)
	if err != nil {
		return nil, err
	}
	vector, err := c.instantVector(ctx, podRequestsQuery(sel), time.Now())
	if err != nil {
		return nil, fmt.Errorf("failed to query the requests of the pods: %w", err)
	}
	out := &metrics.PodRequests{CPU: map[string]metrics.PodRequest{}, Memory: map[string]metrics.PodRequest{}}
	for _, s := range vector {
		v, ok := signalValue(float64(s.Value))
		if !ok || v > maxBoundValue {
			continue
		}
		source, container := string(s.Metric[sourceLabel]), string(s.Metric["container"])
		if source == srcPods {
			out.Pods = int(v)
			continue
		}
		if container == "" {
			continue
		}
		byContainer, quantity := out.CPU, *resource.NewMilliQuantity(int64(math.Round(v*1000)), resource.DecimalSI)
		if string(s.Metric["resource"]) == ResourceTypeMemory {
			byContainer, quantity = out.Memory, *resource.NewQuantity(int64(math.Round(v)), resource.BinarySI)
		}
		r := byContainer[container]
		switch string(s.Metric[aggLabel]) {
		case aggMin:
			r.Min = quantity
		case aggMax:
			r.Max = quantity
		case aggCount:
			r.Pods = int(v)
		}
		byContainer[container] = r
		out.Sidecars = out.Sidecars || source == srcSidecars
	}
	return out, nil
}

func podRequestsQuery(sel podSelector) string {
	scope, active := sel.scopeMatchers(), sel.activePods()
	parts := make([]string, 0, 7)
	parts = append(parts, tag(fmt.Sprintf(`count(%s)`, active), sourceLabel, srcPods))
	for _, q := range []struct{ source, expr string }{
		{srcRequests, fmt.Sprintf(`max by (namespace, pod, container, resource) (kube_pod_container_resource_requests{%s, resource=~"cpu|memory"})`, scope)},
		{srcSidecars, fmt.Sprintf(`max by (namespace, pod, container, resource) (kube_pod_init_container_resource_requests{%s, resource=~"cpu|memory"}) `+
			`* on (namespace, pod, container) group_left() max by (namespace, pod, container) (kube_pod_init_container_info{%s, restart_policy="Always"})`, scope, scope)},
	} {
		for _, agg := range []string{aggMin, aggMax, aggCount} {
			parts = append(parts, tag(tag(fmt.Sprintf(`%s by (container, resource) ((%s) * on (namespace, pod) group_left() (%s))`, agg, q.expr, active),
				sourceLabel, q.source), aggLabel, agg))
		}
	}
	return strings.Join(parts, " or ")
}
