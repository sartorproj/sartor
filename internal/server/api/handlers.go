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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/controller"
	"github.com/sartorproj/sartor/internal/gitops/argocd"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/opencost"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/workload"
)

// Handler provides HTTP handlers for the Sartor API.
type Handler struct {
	client     client.Client
	calculator *recommender.Calculator
	// controllerNamespace is the only namespace ClickHouse credentials are
	// read from.
	controllerNamespace string
	// forecastSlots bounds the number of concurrent forecast fits.
	forecastSlots   chan struct{}
	forecastTimeout time.Duration
	fleet           *fleetCache
	openCostPrices  *openCostPriceCache
	// discovery is nil unless StartDiscovery was called.
	discovery *discovery
	// targetKinds are the kinds a scan covers besides Deployment, StatefulSet
	// and DaemonSet; nil means none.
	targetKinds *targetkind.Registry
}

// NewHandler creates a new API Handler.
func NewHandler(c client.Client) *Handler {
	return &Handler{
		client:          c,
		calculator:      recommender.NewCalculator(),
		forecastSlots:   make(chan struct{}, maxConcurrentForecasts),
		forecastTimeout: defaultForecastTimeout,
		fleet:           newFleetCache(),
		openCostPrices:  newOpenCostPriceCache(),
	}
}

// SetControllerNamespace sets the namespace Sartor runs in. Without it, a
// ClickHouse metrics source with a secretRef is refused.
func (h *Handler) SetControllerNamespace(namespace string) {
	h.controllerNamespace = namespace
}

// SetTargetKinds sets the kinds that a scan covers besides Deployment,
// StatefulSet and DaemonSet. Call it before StartDiscovery.
func (h *Handler) SetTargetKinds(kinds *targetkind.Registry) {
	h.targetKinds = kinds
}

// Response is a generic API response.
type Response struct {
	Success bool        `json:"success"`
	Data    interface{} `json:"data,omitempty"`
	Error   string      `json:"error,omitempty"`
	Message string      `json:"message,omitempty"`
}

// TailoringSummary is a summary of a Tailoring resource.
type TailoringSummary struct {
	Name       string `json:"name"`
	Namespace  string `json:"namespace"`
	TargetKind string `json:"targetKind"`
	TargetName string `json:"targetName"`
	// TargetGroup is the API group of the target, unless that is apps.
	TargetGroup string `json:"targetGroup,omitempty"`
	// TargetComponent is the part of the target that is sized, for kinds with
	// several.
	TargetComponent string `json:"targetComponent,omitempty"`
	FitProfile      string `json:"fitProfile"`
	Paused          bool   `json:"paused"`
	TargetFound     bool   `json:"targetFound"`
	VPADetected     bool   `json:"vpaDetected"`
	LastAnalysis    string `json:"lastAnalysis,omitempty"`
	ContainerCount  int    `json:"containerCount"`
	ReadyCondition  string `json:"readyCondition"`
	PRState         string `json:"prState,omitempty"`
	PRNumber        *int   `json:"prNumber,omitempty"`
	PRUrl           string `json:"prUrl,omitempty"`
	// GitProvider is the type of the Git provider that the pull request is on,
	// such as github or gitlab; absent when it is not known.
	GitProvider string `json:"gitProvider,omitempty"`
	// GitOps is status.gitOps: which GitOps tools deploy the target. Absent when
	// that was not checked.
	GitOps *autoscalingv1alpha1.GitOpsStatus `json:"gitOps,omitempty"`
	// NotReadyReason and NotReadyMessage tell why ReadyCondition is not True;
	// absent when it is, and before the first analysis attempt.
	NotReadyReason  string `json:"notReadyReason,omitempty"`
	NotReadyMessage string `json:"notReadyMessage,omitempty"`
	// AnalyzedCondition, AnalyzedReason and AnalyzedMessage are the status,
	// reason and message of the Analyzed condition.
	AnalyzedCondition string `json:"analyzedCondition,omitempty"`
	AnalyzedReason    string `json:"analyzedReason,omitempty"`
	AnalyzedMessage   string `json:"analyzedMessage,omitempty"`
	// NextAnalysisTime is when the next analysis is scheduled (RFC 3339).
	NextAnalysisTime string `json:"nextAnalysisTime,omitempty"`
	// ConsecutiveFailures counts the failed analyses since the last successful one.
	ConsecutiveFailures int32 `json:"consecutiveFailures"`
	// AutoscalerKinds lists HPA, KEDA and VPA, in this order, when detected;
	// an HPA owned by a KEDA ScaledObject counts as KEDA.
	AutoscalerKinds []string `json:"autoscalerKinds"`
	// AutoscalerConflicts is the number of entries in status.scaling.conflicts.
	AutoscalerConflicts int `json:"autoscalerConflicts"`
	// Provisioning is status.provisioning.
	Provisioning string `json:"provisioning,omitempty"`
	// OOMKills is the number of OOM kills of all containers in the analysis
	// window; absent when unknown.
	OOMKills *int32 `json:"oomKills,omitempty"`
	// MaxCPUThrottledPercent is the throttled share of cpu periods of the most
	// throttled container; 0 when no container has a cpu limit, absent when
	// unknown.
	MaxCPUThrottledPercent *int32 `json:"maxCpuThrottledPercent,omitempty"`
	// NoCPULimit is true when no container has a cpu limit, so none can be
	// throttled.
	NoCPULimit bool `json:"noCPULimit,omitempty"`
	// SignalsUnknown is true when the OOM kills or the throttling of at least
	// one container are unknown; OOMKills and MaxCPUThrottledPercent are then
	// about the others.
	SignalsUnknown bool `json:"signalsUnknown,omitempty"`
	// ConfidenceScore (0 to 100) and ConfidenceLevel (high, medium, low) are
	// those of status.lastAnalysis.confidence; absent when it has none.
	ConfidenceScore *int32 `json:"confidenceScore,omitempty"`
	ConfidenceLevel string `json:"confidenceLevel,omitempty"`

	ProfileFitSummary
}

// AtelierSummary is a summary of an Atelier resource. The URLs are for showing,
// not for connecting: see redact.URL.
type AtelierSummary struct {
	Name string `json:"name"`
	// MetricsSource is the metrics backend in use.
	MetricsSource MetricsSourceSummary `json:"metricsSource"`
	// PrometheusURL and PrometheusConnected describe spec.prometheus.
	// PrometheusConnected is false when Prometheus is not the backend.
	PrometheusURL        string `json:"prometheusUrl"`
	PrometheusConnected  bool   `json:"prometheusConnected"`
	GitProviderType      string `json:"gitProviderType"`
	GitProviderConnected bool   `json:"gitProviderConnected"`
	// GitProviderReason and GitProviderMessage tell why the Git provider is not
	// connected, or what needs attention although it is, such as a token that
	// expires soon. They hold no credentials and are absent when there is
	// nothing to tell.
	GitProviderReason  string `json:"gitProviderReason,omitempty"`
	GitProviderMessage string `json:"gitProviderMessage,omitempty"`
	ArgoCDEnabled      bool   `json:"argoCDEnabled"`
	ArgoCDConnected    bool   `json:"argoCDConnected"`
	FluxEnabled        bool   `json:"fluxEnabled"`
	OpenCostEnabled    bool   `json:"openCostEnabled"`
	OpenCostConnected  bool   `json:"openCostConnected"`
	OpenCostURL        string `json:"openCostUrl,omitempty"`
	ManagedTailorings  int    `json:"managedTailorings"`
	// TargetKinds are the kinds that Tailorings can target besides Deployment,
	// StatefulSet and DaemonSet, with their state in the cluster.
	TargetKinds []autoscalingv1alpha1.TargetKindStatus `json:"targetKinds,omitempty"`
	BatchMode   bool                                   `json:"batchMode"`
}

// MetricsSourceSummary is a summary of the Atelier's metrics backend.
type MetricsSourceSummary struct {
	// Type is prometheus or clickhouse.
	Type      string `json:"type"`
	URL       string `json:"url"`
	Connected bool   `json:"connected"`
	// Message tells why the last connection check failed, without
	// credentials. It is absent when connected and before the first check.
	Message string `json:"message,omitempty"`
	// Preset is the set of built-in queries of a clickhouse backend.
	Preset string `json:"preset,omitempty"`
}

// metricsSourceSummary summarizes the metrics backend of an Atelier.
func metricsSourceSummary(atelier *autoscalingv1alpha1.Atelier) MetricsSourceSummary {
	t := atelier.Spec.MetricsSourceType()
	// Until its first check the status describes the previous backend.
	checked := atelier.Status.MetricsSourceType == t
	out := MetricsSourceSummary{Type: string(t), Connected: checked && atelier.Status.MetricsSourceConnected}
	if t == autoscalingv1alpha1.MetricsSourceClickHouse {
		if checked && !out.Connected {
			out.Message = failureMessage(atelier, controller.ConditionTypeMetricsSourceConnected)
		}
		if ch := atelier.Spec.MetricsSource.ClickHouse; ch != nil {
			out.URL, out.Preset = redact.URL(ch.URL), string(ch.Preset)
		}
		return out
	}
	out.URL, out.Connected = redact.URL(atelier.Spec.Prometheus.URL), atelier.Status.PrometheusConnected
	if !out.Connected {
		// Controllers that do not know metricsSource set it too.
		out.Message = failureMessage(atelier, controller.ConditionTypePrometheusConnected)
	}
	return out
}

// gitProviderNotice returns the reason and the message of the Atelier's
// GitProviderConnected condition, without credentials. They are empty when all
// is well, and when the condition does not describe the current spec or
// contradicts the rest of the status.
func gitProviderNotice(atelier *autoscalingv1alpha1.Atelier) (reason, message string) {
	c := meta.FindStatusCondition(atelier.Status.Conditions, controller.ConditionTypeGitProviderConnected)
	if c == nil || c.Reason == controller.ReasonConnected ||
		(c.Status == metav1.ConditionTrue) != atelier.Status.GitProviderConnected {
		return "", ""
	}
	// Older controllers do not set the generation.
	if c.ObservedGeneration != 0 && c.ObservedGeneration != atelier.Generation {
		return "", ""
	}
	// They do not remove credentials from the message either.
	return c.Reason, redact.Text(c.Message)
}

// failureMessage returns the message of a failed condition of the Atelier,
// without credentials.
func failureMessage(atelier *autoscalingv1alpha1.Atelier, conditionType string) string {
	c := meta.FindStatusCondition(atelier.Status.Conditions, conditionType)
	if c == nil || c.Status != metav1.ConditionFalse {
		return ""
	}
	return withoutCredentials(c.Message)
}

var (
	urlUserRE  = regexp.MustCompile(`(://)[^\s"/?#]*@`)
	urlQueryRE = regexp.MustCompile(`(://[^\s"?#]*)[?#][^\s"]*`)
	// ClickHouse starts these errors with the name of the user.
	clickHouseUserRE = regexp.MustCompile(`(DB::Exception: ).*?: (Authentication failed|Not enough privileges)`)
	invalidURLRE     = regexp.MustCompile(`invalid (Prometheus|ClickHouse) URL: `)
)

// withoutCredentials removes what may be a credential from an error of the
// metrics backend: users, passwords and query strings of URLs, and the name of
// the ClickHouse user.
func withoutCredentials(message string) string {
	// The parser's error may quote any part of the URL, such as a piece of a
	// password. Only the messages about what a URL must be are ours.
	if at := invalidURLRE.FindStringIndex(message); at != nil && !strings.HasPrefix(message[at[1]:], "must ") {
		return strings.TrimSuffix(message[:at[1]], ": ")
	}
	message = urlUserRE.ReplaceAllString(message, "$1")
	message = urlQueryRE.ReplaceAllString(message, "$1")
	return clickHouseUserRE.ReplaceAllString(message, "$1$2")
}

// ArgoCDAppSummary is a summary of an ArgoCD Application. RepoURL is for
// showing, not for connecting: see redact.RepoURL.
type ArgoCDAppSummary struct {
	Name           string `json:"name"`
	Namespace      string `json:"namespace"`
	Project        string `json:"project"`
	RepoURL        string `json:"repoUrl"`
	Path           string `json:"path"`
	TargetRevision string `json:"targetRevision"`
	SyncStatus     string `json:"syncStatus"`
	HealthStatus   string `json:"healthStatus"`
}

// ArgoCDSyncRequest is a request to sync an ArgoCD application.
type ArgoCDSyncRequest struct {
	Revision string `json:"revision,omitempty"`
	Prune    bool   `json:"prune,omitempty"`
	DryRun   bool   `json:"dryRun,omitempty"`
}

// DashboardStats contains dashboard statistics.
type DashboardStats struct {
	TotalTailorings  int `json:"totalTailorings"`
	ActiveTailorings int `json:"activeTailorings"`
	PausedTailorings int `json:"pausedTailorings"`
	TotalFitProfiles int `json:"totalFitProfiles"`
	OpenPRs          int `json:"openPRs"`
	MergedPRs        int `json:"mergedPRs"`
	ClosedPRs        int `json:"closedPRs"`
	IgnoredPRs       int `json:"ignoredPRs"`
	// UnderProvisioned counts the Tailorings whose workload has too little
	// cpu or memory.
	UnderProvisioned int `json:"underProvisioned"`
}

// writeJSON writes a JSON response.
func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

// writeError writes an error response.
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, Response{
		Success: false,
		Error:   message,
	})
}

// ListTailorings returns all Tailorings.
func (h *Handler) ListTailorings(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	items, err := h.listTailorings(ctx, r.URL.Query().Get("namespace"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	summaries := make([]TailoringSummary, 0, len(items))
	for i := range items {
		summaries = append(summaries, summarizeTailoring(&items[i]))
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    summaries,
	})
}

// listTailorings lists the Tailorings in namespace, or in all namespaces when
// namespace is empty.
func (h *Handler) listTailorings(ctx context.Context, namespace string) ([]autoscalingv1alpha1.Tailoring, error) {
	tailoringList := &autoscalingv1alpha1.TailoringList{}
	listOpts := []client.ListOption{}
	if namespace != "" {
		listOpts = append(listOpts, client.InNamespace(namespace))
	}
	if err := h.client.List(ctx, tailoringList, listOpts...); err != nil {
		return nil, err
	}
	for i := range tailoringList.Items {
		hideOtherTarget(&tailoringList.Items[i])
	}
	return tailoringList.Items, nil
}

// summarizeTailoring returns the TailoringSummary of t.
func summarizeTailoring(t *autoscalingv1alpha1.Tailoring) TailoringSummary {
	summary := TailoringSummary{
		Name:       t.Name,
		Namespace:  t.Namespace,
		TargetKind: t.Spec.Target.Kind,
		TargetName: t.Spec.Target.Name,

		TargetGroup: targetGroup(t), TargetComponent: t.Spec.Target.Component,

		FitProfile:  t.Spec.FitProfileRef.Name, // Use FitProfile name instead
		Paused:      t.Spec.Paused,
		TargetFound: t.Status.TargetFound,
		VPADetected: t.Status.VPADetected,
		GitOps:      t.Status.GitOps,
		GitProvider: controller.PullRequestProvider(&t.Status),
	}
	if !targetGone(t) {
		summary.Provisioning = string(t.Status.Provisioning)
	}
	summary.ProfileFitSummary = profileFitSummary(t.Status.ProfileRecommendation)
	summary.AutoscalerKinds, summary.AutoscalerConflicts = autoscalerSummary(&t.Status)

	if t.Status.LastAnalysis != nil {
		summary.LastAnalysis = t.Status.LastAnalysis.Timestamp.Format("2006-01-02T15:04:05Z")
		summary.ContainerCount = len(t.Status.LastAnalysis.Containers)
		signals := summarizeSignals(t.Status.LastAnalysis)
		summary.OOMKills, summary.MaxCPUThrottledPercent = signals.oomKills, signals.maxThrottled
		summary.NoCPULimit, summary.SignalsUnknown = signals.noCPULimit, signals.unknown
		if c := t.Status.LastAnalysis.Confidence; c != nil {
			score := c.Score
			summary.ConfidenceScore, summary.ConfidenceLevel = &score, string(c.Level)
		}
	}

	for _, c := range t.Status.Conditions {
		switch c.Type {
		case "Ready":
			summary.ReadyCondition = string(c.Status)
		case "Analyzed":
			summary.AnalyzedCondition = string(c.Status)
			summary.AnalyzedReason = c.Reason
			summary.AnalyzedMessage = c.Message
		}
	}
	if c := notReadyCause(t.Status.Conditions); c != nil {
		summary.NotReadyReason, summary.NotReadyMessage = c.Reason, c.Message
	}
	summary.ConsecutiveFailures = t.Status.ConsecutiveFailures
	if t.Status.NextAnalysisTime != nil {
		summary.NextAnalysisTime = t.Status.NextAnalysisTime.UTC().Format(time.RFC3339)
	}

	// Add PR status fields
	if t.Status.PRState != "" {
		summary.PRState = string(t.Status.PRState)
	}
	if t.Status.PRNumber != 0 {
		prNumber := t.Status.PRNumber
		summary.PRNumber = &prNumber
	}
	if t.Status.PRUrl != "" {
		summary.PRUrl = t.Status.PRUrl
	}
	return summary
}

// notReadyCause returns the condition that explains why a Tailoring is not
// ready, or nil when it is ready or no condition is False. An analysis goes
// through the Atelier, the target, the metrics and the write-back, and stops at
// the first that fails. So the first failure in this order is what to fix, and
// a later one is left from an earlier analysis.
func notReadyCause(conditions []metav1.Condition) *metav1.Condition {
	failed := func(conditionType string) *metav1.Condition {
		if c := meta.FindStatusCondition(conditions, conditionType); c != nil && c.Status == metav1.ConditionFalse {
			return c
		}
		return nil
	}
	ready := failed(controller.ConditionTypeReady)
	if ready == nil && meta.IsStatusConditionTrue(conditions, controller.ConditionTypeReady) {
		return nil
	}
	if ready != nil && ready.Reason == controller.ReasonAtelierNotFound {
		return ready
	}
	return cmp.Or(failed(controller.ConditionTypeTargetFound), failed(controller.ConditionTypeAnalyzed), ready)
}

// GetTailoring returns a specific Tailoring.
func (h *Handler) GetTailoring(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Extract namespace and name from path
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/tailorings/"), "/")
	explanation := len(parts) == 3 && parts[2] == "explanation"
	if (len(parts) != 2 && !explanation) || parts[0] == "" || parts[1] == "" {
		writeError(w, http.StatusBadRequest,
			"Invalid path. Expected /api/v1/tailorings/{namespace}/{name} or /api/v1/tailorings/{namespace}/{name}/explanation")
		return
	}
	if explanation && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	namespace, name := parts[0], parts[1]

	tailoring := &autoscalingv1alpha1.Tailoring{}
	if err := h.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, tailoring); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	hideOtherTarget(tailoring)

	var data any = tailoring
	if explanation {
		data = buildExplanationResponse(tailoring)
	}
	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    data,
	})
}

// ExplanationResponse is the data returned by
// GET /api/v1/tailorings/{namespace}/{name}/explanation: how each recommended
// value of the last analysis was calculated, and advice on which autoscaler
// fits each resource. Containers is empty, with a Reason, when there is no
// explanation yet.
type ExplanationResponse struct {
	Namespace  string                                     `json:"namespace"`
	Name       string                                     `json:"name"`
	AnalyzedAt *metav1.Time                               `json:"analyzedAt,omitempty"`
	Window     string                                     `json:"analysisWindow,omitempty"`
	Strategy   string                                     `json:"strategy,omitempty"`
	Containers []autoscalingv1alpha1.ContainerExplanation `json:"containers"`
	// AutoscalingFit is advice only: Sartor never creates or modifies autoscalers.
	AutoscalingFit *autoscalingv1alpha1.AutoscalingFit `json:"autoscalingFit,omitempty"`
	// Policy is the recommendation policy the analysis applied.
	Policy *autoscalingv1alpha1.AppliedPolicy `json:"policy,omitempty"`
	// LimitRange holds the namespace's LimitRange constraints.
	LimitRange *autoscalingv1alpha1.LimitRangeConstraints `json:"limitRange,omitempty"`
	Reason     string                                     `json:"reason,omitempty"`
}

func buildExplanationResponse(t *autoscalingv1alpha1.Tailoring) ExplanationResponse {
	out := ExplanationResponse{Namespace: t.Namespace, Name: t.Name, Containers: []autoscalingv1alpha1.ContainerExplanation{}}
	last := t.Status.LastAnalysis
	switch {
	case last == nil:
		out.Reason = "The Tailoring has not been analyzed yet."
		return out
	case last.Explanation == nil:
		out.Reason = "The last analysis did not record an explanation; it is recorded from the next analysis on."
	default:
		out.Strategy = last.Explanation.Strategy
		out.AutoscalingFit = last.Explanation.AutoscalingFit
		out.Policy, out.LimitRange = last.Explanation.Policy, last.Explanation.LimitRange
		if len(last.Explanation.Containers) > 0 {
			out.Containers = last.Explanation.Containers
		} else {
			out.Reason = "The last analysis found no usage samples for any container of the workload."
		}
	}
	ts := last.Timestamp
	out.AnalyzedAt = &ts
	out.Window = last.AnalysisWindow.Duration.String()
	return out
}

// GetAtelier returns the Atelier configuration.
func (h *Handler) GetAtelier(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	atelierList := &autoscalingv1alpha1.AtelierList{}
	if err := h.client.List(ctx, atelierList); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if len(atelierList.Items) == 0 {
		writeError(w, http.StatusNotFound, "No Atelier found")
		return
	}

	atelier := atelierList.Items[0]
	summary := AtelierSummary{
		Name:                 atelier.Name,
		MetricsSource:        metricsSourceSummary(&atelier),
		PrometheusURL:        redact.URL(atelier.Spec.Prometheus.URL),
		PrometheusConnected:  atelier.Status.PrometheusConnected,
		GitProviderType:      string(atelier.Spec.GitProvider.Type),
		GitProviderConnected: atelier.Status.GitProviderConnected,
		ArgoCDEnabled:        atelier.Spec.ArgoCD != nil && atelier.Spec.ArgoCD.Enabled,
		ArgoCDConnected:      atelier.Status.ArgoCDConnected,
		FluxEnabled:          atelier.Spec.Flux != nil && atelier.Spec.Flux.Enabled,
		OpenCostEnabled:      atelier.Spec.OpenCost != nil && atelier.Spec.OpenCost.Enabled,
		OpenCostConnected:    atelier.Status.OpenCostConnected,
		ManagedTailorings:    int(atelier.Status.ManagedTailorings),
		TargetKinds:          atelier.Status.TargetKinds,
		BatchMode:            atelier.Spec.BatchMode,
	}
	summary.GitProviderReason, summary.GitProviderMessage = gitProviderNotice(&atelier)
	if atelier.Spec.OpenCost != nil {
		summary.OpenCostURL = redact.URL(atelier.Spec.OpenCost.URL)
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    summary,
	})
}

// GetDashboardStats returns dashboard statistics.
func (h *Handler) GetDashboardStats(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	stats := DashboardStats{}

	// Count Tailorings
	tailorings, err := h.listTailorings(ctx, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	stats.TotalTailorings = len(tailorings)
	for _, t := range tailorings {
		if t.Spec.Paused {
			stats.PausedTailorings++
		} else {
			stats.ActiveTailorings++
		}
		if t.Status.Provisioning == autoscalingv1alpha1.ProvisioningUnder && !targetGone(&t) {
			stats.UnderProvisioned++
		}
	}

	// Count PRs from Tailorings
	for _, t := range tailorings {
		switch t.Status.PRState {
		case autoscalingv1alpha1.PRStateOpen:
			stats.OpenPRs++
		case autoscalingv1alpha1.PRStateMerged:
			stats.MergedPRs++
		case autoscalingv1alpha1.PRStateClosed:
			if t.Status.Ignored {
				stats.IgnoredPRs++
			} else {
				stats.ClosedPRs++
			}
		}
	}

	// Count FitProfiles
	fitProfileList := &autoscalingv1alpha1.FitProfileList{}
	if err := h.client.List(ctx, fitProfileList); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	stats.TotalFitProfiles = len(fitProfileList.Items)

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    stats,
	})
}

// GetRecommendations returns current recommendations for a Tailoring.
func (h *Handler) GetRecommendations(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/recommendations/"), "/")
	if len(parts) != 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/recommendations/{namespace}/{tailoring}")
		return
	}
	namespace, name := parts[0], parts[1]

	tailoring := &autoscalingv1alpha1.Tailoring{}
	if err := h.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, tailoring); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	hideOtherTarget(tailoring)

	if tailoring.Status.LastAnalysis == nil {
		writeJSON(w, http.StatusOK, Response{
			Success: true,
			Message: "No analysis available yet",
			Data:    nil,
		})
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    tailoring.Status.LastAnalysis,
	})
}

// FitProfileSummary is a summary of a FitProfile resource.
type FitProfileSummary struct {
	Name        string `json:"name"`
	Namespace   string `json:"namespace"`
	Strategy    string `json:"strategy"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
	UsageCount  int    `json:"usageCount"`
	Valid       bool   `json:"valid"`
}

// ListFitProfiles returns all FitProfiles.
func (h *Handler) ListFitProfiles(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	namespace := r.URL.Query().Get("namespace")

	fitProfileList := &autoscalingv1alpha1.FitProfileList{}
	listOpts := []client.ListOption{}
	if namespace != "" {
		listOpts = append(listOpts, client.InNamespace(namespace))
	}

	if err := h.client.List(ctx, fitProfileList, listOpts...); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Return full FitProfile objects for UI compatibility
	profiles := make([]*autoscalingv1alpha1.FitProfile, 0, len(fitProfileList.Items))
	for i := range fitProfileList.Items {
		profiles = append(profiles, &fitProfileList.Items[i])
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    profiles,
	})
}

// GetFitProfile returns a specific FitProfile.
func (h *Handler) GetFitProfile(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/fitprofiles/"), "/")
	if len(parts) != 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/fitprofiles/{namespace}/{name}")
		return
	}
	namespace, name := parts[0], parts[1]

	fitProfile := &autoscalingv1alpha1.FitProfile{}
	if err := h.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, fitProfile); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    fitProfile,
	})
}

func argoCDAppSummary(app *argocd.Application) ArgoCDAppSummary {
	return ArgoCDAppSummary{
		Name:           app.Name,
		Namespace:      app.Namespace,
		Project:        app.Project,
		RepoURL:        redact.RepoURL(app.RepoURL),
		Path:           app.Path,
		TargetRevision: app.TargetRevision,
		SyncStatus:     app.SyncStatus,
		HealthStatus:   app.HealthStatus,
	}
}

// ListArgoCDApps returns all ArgoCD applications.
func (h *Handler) ListArgoCDApps(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	// Get Atelier for ArgoCD configuration
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if atelier.Spec.ArgoCD == nil || !atelier.Spec.ArgoCD.Enabled {
		writeError(w, http.StatusBadRequest, "ArgoCD integration is not enabled")
		return
	}

	argoCDClient, err := h.createArgoCDClient(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	apps, err := argoCDClient.ListApplications(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	summaries := make([]ArgoCDAppSummary, 0, len(apps))
	for i := range apps {
		summaries = append(summaries, argoCDAppSummary(&apps[i]))
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    summaries,
	})
}

// GetArgoCDApp returns a specific ArgoCD application.
func (h *Handler) GetArgoCDApp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/argocd/apps/"), "/")
	if len(parts) != 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/argocd/apps/{namespace}/{name}")
		return
	}
	namespace, name := parts[0], parts[1]

	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if atelier.Spec.ArgoCD == nil || !atelier.Spec.ArgoCD.Enabled {
		writeError(w, http.StatusBadRequest, "ArgoCD integration is not enabled")
		return
	}

	argoCDClient, err := h.createArgoCDClient(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	app, err := argoCDClient.GetApplication(ctx, name, namespace)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    argoCDAppSummary(app),
	})
}

// SyncArgoCDApp triggers a sync for an ArgoCD application.
func (h *Handler) SyncArgoCDApp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/argocd/apps/"), "/")
	if len(parts) < 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/argocd/apps/{namespace}/{name}/sync")
		return
	}
	namespace, name := parts[0], parts[1]

	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if atelier.Spec.ArgoCD == nil || !atelier.Spec.ArgoCD.Enabled {
		writeError(w, http.StatusBadRequest, "ArgoCD integration is not enabled")
		return
	}

	// Parse request body
	var syncReq ArgoCDSyncRequest
	if r.Body != nil {
		// Ignore decode errors, use defaults
		_ = json.NewDecoder(r.Body).Decode(&syncReq)
	}

	argoCDClient, err := h.createArgoCDClient(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	result, err := argoCDClient.Sync(ctx, name, namespace, argocd.SyncRequest{
		Revision: syncReq.Revision,
		Prune:    syncReq.Prune,
		DryRun:   syncReq.DryRun,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Message: result.Message,
		Data: map[string]string{
			"status": result.Status,
		},
	})
}

// RefreshArgoCDApp triggers a refresh for an ArgoCD application.
func (h *Handler) RefreshArgoCDApp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/argocd/apps/"), "/")
	if len(parts) < 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/argocd/apps/{namespace}/{name}/refresh")
		return
	}
	namespace, name := parts[0], parts[1]

	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if atelier.Spec.ArgoCD == nil || !atelier.Spec.ArgoCD.Enabled {
		writeError(w, http.StatusBadRequest, "ArgoCD integration is not enabled")
		return
	}

	hard := r.URL.Query().Get("hard") == "true"

	argoCDClient, err := h.createArgoCDClient(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	result, err := argoCDClient.Refresh(ctx, name, namespace, hard)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: result.Success,
		Message: result.Message,
	})
}

// DetectArgoCDApp detects which ArgoCD application manages a workload.
// With the optional cluster parameter the workload runs in another cluster, so
// its labels are not looked up in this cluster's API.
func (h *Handler) DetectArgoCDApp(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	namespace := r.URL.Query().Get("namespace")
	workloadName := r.URL.Query().Get("workload")
	cluster := r.URL.Query().Get("cluster")

	if namespace == "" || workloadName == "" {
		writeError(w, http.StatusBadRequest, "namespace and workload query parameters are required")
		return
	}

	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if atelier.Spec.ArgoCD == nil || !atelier.Spec.ArgoCD.Enabled {
		writeError(w, http.StatusBadRequest, "ArgoCD integration is not enabled")
		return
	}

	cfg, err := h.argoCDConfig(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	workloads := h.client
	if cluster != "" {
		workloads = nil
	}
	argoCDClient := argocd.NewClient(cfg, workloads)

	app, err := argoCDClient.DetectApplication(ctx, namespace, workloadName)
	if err != nil {
		writeJSON(w, http.StatusOK, Response{
			Success: true,
			Message: "No ArgoCD application found",
			Data:    nil,
		})
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    argoCDAppSummary(app),
	})
}

// getAtelier retrieves the Atelier resource.
func (h *Handler) getAtelier(ctx context.Context) (*autoscalingv1alpha1.Atelier, error) {
	atelierList := &autoscalingv1alpha1.AtelierList{}
	if err := h.client.List(ctx, atelierList); err != nil {
		return nil, err
	}

	if len(atelierList.Items) == 0 {
		return nil, &notFoundError{message: "No Atelier found"}
	}

	return &atelierList.Items[0], nil
}

// createArgoCDClient creates an ArgoCD client from Atelier configuration.
func (h *Handler) createArgoCDClient(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (*argocd.Client, error) {
	cfg, err := h.argoCDConfig(ctx, atelier)
	if err != nil {
		return nil, err
	}
	return argocd.NewClient(cfg, h.client), nil
}

// argoCDConfig reads the ArgoCD client configuration from the Atelier.
func (h *Handler) argoCDConfig(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (argocd.Config, error) {
	cfg := argocd.Config{
		InsecureSkipVerify: atelier.Spec.ArgoCD.InsecureSkipVerify,
	}

	if atelier.Spec.ArgoCD.ServerURL != "" {
		cfg.ServerURL = atelier.Spec.ArgoCD.ServerURL

		if atelier.Spec.ArgoCD.SecretRef != nil {
			secret := &corev1.Secret{}
			if err := h.client.Get(ctx, types.NamespacedName{
				Name:      atelier.Spec.ArgoCD.SecretRef.Name,
				Namespace: atelier.Spec.ArgoCD.SecretRef.Namespace,
			}, secret); err != nil {
				return cfg, err
			}

			if token, ok := secret.Data["token"]; ok {
				cfg.Token = string(token)
			}
		}
	}

	return cfg, nil
}

// createPrometheusClient creates a client of the Atelier's metrics backend.
func (h *Handler) createPrometheusClient(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (metrics.Source, error) {
	return factory.New(ctx, h.client, atelier, h.controllerNamespace, factory.Options{AllowAnySecretNamespace: true})
}

// GetMetrics returns usage metrics for a specific tailoring.
func (h *Handler) GetMetrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/metrics/"), "/")
	if len(parts) != 2 {
		writeError(w, http.StatusBadRequest, "Invalid path. Expected /api/v1/metrics/{namespace}/{name}")
		return
	}
	namespace, name := parts[0], parts[1]

	// Get Tailoring
	tailoring := &autoscalingv1alpha1.Tailoring{}
	if err := h.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, tailoring); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	promClient, err := h.createPrometheusClient(ctx, atelier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to create %s client: %v", factory.DisplayName(atelier), err))
		return
	}

	// Determine analysis window
	analysisWindow, _ := analysis.ConfiguredWindow(tailoring, atelier)

	// Query Prometheus for metrics
	containerMetrics, err := promClient.GetContainerMetrics(ctx, tailoring.TargetNamespace(), workload.MetricsOf(tailoring), analysisWindow)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get metrics: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    containerMetrics,
	})
}

// maxTimeSeriesWindow bounds the range of time series queries.
const maxTimeSeriesWindow = 31 * 24 * time.Hour

// bytesPerMiB converts memory usage to the MiB returned by the API.
const bytesPerMiB = 1024 * 1024

// containerQuery identifies the container usage queried by the Prometheus
// time series endpoints.
type containerQuery struct {
	namespace     string
	workload      metrics.Workload
	containerName string
	resourceType  string
	window        time.Duration
}

// queriedWorkload returns the workload name; podNamePrefix is the legacy name of
// the parameter.
func queriedWorkload(query url.Values) string {
	if name := query.Get("name"); name != "" {
		return name
	}
	return query.Get("podNamePrefix")
}

// parseContainerQuery reads and validates the query parameters shared by the
// Prometheus time series endpoints. window defaults to defaultWindow. found
// replaces the workload that name and kind select, if given. Every error is a client
// error.
func parseContainerQuery(query url.Values, defaultWindow time.Duration, found *metrics.Workload) (containerQuery, error) {
	workloadName := queriedWorkload(query)
	kind := query.Get("kind")
	if kind == "" {
		kind = metrics.KindDeployment
	}
	q := containerQuery{
		namespace:     query.Get("namespace"),
		workload:      metrics.Workload{Kind: kind, Name: workloadName, Cluster: query.Get("cluster")},
		containerName: query.Get("containerName"),
		resourceType:  query.Get("resourceType"),
		window:        defaultWindow,
	}
	if found != nil {
		q.workload = *found
	}

	if q.namespace == "" || workloadName == "" || q.containerName == "" || q.resourceType == "" {
		return q, fmt.Errorf("missing required parameters: namespace, name (or podNamePrefix), containerName, resourceType")
	}
	if _, err := metrics.PodNameRegex(q.workload); err != nil {
		return q, err
	}
	if err := metrics.ValidateQueryTarget(q.namespace, q.workload, q.containerName); err != nil {
		return q, err
	}
	if q.resourceType != metrics.ResourceTypeCPU && q.resourceType != metrics.ResourceTypeMemory {
		return q, fmt.Errorf("resourceType must be cpu or memory")
	}

	if windowStr := query.Get("window"); windowStr != "" {
		var err error
		q.window, err = time.ParseDuration(windowStr)
		if err != nil {
			return q, fmt.Errorf("invalid window duration: %v", err)
		}
		if q.window <= 0 || q.window > maxTimeSeriesWindow {
			return q, fmt.Errorf("window must be between 0 and %s", maxTimeSeriesWindow)
		}
	}
	return q, nil
}

// includePodCount is the include value of GetPrometheusMetrics that adds the
// pod count series.
const includePodCount = "podCount"

// usageSeriesOptions are the GetPrometheusMetrics parameters that select the
// aggregated response. Unset, the legacy response is returned.
type usageSeriesOptions struct {
	aggregation string
	podCount    bool
}

func parseUsageSeriesOptions(query url.Values) (*usageSeriesOptions, error) {
	if !query.Has("aggregation") && !query.Has("include") {
		return nil, nil
	}
	opts := &usageSeriesOptions{aggregation: query.Get("aggregation")}
	if opts.aggregation == "" {
		opts.aggregation = metrics.AggregationMax
	}
	if !metrics.ValidAggregation(opts.aggregation) {
		return nil, fmt.Errorf("aggregation must be max, avg or sum")
	}
	for _, values := range query["include"] {
		for v := range strings.SplitSeq(values, ",") {
			switch strings.TrimSpace(v) {
			case includePodCount:
				opts.podCount = true
			case "":
			default:
				return nil, fmt.Errorf("include must be %s", includePodCount)
			}
		}
	}
	return opts, nil
}

// UsageSeriesResponse is the data returned by GetPrometheusMetrics when
// aggregation or include is set. Points has one entry per step and is null
// at steps without samples; PodCount is the number of pods with samples at
// each step and is null unless include=podCount. Both are empty, with a
// Reason, when no pod has samples in the window.
type UsageSeriesResponse struct {
	Aggregation  string                    `json:"aggregation"`
	ResourceType string                    `json:"resourceType"`
	Unit         string                    `json:"unit"`
	RateWindow   string                    `json:"rateWindow,omitempty"`
	StepSeconds  int64                     `json:"stepSeconds"`
	Points       []metrics.NullablePoint   `json:"points"`
	PodCount     []metrics.TimeSeriesPoint `json:"podCount"`
	Reason       string                    `json:"reason,omitempty"`
}

// GetPrometheusMetrics returns time series metrics for a specific container.
// Query parameters: namespace, name (or legacy podNamePrefix), kind
// (default Deployment), component (see Handler.containerQuery), containerName,
// resourceType (cpu or memory), window and cluster (required when the Atelier
// sets prometheus.clusterLabel or metricsSource.clickhouse.clusterAttribute).
//
// Without aggregation or include, the response is the legacy array of the
// busiest pod's usage. With aggregation (max, avg or sum; default max) or
// include=podCount, it is a UsageSeriesResponse.
func (h *Handler) GetPrometheusMetrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	q, err := h.containerQuery(ctx, r.URL.Query(), time.Hour)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opts, err := parseUsageSeriesOptions(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if opts != nil {
		resp, err := h.usageSeries(ctx, q, *opts)
		if err != nil {
			writeError(w, statusOf(err), err.Error())
			return
		}
		writeJSON(w, http.StatusOK, Response{Success: true, Data: resp})
		return
	}

	promClient, err := h.prometheusClientFor(ctx, q.workload.Cluster)
	if err != nil {
		writeError(w, statusOf(err), err.Error())
		return
	}

	points, err := promClient.GetTimeSeriesMetrics(ctx, q.namespace, q.workload, q.containerName, q.resourceType, q.window)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get time series metrics: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    points,
	})
}

// statusError is an error with the HTTP status it is answered with.
type statusError struct {
	status  int
	message string
}

func (e *statusError) Error() string {
	return e.message
}

// internalError returns a statusError with status 500.
func internalError(format string, args ...any) error {
	return &statusError{status: http.StatusInternalServerError, message: fmt.Sprintf(format, args...)}
}

// statusOf returns the HTTP status of err: its own for a statusError, 500
// otherwise.
func statusOf(err error) int {
	var se *statusError
	if errors.As(err, &se) {
		return se.status
	}
	return http.StatusInternalServerError
}

// prometheusClientFor returns a client of the Atelier's metrics backend after
// checking that cluster suits its cluster label or attribute.
func (h *Handler) prometheusClientFor(ctx context.Context, cluster string) (metrics.Source, error) {
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		return nil, err
	}
	if err := factory.ValidateCluster(atelier, cluster); err != nil {
		return nil, &statusError{status: http.StatusBadRequest, message: err.Error()}
	}
	promClient, err := h.createPrometheusClient(ctx, atelier)
	if err != nil {
		return nil, internalError("Failed to create %s client: %v", factory.DisplayName(atelier), err)
	}
	return promClient, nil
}

// usageSeries queries the usage of a container aggregated across the pods of
// its workload, as returned by GetPrometheusMetrics with aggregation set.
func (h *Handler) usageSeries(ctx context.Context, q containerQuery, opts usageSeriesOptions) (UsageSeriesResponse, error) {
	promClient, err := h.prometheusClientFor(ctx, q.workload.Cluster)
	if err != nil {
		return UsageSeriesResponse{}, err
	}
	series, err := promClient.GetUsageSeries(ctx, q.namespace, q.workload, q.containerName, q.resourceType,
		opts.aggregation, q.window, opts.podCount)
	if err != nil {
		return UsageSeriesResponse{}, internalError("Failed to get time series metrics: %v", err)
	}
	resp := UsageSeriesResponse{
		Aggregation:  series.Aggregation,
		ResourceType: q.resourceType,
		Unit:         "cores",
		StepSeconds:  int64(series.Step / time.Second),
		Points:       series.Points,
		PodCount:     series.PodCount,
		Reason:       series.Reason,
	}
	switch {
	case q.resourceType == metrics.ResourceTypeMemory:
		resp.Unit = "MiB"
	case series.RateWindow > 0:
		resp.RateWindow = series.RateWindow.String()
	}
	return resp, nil
}

const (
	defaultForecastWindow     = 7 * 24 * time.Hour
	defaultForecastHorizon    = 24 * time.Hour
	defaultForecastConfidence = 0.95
	// defaultForecastTimeout stays below the server's 15s WriteTimeout, so a
	// timeout is still answered with a JSON error.
	defaultForecastTimeout = 12 * time.Second
	maxConcurrentForecasts = 4
)

// ForecastResponse is the data returned by GetPrometheusForecast. Values are
// in cores for CPU and in MiB for memory, as for GetPrometheusMetrics.
type ForecastResponse struct {
	// History is the usage history the forecast is based on, at the
	// strategy's query resolution.
	History []metrics.TimeSeriesPoint `json:"history"`
	// Forecast is empty when the history cannot be forecast.
	Forecast []strategy.ForecastPoint `json:"forecast"`
	// Level is the confidence level of the prediction interval.
	Level float64 `json:"level"`
	// Model is the fitted model, empty without a forecast.
	Model string `json:"model"`
	// SampleInterval is the interval of the forecast points, or of the
	// history query without a forecast.
	SampleInterval string `json:"sampleInterval"`
	// FallbackReason explains why there is no forecast.
	FallbackReason string `json:"fallbackReason,omitempty"`
}

// GetPrometheusForecast forecasts a container's CPU or memory usage with the
// ARIMA strategy. It accepts the query parameters of GetPrometheusMetrics
// (window defaults to 168h), plus horizon (default 24h, at most 168h, not
// longer than window), confidence (default 0.95, in (0, 1)) and the model
// parameters mode, seasonal, order, seasonalOrder and seasonalPeriod of the
// ARIMA strategy. A history that cannot be forecast is reported in
// fallbackReason, not as an error.
func (h *Handler) GetPrometheusForecast(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q, err := h.containerQuery(r.Context(), r.URL.Query(), defaultForecastWindow)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, horizon, confidence, err := parseForecastConfig(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if q.window < horizon {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("window (%s) must not be shorter than horizon (%s)", q.window, horizon))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.forecastTimeout)
	defer cancel()
	fail := func(status int, message string) {
		if err := ctx.Err(); err != nil {
			status, message = http.StatusGatewayTimeout, fmt.Sprintf("Forecast cancelled: %v", err)
		}
		writeError(w, status, message)
	}

	atelier, err := h.getAtelier(ctx)
	if err != nil {
		fail(http.StatusInternalServerError, err.Error())
		return
	}
	if err := factory.ValidateCluster(atelier, q.workload.Cluster); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	promClient, err := h.createPrometheusClient(ctx, atelier)
	if err != nil {
		fail(http.StatusInternalServerError, fmt.Sprintf("Failed to create %s client: %v", factory.DisplayName(atelier), err))
		return
	}

	arima := strategy.NewARIMAStrategy(strategy.DefaultARIMASampleInterval)
	step := arima.HistoryStep(q.window)
	histories, err := promClient.GetContainerHistory(ctx, q.namespace, q.workload, q.window, step)
	if err != nil {
		fail(http.StatusInternalServerError, fmt.Sprintf("Failed to get usage history: %v", err))
		return
	}
	history, scale := histories[q.containerName].CPU, 1.0
	if q.resourceType == metrics.ResourceTypeMemory {
		history, scale = histories[q.containerName].Memory, 1.0/bytesPerMiB
	}

	data := ForecastResponse{
		History:        usagePoints(history, scale),
		Forecast:       []strategy.ForecastPoint{},
		Level:          confidence,
		SampleInterval: step.String(),
	}
	fc, err := h.runForecast(ctx, arima, history, cfg)
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		fail(http.StatusGatewayTimeout, fmt.Sprintf("Forecast cancelled: %v", err))
		return
	case err != nil:
		data.FallbackReason = err.Error()
	default:
		data.Model = fc.Model
		data.SampleInterval = fc.SampleInterval.String()
		for _, p := range fc.Points {
			data.Forecast = append(data.Forecast, strategy.ForecastPoint{
				Timestamp: p.Timestamp, Value: p.Value * scale, Lower: p.Lower * scale, Upper: p.Upper * scale,
			})
		}
	}
	writeJSON(w, http.StatusOK, Response{Success: true, Data: data})
}

// parseForecastConfig reads and validates the forecast query parameters.
func parseForecastConfig(query url.Values) (strategy.ForecastConfig, time.Duration, float64, error) {
	horizon, confidence := defaultForecastHorizon, defaultForecastConfidence
	if v := query.Get("horizon"); v != "" {
		var err error
		if horizon, err = time.ParseDuration(v); err != nil {
			return strategy.ForecastConfig{}, 0, 0, fmt.Errorf("invalid horizon duration: %v", err)
		}
	}
	if v := query.Get("confidence"); v != "" {
		var err error
		if confidence, err = strconv.ParseFloat(v, 64); err != nil {
			return strategy.ForecastConfig{}, 0, 0, fmt.Errorf("invalid confidence: %q is not a number", v)
		}
	}
	cfg, err := strategy.NewForecastConfig(horizon, confidence, forecastModelParameters(query))
	return cfg, horizon, confidence, err
}

// forecastModelParameters converts the model query parameters to ARIMA
// FitProfile parameters, which the strategy validates: order and
// seasonalOrder are comma-separated integers, seasonal is a boolean.
// Values that do not convert are passed on as strings, so they are rejected.
func forecastModelParameters(query url.Values) map[string]interface{} {
	params := make(map[string]interface{})
	for _, key := range strategy.ARIMAForecastModelKeys {
		if !query.Has(key) {
			continue
		}
		value := query.Get(key)
		params[key] = value
		switch key {
		case "order", "seasonalOrder":
			var order []interface{}
			for _, item := range strings.Split(value, ",") {
				if n, err := strconv.Atoi(strings.TrimSpace(item)); err == nil {
					order = append(order, n)
				} else {
					order = append(order, item)
				}
			}
			params[key] = order
		case "seasonal":
			if b, err := strconv.ParseBool(value); err == nil {
				params[key] = b
			}
		}
	}
	return params
}

// runForecast fits the model in a goroutine, so the request returns when ctx
// is done even if a fit does not. A fit holds one of the forecast slots until
// it returns, which bounds the CPU used by fits whose request has gone.
func (h *Handler) runForecast(
	ctx context.Context,
	s *strategy.ARIMAStrategy,
	history []metrics.TimeSeriesPoint,
	cfg strategy.ForecastConfig,
) (strategy.Forecast, error) {
	select {
	case h.forecastSlots <- struct{}{}:
	case <-ctx.Done():
		return strategy.Forecast{}, fmt.Errorf("waiting for a forecast slot: %w", ctx.Err())
	}
	type result struct {
		fc  strategy.Forecast
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-h.forecastSlots }()
		var res result
		// A panic in this goroutine would take down the server.
		defer func() {
			if p := recover(); p != nil {
				res.err = fmt.Errorf("forecast failed: %v", p)
			}
			done <- res
		}()
		res.fc, res.err = s.Forecast(ctx, history, cfg)
	}()
	select {
	case res := <-done:
		return res.fc, res.err
	case <-ctx.Done():
		return strategy.Forecast{}, ctx.Err()
	}
}

// usagePoints returns the finite, non-negative samples of history multiplied
// by scale. JSON cannot encode NaN or infinite values.
func usagePoints(history []metrics.TimeSeriesPoint, scale float64) []metrics.TimeSeriesPoint {
	points := make([]metrics.TimeSeriesPoint, 0, len(history))
	for _, p := range history {
		if math.IsNaN(p.Value) || math.IsInf(p.Value, 0) || p.Value < 0 {
			continue
		}
		points = append(points, metrics.TimeSeriesPoint{Timestamp: p.Timestamp, Value: p.Value * scale})
	}
	return points
}

// notFoundError represents a not found error.
type notFoundError struct {
	message string
}

func (e *notFoundError) Error() string {
	return e.message
}

// createOpenCostClient creates an OpenCost client from Atelier configuration.
func (h *Handler) createOpenCostClient(atelier *autoscalingv1alpha1.Atelier) (*opencost.Client, error) {
	if atelier.Spec.OpenCost == nil || !atelier.Spec.OpenCost.Enabled {
		return nil, fmt.Errorf("OpenCost integration is not enabled")
	}

	if atelier.Spec.OpenCost.URL == "" {
		return nil, fmt.Errorf("OpenCost URL is not configured")
	}

	return opencost.NewClient(opencost.Config{
		URL:                atelier.Spec.OpenCost.URL,
		InsecureSkipVerify: atelier.Spec.OpenCost.InsecureSkipVerify,
	})
}

// OpenCostAllocationRequest represents parameters for OpenCost allocation queries.
type OpenCostAllocationRequest struct {
	Window     string `json:"window"`
	Aggregate  string `json:"aggregate"`
	Step       string `json:"step,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}

// OpenCostAllocationSummary is a simplified view of allocation data for the UI.
type OpenCostAllocationSummary struct {
	Name             string  `json:"name"`
	Cluster          string  `json:"cluster,omitempty"`
	Namespace        string  `json:"namespace,omitempty"`
	Controller       string  `json:"controller,omitempty"`
	ControllerKind   string  `json:"controllerKind,omitempty"`
	Pod              string  `json:"pod,omitempty"`
	Container        string  `json:"container,omitempty"`
	CPUCores         float64 `json:"cpuCores"`
	CPUCost          float64 `json:"cpuCost"`
	CPUEfficiency    float64 `json:"cpuEfficiency"`
	RAMBytes         float64 `json:"ramBytes"`
	RAMCost          float64 `json:"ramCost"`
	RAMEfficiency    float64 `json:"ramEfficiency"`
	GPUCost          float64 `json:"gpuCost"`
	PVCost           float64 `json:"pvCost"`
	NetworkCost      float64 `json:"networkCost"`
	LoadBalancerCost float64 `json:"loadBalancerCost"`
	SharedCost       float64 `json:"sharedCost"`
	TotalCost        float64 `json:"totalCost"`
	TotalEfficiency  float64 `json:"totalEfficiency"`
}

// OpenCostSummary is the overall cost summary.
type OpenCostSummary struct {
	TotalCost        float64            `json:"totalCost"`
	CPUCost          float64            `json:"cpuCost"`
	RAMCost          float64            `json:"ramCost"`
	GPUCost          float64            `json:"gpuCost"`
	PVCost           float64            `json:"pvCost"`
	NetworkCost      float64            `json:"networkCost"`
	LoadBalancerCost float64            `json:"loadBalancerCost"`
	SharedCost       float64            `json:"sharedCost"`
	Efficiency       float64            `json:"efficiency"`
	CPUEfficiency    float64            `json:"cpuEfficiency"`
	RAMEfficiency    float64            `json:"ramEfficiency"`
	ByNamespace      map[string]float64 `json:"byNamespace,omitempty"`
}

// GetOpenCostAllocations returns cost allocations from OpenCost.
func (h *Handler) GetOpenCostAllocations(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Parse query parameters
	window := r.URL.Query().Get("window")
	if window == "" {
		window = "7d"
	}
	aggregate := r.URL.Query().Get("aggregate")
	if aggregate == "" {
		aggregate = "namespace"
	}
	step := r.URL.Query().Get("step")
	resolution := r.URL.Query().Get("resolution")

	// Query OpenCost
	resp, err := ocClient.GetAllocations(ctx, opencost.AllocationRequest{
		Window:     window,
		Aggregate:  aggregate,
		Step:       step,
		Resolution: resolution,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get allocations: %v", err))
		return
	}

	// Convert to UI-friendly format
	allocations := make([]OpenCostAllocationSummary, 0)
	for _, dataSet := range resp.Data {
		for name, entry := range dataSet {
			if entry == nil {
				continue
			}
			alloc := OpenCostAllocationSummary{
				Name:             name,
				Cluster:          entry.Properties.Cluster,
				Namespace:        entry.Properties.Namespace,
				Controller:       entry.Properties.Controller,
				ControllerKind:   entry.Properties.ControllerKind,
				Pod:              entry.Properties.Pod,
				Container:        entry.Properties.Container,
				CPUCores:         entry.CPUCores,
				CPUCost:          entry.CPUCost,
				CPUEfficiency:    entry.CPUEfficiency,
				RAMBytes:         entry.RAMBytes,
				RAMCost:          entry.RAMCost,
				RAMEfficiency:    entry.RAMEfficiency,
				GPUCost:          entry.GPUCost,
				PVCost:           entry.PVCost,
				NetworkCost:      entry.NetworkCost,
				LoadBalancerCost: entry.LoadBalancerCost,
				SharedCost:       entry.SharedCost,
				TotalCost:        entry.TotalCost,
				TotalEfficiency:  entry.TotalEfficiency,
			}
			allocations = append(allocations, alloc)
		}
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    allocations,
	})
}

// GetOpenCostSummary returns a summary of costs from OpenCost.
func (h *Handler) GetOpenCostSummary(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Parse window parameter
	window := r.URL.Query().Get("window")
	if window == "" {
		window = "7d"
	}

	// Get cost summary
	summary, err := ocClient.GetCostSummary(ctx, window)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get cost summary: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data: OpenCostSummary{
			TotalCost:        summary.TotalCost,
			CPUCost:          summary.CPUCost,
			RAMCost:          summary.RAMCost,
			GPUCost:          summary.GPUCost,
			PVCost:           summary.PVCost,
			NetworkCost:      summary.NetworkCost,
			LoadBalancerCost: summary.LoadBalancerCost,
			SharedCost:       summary.SharedCost,
			Efficiency:       summary.Efficiency,
			CPUEfficiency:    summary.CPUEfficiency,
			RAMEfficiency:    summary.RAMEfficiency,
			ByNamespace:      summary.ByNamespace,
		},
	})
}

// GetOpenCostNamespaceCosts returns costs grouped by namespace.
func (h *Handler) GetOpenCostNamespaceCosts(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	window := r.URL.Query().Get("window")
	if window == "" {
		window = "7d"
	}

	resp, err := ocClient.GetAllocations(ctx, opencost.AllocationRequest{
		Window:    window,
		Aggregate: "namespace",
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get namespace costs: %v", err))
		return
	}

	// Convert to UI-friendly format
	allocations := make([]OpenCostAllocationSummary, 0)
	for _, dataSet := range resp.Data {
		for name, entry := range dataSet {
			if entry == nil {
				continue
			}
			alloc := OpenCostAllocationSummary{
				Name:            name,
				Namespace:       entry.Properties.Namespace,
				CPUCores:        entry.CPUCores,
				CPUCost:         entry.CPUCost,
				CPUEfficiency:   entry.CPUEfficiency,
				RAMBytes:        entry.RAMBytes,
				RAMCost:         entry.RAMCost,
				RAMEfficiency:   entry.RAMEfficiency,
				GPUCost:         entry.GPUCost,
				PVCost:          entry.PVCost,
				NetworkCost:     entry.NetworkCost,
				SharedCost:      entry.SharedCost,
				TotalCost:       entry.TotalCost,
				TotalEfficiency: entry.TotalEfficiency,
			}
			allocations = append(allocations, alloc)
		}
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    allocations,
	})
}

// GetOpenCostControllerCosts returns costs grouped by controller.
func (h *Handler) GetOpenCostControllerCosts(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	window := r.URL.Query().Get("window")
	if window == "" {
		window = "7d"
	}

	namespace := r.URL.Query().Get("namespace")

	resp, err := ocClient.GetAllocations(ctx, opencost.AllocationRequest{
		Window:    window,
		Aggregate: "controller",
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get controller costs: %v", err))
		return
	}

	// Convert to UI-friendly format
	allocations := make([]OpenCostAllocationSummary, 0)
	for _, dataSet := range resp.Data {
		for name, entry := range dataSet {
			if entry == nil {
				continue
			}
			// Filter by namespace if provided
			if namespace != "" && entry.Properties.Namespace != namespace {
				continue
			}
			alloc := OpenCostAllocationSummary{
				Name:            name,
				Namespace:       entry.Properties.Namespace,
				Controller:      entry.Properties.Controller,
				ControllerKind:  entry.Properties.ControllerKind,
				CPUCores:        entry.CPUCores,
				CPUCost:         entry.CPUCost,
				CPUEfficiency:   entry.CPUEfficiency,
				RAMBytes:        entry.RAMBytes,
				RAMCost:         entry.RAMCost,
				RAMEfficiency:   entry.RAMEfficiency,
				GPUCost:         entry.GPUCost,
				PVCost:          entry.PVCost,
				NetworkCost:     entry.NetworkCost,
				SharedCost:      entry.SharedCost,
				TotalCost:       entry.TotalCost,
				TotalEfficiency: entry.TotalEfficiency,
			}
			allocations = append(allocations, alloc)
		}
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    allocations,
	})
}

// CheckOpenCostHealth checks if OpenCost is reachable.
func (h *Handler) CheckOpenCostHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.createOpenCostClient(atelier)
	if err != nil {
		writeJSON(w, http.StatusOK, Response{Success: true, Data: openCostStatus(false, false, err)})
		return
	}

	// Check health
	err = ocClient.HealthCheck(ctx)
	if err != nil {
		writeJSON(w, http.StatusOK, Response{Success: true, Data: openCostStatus(false, true, err)})
		return
	}

	writeJSON(w, http.StatusOK, Response{Success: true, Data: openCostStatus(true, true, nil)})
}

// openCostStatus builds the OpenCost status payload returned by the API.
func openCostStatus(connected, enabled bool, err error) map[string]interface{} {
	status := map[string]interface{}{
		"connected": connected,
		"enabled":   enabled,
	}
	if err != nil {
		status["error"] = err.Error()
	}
	return status
}

// GetOpenCostResourceAnalytics returns resource analytics from OpenCost metrics.
func (h *Handler) GetOpenCostResourceAnalytics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Get resource analytics
	analytics, err := ocClient.GetResourceAnalytics(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get resource analytics: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    analytics,
	})
}

// GetOpenCostCostAnalytics returns cost analytics from OpenCost metrics.
func (h *Handler) GetOpenCostCostAnalytics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Get cost analytics
	analytics, err := ocClient.GetCostAnalytics(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get cost analytics: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    analytics,
	})
}

// GetOpenCostClusterSummary returns cluster resource summary from OpenCost.
func (h *Handler) GetOpenCostClusterSummary(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Get cluster summary
	summary, err := ocClient.GetClusterResourceSummary(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get cluster summary: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    summary,
	})
}

// GetOpenCostNamespaceBreakdown returns namespace resource breakdown from OpenCost.
func (h *Handler) GetOpenCostNamespaceBreakdown(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Parse namespace from path
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/opencost/namespace/"), "/")
	if len(parts) < 1 || parts[0] == "" {
		writeError(w, http.StatusBadRequest, "Namespace is required")
		return
	}
	namespace := parts[0]

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Get namespace breakdown
	breakdown, err := ocClient.GetNamespaceBreakdown(ctx, namespace)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get namespace breakdown: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    breakdown,
	})
}

// GetOpenCostMetrics returns raw metrics from OpenCost Prometheus exporter.
func (h *Handler) GetOpenCostMetrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	// Get Atelier
	atelier, err := h.getAtelier(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Create OpenCost client
	ocClient, err := h.createOpenCostClient(atelier)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Get metrics
	costMetrics, err := ocClient.GetMetrics(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to get metrics: %v", err))
		return
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    costMetrics,
	})
}

// RegisterRoutes registers API routes on an http.ServeMux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Tailorings
	mux.HandleFunc("/api/v1/tailorings", h.ListTailorings)
	mux.HandleFunc("/api/v1/tailorings/", h.GetTailoring)

	// Cuts

	// Atelier
	mux.HandleFunc("/api/v1/atelier", h.GetAtelier)

	// Dashboard
	mux.HandleFunc("/api/v1/dashboard/stats", h.GetDashboardStats)

	// Recommendations
	mux.HandleFunc("/api/v1/recommendations/", h.GetRecommendations)

	// Analytics
	mux.HandleFunc("/api/v1/analytics/savings", h.GetSavings)
	mux.HandleFunc("/api/v1/analytics/savings/workloads", h.GetWorkloadSavings)
	mux.HandleFunc("/api/v1/analytics/top-gains", h.GetTopGains)
	mux.HandleFunc("/api/v1/analytics/verified-savings", h.GetVerifiedSavings)
	mux.HandleFunc("/api/v1/analytics/fleet", h.GetFleet)

	// Discovery
	mux.HandleFunc("/api/v1/discovery/report", h.GetDiscoveryReport)

	// FitProfiles
	mux.HandleFunc("/api/v1/fitprofiles", h.ListFitProfiles)
	mux.HandleFunc("/api/v1/fitprofiles/", h.GetFitProfile)

	// ArgoCD
	mux.HandleFunc("/api/v1/argocd/apps", h.ListArgoCDApps)
	mux.HandleFunc("/api/v1/argocd/apps/", func(w http.ResponseWriter, r *http.Request) {
		// Route to specific handlers based on path suffix
		path := r.URL.Path
		if strings.HasSuffix(path, "/sync") {
			h.SyncArgoCDApp(w, r)
		} else if strings.HasSuffix(path, "/refresh") {
			h.RefreshArgoCDApp(w, r)
		} else {
			h.GetArgoCDApp(w, r)
		}
	})
	mux.HandleFunc("/api/v1/argocd/detect", h.DetectArgoCDApp)

	// Strategies
	mux.HandleFunc("/api/v1/strategies", h.ListStrategies)
	mux.HandleFunc("/api/v1/strategies/", h.GetStrategy)

	// Metrics
	mux.HandleFunc("/api/v1/metrics/", h.GetMetrics)
	mux.HandleFunc("/api/v1/prometheus/metrics", h.GetPrometheusMetrics)
	mux.HandleFunc("/api/v1/prometheus/forecast", h.GetPrometheusForecast)

	// OpenCost
	mux.HandleFunc("/api/v1/opencost/allocations", h.GetOpenCostAllocations)
	mux.HandleFunc("/api/v1/opencost/summary", h.GetOpenCostSummary)
	mux.HandleFunc("/api/v1/opencost/namespaces", h.GetOpenCostNamespaceCosts)
	mux.HandleFunc("/api/v1/opencost/controllers", h.GetOpenCostControllerCosts)
	mux.HandleFunc("/api/v1/opencost/health", h.CheckOpenCostHealth)

	// OpenCost Analytics (based on Prometheus metrics exporter)
	mux.HandleFunc("/api/v1/opencost/analytics/resources", h.GetOpenCostResourceAnalytics)
	mux.HandleFunc("/api/v1/opencost/analytics/costs", h.GetOpenCostCostAnalytics)
	mux.HandleFunc("/api/v1/opencost/analytics/cluster", h.GetOpenCostClusterSummary)
	mux.HandleFunc("/api/v1/opencost/namespace/", h.GetOpenCostNamespaceBreakdown)
	mux.HandleFunc("/api/v1/opencost/metrics", h.GetOpenCostMetrics)
}

// AuthMiddleware provides API key authentication.
func AuthMiddleware(apiKeys map[string]bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip auth for health endpoints
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}

		apiKey := r.Header.Get("X-API-Key")
		if apiKey == "" {
			apiKey = bearerToken(r.Header.Get("Authorization"))
		}
		if apiKey == "" {
			apiKey = r.URL.Query().Get("api_key")
		}

		if apiKey == "" {
			writeError(w, http.StatusUnauthorized, "API key required")
			return
		}

		if !apiKeys[apiKey] {
			writeError(w, http.StatusForbidden, "Invalid API key")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// bearerToken returns the token of an "Authorization: Bearer <token>" header
// value, or "" for any other value.
func bearerToken(header string) string {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// CORSMiddleware adds CORS headers for the allowed origins. An empty list
// disables CORS (same-origin only); "*" must be listed explicitly to allow
// any origin. Preflight requests are answered here, so this middleware must
// wrap AuthMiddleware: browsers never send X-API-Key on a preflight.
func CORSMiddleware(allowedOrigins []string, next http.Handler) http.Handler {
	allowAny := slices.Contains(allowedOrigins, "*")
	allowed := make(map[string]bool, len(allowedOrigins))
	for _, o := range allowedOrigins {
		allowed[strings.TrimSuffix(o, "/")] = true
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		preflight := r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""

		if origin != "" && len(allowedOrigins) > 0 {
			w.Header().Add("Vary", "Origin")
			if allowAny || allowed[origin] {
				if allowAny {
					w.Header().Set("Access-Control-Allow-Origin", "*")
				} else {
					w.Header().Set("Access-Control-Allow-Origin", origin)
				}
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key, Authorization, Mcp-Protocol-Version")
				w.Header().Set("Access-Control-Max-Age", "600")
			}
		}

		if preflight && origin != "" {
			// Disallowed origins get no CORS headers, so the browser blocks them.
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// ParseOrigins splits a comma-separated origin list, dropping empty entries.
func ParseOrigins(value string) []string {
	var origins []string
	for _, o := range strings.Split(value, ",") {
		if o = strings.TrimSpace(o); o != "" {
			origins = append(origins, o)
		}
	}
	return origins
}

// WrapHandler applies the server middleware in the required order: CORS
// outermost (so preflights are answered without credentials), then API key
// authentication when keys are configured.
func WrapHandler(next http.Handler, apiKeys map[string]bool, corsOrigins []string) http.Handler {
	if len(apiKeys) > 0 {
		next = AuthMiddleware(apiKeys, next)
	}
	if len(corsOrigins) > 0 {
		next = CORSMiddleware(corsOrigins, next)
	}
	return next
}

// ListStrategies lists all available recommendation strategies.
func (h *Handler) ListStrategies(w http.ResponseWriter, r *http.Request) {
	_, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// Get strategy registry from calculator
	registry := h.calculator.GetRegistry()
	strategyNames := registry.List()

	strategies := make([]map[string]interface{}, 0, len(strategyNames))
	for _, name := range strategyNames {
		s, exists := registry.Get(name)
		if !exists {
			continue
		}
		spec := s.GetDefaultFitProfileSpec()
		strategies = append(strategies, map[string]interface{}{
			"name":        name,
			"displayName": spec.DisplayName,
			"description": spec.Description,
		})
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    strategies,
	})
}

// GetStrategy returns details for a specific strategy including its default spec.
func (h *Handler) GetStrategy(w http.ResponseWriter, r *http.Request) {
	_, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// Extract strategy name from path: /api/v1/strategies/{name}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/strategies/")
	if path == "" {
		writeError(w, http.StatusBadRequest, "strategy name required")
		return
	}

	registry := h.calculator.GetRegistry()
	s, exists := registry.Get(path)
	if !exists {
		writeError(w, http.StatusNotFound, fmt.Sprintf("strategy %s not found", path))
		return
	}

	spec := s.GetDefaultFitProfileSpec()
	result := map[string]interface{}{
		"name":              spec.Strategy,
		"displayName":       spec.DisplayName,
		"description":       spec.Description,
		"parametersSchema":  spec.ParametersSchema,
		"exampleParameters": spec.ExampleParameters,
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    result,
	})
}

// Ensure context is used
var _ = context.Background
var _ = metav1.Now
