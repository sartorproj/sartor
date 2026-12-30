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
// Tailoring that targets the workload, so they are the pods it was analyzed with.
// component is needed when the container name doesn't tell which component of the
// workload is meant.
func (s *Service) containerQuery(ctx context.Context, query url.Values, defaultWindow time.Duration) (containerQuery, error) {
	kind, name := query.Get("kind"), queriedWorkload(query)
	if kind == "" || targetkind.Builtin(kind) || name == "" {
		return parseContainerQuery(query, defaultWindow, nil)
	}
	items, err := s.listTailorings(ctx, "")
	if err != nil {
		return containerQuery{}, err
	}
	// analyzed have the container in their last analysis, others don't. unknown
	// says why the pods of a Tailoring are not known.
	var analyzed, others []metrics.Workload
	var unknown error
	for i := range items {
		t := &items[i]
		target := t.TargetIdentity()
		inAnalysis := hasContainer(t.Status.LastAnalysis, query.Get("containerName"))
		if target.Kind != kind || target.Name != name || target.Namespace != query.Get("namespace") || target.Cluster != query.Get("cluster") {
			continue
		}
		if component := query.Get("component"); component != "" && component != target.Component {
			continue
		}
		w, err := s.analyzedPods(t)
		switch {
		case err != nil:
			if unknown == nil || inAnalysis {
				unknown = err
			}
		case inAnalysis:
			analyzed = append(analyzed, w)
		default:
			others = append(others, w)
		}
	}
	if len(analyzed) == 0 {
		analyzed = others
	}
	switch {
	case len(analyzed) > 0:
		if slices.ContainsFunc(analyzed, func(w metrics.Workload) bool { return w != analyzed[0] }) {
			return containerQuery{}, fmt.Errorf("several components of %s %s can have this container: set component", kind, name)
		}
		return parseContainerQuery(query, defaultWindow, &analyzed[0])
	case unknown != nil:
		return containerQuery{}, unknown
	case s.TargetKinds == nil || len(s.TargetKinds.LookupKind(kind)) == 0:
		return containerQuery{}, fmt.Errorf("unsupported workload kind %q: it has no target kind definition, or its preset is turned off", kind)
	}
	which := ""
	if component := query.Get("component"); component != "" {
		which += fmt.Sprintf(" with component %q", component)
	}
	if cluster := query.Get("cluster"); cluster != "" {
		which += fmt.Sprintf(" in cluster %q", cluster)
	}
	return containerQuery{}, fmt.Errorf("the pods of %s %s are not known: no Tailoring targets it%s", kind, name, which)
}

// analyzedPods returns the workload whose pods the analysis of t reads.
func (s *Service) analyzedPods(t *autoscalingv1alpha1.Tailoring) (metrics.Workload, error) {
	if s.TargetKinds != nil {
		if err := (workload.Reader{TargetKinds: s.TargetKinds}).CheckKind(t.TargetIdentity()); err != nil {
			return metrics.Workload{}, err
		}
	}
	w := workload.MetricsOf(t)
	if _, err := metrics.PodNameRegex(w); err != nil {
		cause := "it was not analyzed yet"
		if c := notReadyCause(t.Status.Conditions); c != nil {
			cause = c.Message
		}
		return w, fmt.Errorf("the pods of %s %s are not known to Tailoring %s: %s", w.Kind, w.Name, t.Name, cause)
	}
	return w, nil
}

func hasContainer(a *autoscalingv1alpha1.AnalysisResult, name string) bool {
	return a != nil && slices.ContainsFunc(a.Containers, func(c autoscalingv1alpha1.ContainerRecommendation) bool { return c.Name == name })
}
