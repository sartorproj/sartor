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
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/service"
)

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
			out.Message = failureMessage(atelier, engine.ConditionTypeMetricsSourceConnected)
		}
		if ch := atelier.Spec.MetricsSource.ClickHouse; ch != nil {
			out.URL, out.Preset = redact.URL(ch.URL), string(ch.Preset)
		}
		return out
	}
	out.URL, out.Connected = redact.URL(atelier.Spec.Prometheus.URL), atelier.Status.PrometheusConnected
	if !out.Connected {
		// Controllers that do not know metricsSource set it too.
		out.Message = failureMessage(atelier, engine.ConditionTypePrometheusConnected)
	}
	return out
}

// gitProviderNotice returns the reason and the message of the Atelier's
// GitProviderConnected condition, without credentials. They are empty when all
// is well, and when the condition does not describe the current spec or
// contradicts the rest of the status.
func gitProviderNotice(atelier *autoscalingv1alpha1.Atelier) (reason, message string) {
	c := meta.FindStatusCondition(atelier.Status.Conditions, engine.ConditionTypeGitProviderConnected)
	if c == nil || c.Reason == engine.ReasonConnected ||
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

// GetAtelier returns the Atelier configuration.
func (h *Handler) GetAtelier(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	atelier, err := h.service.Atelier(ctx)
	if err != nil {
		status := http.StatusInternalServerError
		var notFound *service.NotFoundError
		if errors.As(err, &notFound) {
			status = http.StatusNotFound
		}
		writeError(w, status, err.Error())
		return
	}

	summary := AtelierSummary{
		Name:                 atelier.Name,
		MetricsSource:        metricsSourceSummary(atelier),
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
	summary.GitProviderReason, summary.GitProviderMessage = gitProviderNotice(atelier)
	if atelier.Spec.OpenCost != nil {
		summary.OpenCostURL = redact.URL(atelier.Spec.OpenCost.URL)
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    summary,
	})
}
