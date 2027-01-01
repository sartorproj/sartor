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

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// Handler answers the requests of MCP. What it answers comes from the Service, which
// the API v2 shares.
type Handler struct {
	service *service.Service
	audit   *audit.Log
	// fleet has the Tailorings of all clusters. It is nil without server mode.
	fleet *fleet.Fleet
	// watched has the alerts and the changes in clusters.
	watched *watched
}

// NewHandler creates a Handler that reads the cluster of c.
func NewHandler(c client.Client) *Handler {
	return &Handler{service: service.New(service.Options{Store: store.Kubernetes{Client: c}, Cluster: c})}
}

// Service returns what the handler gets its answers from. The API v2 shares it,
// with its caches and limits.
func (h *Handler) Service() *service.Service { return h.service }

// SetFleet takes the Tailorings from where f keeps them, unless it is nil. Call it
// before MCPHandler.
func (h *Handler) SetFleet(f *fleet.Fleet) {
	if f != nil {
		h.service.Store, h.fleet = f.OwnStore(), f
	}
}

// SetControllerNamespace sets the namespace Sartor runs in. Without it, a
// ClickHouse metrics source with a secretRef is refused.
func (h *Handler) SetControllerNamespace(namespace string) {
	h.service.ControllerNamespace = namespace
}

// SetTargetKinds sets the kinds that a scan covers besides Deployment,
// StatefulSet and DaemonSet. Call it before StartDiscovery.
func (h *Handler) SetTargetKinds(kinds *targetkind.Registry) {
	h.service.TargetKinds = kinds
}

// SetAudit sets where it is recorded what the handler changes. Without it that
// isn't recorded.
func (h *Handler) SetAudit(log *audit.Log) { h.audit = log }

// StartDiscovery starts the scans of the cluster. Call it after
// SetControllerNamespace and before the handler serves requests.
func (h *Handler) StartDiscovery(ctx context.Context, opts service.DiscoveryOptions) {
	h.service.StartDiscovery(ctx, opts)
}
