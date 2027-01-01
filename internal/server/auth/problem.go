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

package auth

import (
	"cmp"
	"encoding/json"
	"net/http"
)

// The codes of the errors of the API v2. Clients act on them, so they never
// change.
const (
	CodeInvalidParameter    = "invalid_parameter"
	CodeInvalidPageToken    = "invalid_page_token"
	CodeAmbiguousWorkload   = "ambiguous_workload"
	CodeKeyRequired         = "api_key_required"
	CodeKeyInvalid          = "api_key_invalid"
	CodeForbidden           = "forbidden"
	CodeNotFound            = "not_found"
	CodeAtelierNotFound     = "atelier_not_found"
	CodeOpenCostNotFound    = "opencost_not_found"
	CodeNotAnalyzed         = "not_analyzed"
	CodeMethodNotAllowed    = "method_not_allowed"
	CodeInternal            = "internal_error"
	CodeDatabaseUnavailable = "database_unavailable"
	CodeTimeout             = "timeout"
	CodeAgentUnavailable    = "agent_unavailable"
	CodeMetricsUnavailable  = "metrics_unavailable"
	CodeDatabaseRequired    = "database_required"
	CodeEncryptionRequired  = "encryption_key_required"
	CodeWebhookDisabled     = "webhook_disabled"
	CodeTooManyWebhooks     = "too_many_webhooks"
	CodePriorityTaken       = "priority_taken"
	CodeTooManyPolicies     = "too_many_policies"
	CodeLastAdmin           = "last_admin"
	CodeTooManyAccessRules  = "too_many_access_rules"
	CodeTooManyExports      = "too_many_exports"
	CodeSignInRequired      = "sign_in_required"
	CodeSignInNeeded        = "sign_in_not_configured"
	CodeSCIMNeeded          = "scim_not_configured"
	CodeSessionRequired     = "session_required"
	CodeSeveralCredentials  = "several_credentials"
	CodeCrossOrigin         = "cross_origin"
	CodeTokenInvalid        = "personal_token_invalid"
	CodeIDPTokenInvalid     = "idp_token_invalid"
	CodeProviderUnavailable = "identity_provider_unavailable"
	CodeTooManyTokens       = "too_many_personal_tokens"
	CodeRecoveryKeyInvalid  = "recovery_key_invalid"
	CodeTooManyAttempts     = "too_many_attempts"
	CodeChangeDiffers       = "change_differs"
	CodeAlreadyDecided      = "already_decided"
	CodeApprovalEnded       = "approval_ended"
	CodeOwnRequest          = "own_request"
	CodeNoApprovals         = "approvals_unavailable"
	CodeRequesterUnknown    = "requester_unknown"
	CodeNotApplied          = "not_applied"
	CodeChangesStopped      = "changes_stopped"
	CodeBrakeDiffers        = "brake_differs"
	CodePullRequestRefused  = "pull_request_refused"
	CodeChangesDisabled     = "changes_disabled"
	CodeDrainingOff         = "draining_off"
	CodeDrainBusy           = "drain_busy"
	CodeDrainEnded          = "drain_ended"
	CodeRevisionMismatch    = "revision_mismatch"
	CodeRevisionRequired    = "revision_required"
	CodeClusterExists       = "cluster_exists"
	CodeAgentsRequired      = "agents_required"
	CodeRequestTooLarge     = "request_too_large"
	CodeNotTestable         = "integration_not_testable"
	CodeFixChanged          = "fix_changed"
	CodeFixNotPossible      = "fix_not_possible"
	CodePositionTaken       = "position_taken"
	CodeTooManyRoutes       = "too_many_routes"
	CodeGone                = "gone"
)

// Problem is an error of the API v2, as described in RFC 9457.
type Problem struct {
	Title  string `json:"title"`
	Status int    `json:"status"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
	// Choices are values to choose from, for example when a request could mean
	// several workloads.
	Choices []string `json:"choices,omitempty"`
	// Policy is the policy that is in the way.
	Policy string `json:"policy,omitempty"`
	// Brake is the pause or stop that is there instead of the one that was meant.
	Brake any `json:"brake,omitempty"`
}

func (p *Problem) Error() string { return p.Detail }

// WriteProblem answers with p. Its title is that of the status.
func WriteProblem(w http.ResponseWriter, p Problem) {
	p.Title = cmp.Or(p.Title, http.StatusText(p.Status))
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}
