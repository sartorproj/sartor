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
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/webhook"
)

// Feature names for integrations and troubleshooting. Each is added to features
// below only once its operations do something.
const (
	FeatureIntegrations   = "integrations"
	FeatureAlerts         = "alerts"
	FeatureIncidents      = "incidents"
	FeatureMessages       = "messages"
	FeatureAlertEvidence  = "alertEvidence"
	FeatureAlertLogs      = "alertLogs"
	FeatureAlertFixes     = "alertFixes"
	FeatureAlertRoutes    = "alertRoutes"
	FeatureClusterChanges = "clusterChanges"
	FeaturePromotions     = "promotions"
)

// feature is something that not every version or every server has.
type feature struct {
	name string
	// missing says why this server can't do it, or returns "" if it can.
	missing func(*handler) string
}

// features are those of this version. Clients have seen those that are missing in this
// order for long, so new ones are added at the end, and only once their operations do
// something: from the answer 501 a client can't know whether to show them.
var features = []feature{
	{"apiKeys", needsDatabaseFor("API keys with a role and an expiry date need a PostgreSQL database")},
	{"longHistory", needsDatabaseFor("Without a PostgreSQL database there is only as much history as the status of a Tailoring has room for")},
	{"auditEvents", needsDatabaseFor("Keeping who did what needs a PostgreSQL database")},
	{"accessRules", needsDatabaseFor("Access rules need a PostgreSQL database")},
	{"webhooks", func(h *handler) string {
		switch {
		case h.Database == nil:
			return "Webhooks need a PostgreSQL database"
		case h.Webhooks == nil || !h.Webhooks.HasKey():
			return "Webhooks need a key to encrypt their secrets, in " + webhook.KeyVariable
		}
		return ""
	}},
	{"policies", needsDatabaseFor("Policies and overrides need a PostgreSQL database")},
	{"agents", func(h *handler) string {
		if h.Agents == nil {
			return "Agents in other clusters can't connect, because the server has no certificate authority for them"
		}
		return ""
	}},
	{"gitWriteback", func(h *handler) string {
		if h.Fleet != nil && !h.Fleet.WriteToGit {
			return "The server only recommends for the clusters with an agent, because " + service.WritesOff
		}
		return ""
	}},
	{"discovery", func(h *handler) string {
		if _, err := h.Service.Discovery(); err != nil {
			return "Workloads without a Tailoring aren't looked for: " + err.Error()
		}
		return ""
	}},
	{"consolidation", func(h *handler) string {
		if h.Fleet == nil {
			return "What keeps nodes from being removed is only looked for in clusters with an agent, by a server with --enable-analysis"
		}
		return ""
	}},
	{FeatureIntegrations, func(*handler) string { return "" }},
	{FeaturePromotions, needsDatabaseFor("What Kargo promotes comes from agents, which need a PostgreSQL database")},
	{FeatureClusterChanges, needsDatabaseFor("Recording what changes in the clusters needs a PostgreSQL database")},
	{FeatureAlertLogs, func(h *handler) string {
		switch {
		case h.AlertLogs == nil:
			return "The logs of alerts need a PostgreSQL database"
		case h.Agents == nil:
			return "The logs of alerts are read by agents, and none can connect, because the server has no certificate authority for them"
		}
		return ""
	}},
	{FeatureAlerts, needsDatabaseFor("Alerts need a PostgreSQL database")},
	{FeatureMessages, func(h *handler) string {
		if h.Database == nil {
			return "Messages need a PostgreSQL database"
		}
		for range integration.Each[integration.Messenger](h.Integrations.Set) {
			return ""
		}
		return "No integration for messages is set up, such as Slack or Microsoft Teams"
	}},
	{FeatureAlertEvidence, needsDatabaseFor("Finding out what happened around an alert needs a PostgreSQL database")},
	{FeatureAlertRoutes, needsDatabaseFor("Routes for alerts need a PostgreSQL database")},
	{FeatureAlertFixes, func(h *handler) string {
		switch {
		case h.Database == nil:
			return "Fixes for alerts need a PostgreSQL database"
		case h.fixer == nil:
			return noFixes
		}
		return ""
	}},
	{FeatureIncidents, needsDatabaseFor("Incidents need a PostgreSQL database")},
	{"approvals", func(h *handler) string {
		if !h.canApprove() {
			return "Nobody can approve changes, because people can't sign in"
		}
		return ""
	}},
	{"draining", noDraining},
}

func needsDatabaseFor(reason string) func(*handler) string {
	return func(h *handler) string {
		if h.Database == nil {
			return reason
		}
		return ""
	}
}
