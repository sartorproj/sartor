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

package apiv2

import (
	"cmp"
	"time"

	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
)

func agentOf(c clusters.Cluster, serverVersion string) *Agent {
	a := &Agent{
		State: AgentState(c.State(time.Now())), Version: optional(c.Version), KubernetesVersion: optional(c.KubernetesVersion),
		Transport: optional(c.Transport), ConnectedAt: utcOf(c.ConnectedAt), LastSeenAt: utcOf(c.LastSeenAt),
		SnapshotAt: utcOf(c.SnapshotAt), TokenExpiresAt: utcOf(c.TokenExpiresAt), CertificateExpiresAt: utcOf(c.CertificateExpiresAt), Objects: c.Objects,
		Problems: make([]AgentProblem, 0, len(c.Problems)), MissingCollectors: []AgentCollector{},
	}
	if c.RegisteredAt != nil {
		a.Metrics = &AgentMetrics{
			Source: AgentMetricsSource(clusters.MetricsOf(c.Metrics.Source, c.Capabilities)), Configured: string(c.Metrics.Source),
			Label: cmp.Or(c.Metrics.Label, c.Name),
		}
		a.Metrics.CheckedAt, a.Metrics.Error = utcOf(c.Metrics.CheckedAt), optional(c.Metrics.Error)
	}
	minimum, _ := agentlink.TooOld(serverVersion, c.Version)
	a.MinimumVersion = optional(minimum)
	if older, ok := agentlink.Older(c.Version, serverVersion); ok {
		a.UpdateAvailable = &older
	}
	if len(c.Capabilities) > 0 {
		a.Capabilities, a.InPlaceResize = &c.Capabilities, optional(AgentInPlaceResize(clusters.ResizeOf(c.Capabilities)))
	}
	for _, p := range c.Problems {
		a.Problems = append(a.Problems, AgentProblem{
			Code: string(p.Code), Message: p.Message, Count: p.Count, FirstAt: p.FirstAt.UTC(), LastAt: p.LastAt.UTC(),
		})
	}
	for _, k := range c.Collectors {
		// What isn't installed isn't missing.
		if k.State == clusters.CollectorNotInstalled || k.State == clusters.CollectorActive && k.Omitted == 0 {
			continue
		}
		missing := AgentCollector{Group: optional(k.Group), Kind: k.Kind, State: k.State, Message: optional(k.Message)}
		if k.State == clusters.CollectorActive {
			missing.State = "partial"
		}
		if k.Omitted > 0 {
			missing.Omitted = &k.Omitted
		}
		a.MissingCollectors = append(a.MissingCollectors, missing)
	}
	return a
}

// ofNamespaces leaves out what is about the whole cluster, for callers who only see
// namespaces of it.
func (a *Agent) ofNamespaces() {
	a.Objects, a.Problems, a.MissingCollectors = 0, []AgentProblem{}, []AgentCollector{}
	if a.Metrics != nil {
		a.Metrics.Error = nil
	}
}

func utcOf(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	return utc(*t)
}
