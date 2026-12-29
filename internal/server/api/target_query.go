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

package api

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/workload"
)

// containerQuery is parseContainerQuery, but also takes kinds with a target
// kind definition. Which pods belong to those is only known from the status of a
// Tailoring that targets the workload. component is needed when the container
// name doesn't tell which component of the workload is meant.
func (h *Handler) containerQuery(ctx context.Context, query url.Values, defaultWindow time.Duration) (containerQuery, error) {
	kind, name := query.Get("kind"), query.Get("name")
	if kind == "" || targetkind.Builtin(kind) || name == "" {
		return parseContainerQuery(query, defaultWindow, nil)
	}
	items, err := h.listTailorings(ctx, "")
	if err != nil {
		return containerQuery{}, err
	}
	var found *metrics.Workload
	for i := range items {
		t := &items[i]
		target := t.TargetIdentity()
		if t.Status.PodSource == nil || target.Kind != kind || target.Name != name || target.Namespace != query.Get("namespace") ||
			target.Cluster != query.Get("cluster") {
			continue
		}
		if component := query.Get("component"); component != "" && component != target.Component ||
			component == "" && !hasContainer(t.Status.LastAnalysis, query.Get("containerName")) {
			continue
		}
		w := workload.MetricsOf(t)
		if found != nil && *found != w {
			return containerQuery{}, fmt.Errorf("several components of %s %s have this container: set component", kind, name)
		}
		found = &w
	}
	if found == nil {
		return containerQuery{}, fmt.Errorf("unsupported workload kind %q: no analyzed Tailoring targets this container of %s, so its pods are not known", kind, name)
	}
	return parseContainerQuery(query, defaultWindow, found)
}

func hasContainer(a *autoscalingv1alpha1.AnalysisResult, name string) bool {
	return a != nil && slices.ContainsFunc(a.Containers, func(c autoscalingv1alpha1.ContainerRecommendation) bool { return c.Name == name })
}
