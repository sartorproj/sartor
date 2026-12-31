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

package service

import (
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/redact"
)

// MetricsSourceSummary is a summary of the Atelier's metrics backend.
type MetricsSourceSummary struct {
	// Type is that of the Atelier, such as prometheus or clickhouse.
	Type string `json:"type"`
	// URL is empty for a backend that has none in the Atelier.
	URL string `json:"url"`
	// Connected is always there when a controller checks it, and false before its first
	// check. Otherwise it is nil as long as nobody knows.
	Connected *bool `json:"connected,omitempty"`
	// Message tells why the last connection check failed, without
	// credentials. It is absent when connected and before the first check.
	Message string `json:"message,omitempty"`
	// Preset is the set of built-in queries of a clickhouse backend.
	Preset string `json:"preset,omitempty"`

	// The rest is only there when the server analyzes, and not a controller.

	// CheckedBy is CheckedByServer or CheckedByAgents.
	CheckedBy string     `json:"checkedBy,omitempty"`
	CheckedAt *time.Time `json:"checkedAt,omitempty"`
	// Clusters are those with an agent.
	Clusters []ClusterMetrics `json:"clusters,omitempty"`
}

// Who found out whether the metrics can be read.
const (
	CheckedByServer = "server"
	CheckedByAgents = "agents"
)

// ClusterMetrics tells whether the usage of the workloads in a cluster can be read.
type ClusterMetrics struct {
	Cluster string `json:"cluster"`
	// Source is agent for the backend that the agent asks, or central for that of the Atelier.
	Source string `json:"source"`
	// Type is that of the backend, or empty if the agent has none.
	Type string `json:"type,omitempty"`
	// Connected is nil as long as nobody knows.
	Connected *bool      `json:"connected,omitempty"`
	Message   string     `json:"message,omitempty"`
	CheckedAt *time.Time `json:"checkedAt,omitempty"`
}

// MetricsSourceSummaryOf summarizes the metrics backend of an Atelier, with what the
// controller found out about it.
func MetricsSourceSummaryOf(atelier *autoscalingv1alpha1.Atelier) MetricsSourceSummary {
	t := atelier.Spec.MetricsSourceType()
	// Until its first check the status describes the previous backend.
	checked := atelier.Status.MetricsSourceType == t
	out := MetricsBackendOf(atelier)
	connected := checked && atelier.Status.MetricsSourceConnected
	out.Connected = &connected
	if t != autoscalingv1alpha1.MetricsSourcePrometheus {
		if checked && !connected {
			out.Message = failureMessage(atelier, engine.ConditionTypeMetricsSourceConnected)
		}
		return out
	}
	if connected = atelier.Status.PrometheusConnected; !connected {
		// Controllers that do not know metricsSource set it too.
		out.Message = failureMessage(atelier, engine.ConditionTypePrometheusConnected)
	}
	return out
}

// MetricsBackendOf says what the metrics backend of an Atelier is, and not whether it
// is connected.
func MetricsBackendOf(atelier *autoscalingv1alpha1.Atelier) MetricsSourceSummary {
	t := atelier.Spec.MetricsSourceType()
	out := MetricsSourceSummary{Type: string(t)}
	if t == autoscalingv1alpha1.MetricsSourcePrometheus {
		out.URL = redact.URL(atelier.Spec.Prometheus.URL)
	} else if ch := atelier.Spec.MetricsSource.ClickHouse; ch != nil && t == autoscalingv1alpha1.MetricsSourceClickHouse {
		out.URL, out.Preset = redact.URL(ch.URL), string(ch.Preset)
	}
	return out
}

// GitConnection tells whether pull requests can be opened.
type GitConnection struct {
	// Connected is always there when a controller checks it, and otherwise nil as long as
	// nobody knows.
	Connected *bool
	// Reason and Message tell why it isn't connected, or what needs attention although it is.
	// They have no credentials.
	Reason, Message string
	// CheckedAt is nil when a controller checks it, and before the first check.
	CheckedAt *time.Time
}

// GitConnectionOf returns what the controller found out.
func GitConnectionOf(atelier *autoscalingv1alpha1.Atelier) GitConnection {
	out := GitConnection{Connected: &atelier.Status.GitProviderConnected}
	out.Reason, out.Message = GitProviderNotice(atelier)
	return out
}

// GitProviderNotice returns the reason and the message of the Atelier's
// GitProviderConnected condition, without credentials. They are empty when all
// is well, and when the condition does not describe the current spec or
// contradicts the rest of the status.
func GitProviderNotice(atelier *autoscalingv1alpha1.Atelier) (reason, message string) {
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
	return WithoutCredentials(c.Message)
}

var (
	urlUserRE  = regexp.MustCompile(`(://)[^\s"/?#]*@`)
	urlQueryRE = regexp.MustCompile(`(://[^\s"?#]*)[?#][^\s"]*`)
	// ClickHouse starts these errors with the name of the user.
	clickHouseUserRE = regexp.MustCompile(`(DB::Exception: ).*?: (Authentication failed|Not enough privileges)`)
	invalidURLRE     = regexp.MustCompile(`invalid (Prometheus|ClickHouse) URL: `)
)

// WithoutCredentials removes what may be a credential from an error of the
// metrics backend: users, passwords and query strings of URLs, and the name of
// the ClickHouse user.
func WithoutCredentials(message string) string {
	// The parser's error may quote any part of the URL, such as a piece of a
	// password. Only the messages about what a URL must be are ours.
	if at := invalidURLRE.FindStringIndex(message); at != nil && !strings.HasPrefix(message[at[1]:], "must ") {
		return strings.TrimSuffix(message[:at[1]], ": ")
	}
	message = urlUserRE.ReplaceAllString(message, "$1")
	message = urlQueryRE.ReplaceAllString(message, "$1")
	return clickHouseUserRE.ReplaceAllString(message, "$1$2")
}
