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

package controller

import (
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// Engine analyzes Tailorings and writes the results back to Git. It does not
// know what triggers an analysis.
type Engine struct {
	client.Client

	// AnalysisInterval is the minimum time between analyses of a Tailoring
	// whose spec has not changed. Defaults to DefaultAnalysisInterval.
	AnalysisInterval time.Duration

	// ControllerNamespace is the only namespace credential Secrets are read from.
	ControllerNamespace string

	// EnableGitWriteBack allows analyses to push changes and open PRs. When
	// false they never touch git.
	EnableGitWriteBack bool

	// NewGitProvider creates the Git provider; defaults to DefaultGitProviderFactory.
	NewGitProvider GitProviderFactory

	// WorkloadSource selects where workload state is read from. Defaults to
	// WorkloadSourceKubernetes.
	WorkloadSource WorkloadSource

	// TargetKinds are the kinds a Tailoring can target besides Deployment,
	// StatefulSet and DaemonSet. Nil means none. They are not used with
	// WorkloadSourceMetrics.
	TargetKinds *targetkind.Registry

	// OOMPatching is true when Sartor also raises memory limits in the cluster.
	OOMPatching bool

	// APIReader reads without the cache; defaults to the client.
	APIReader client.Reader

	// Now returns the current time; defaults to time.Now.
	Now func() time.Time
	// Jitter returns the spread offset of a Tailoring in [0, 1); defaults to
	// one that is derived from its UID.
	Jitter func(*autoscalingv1alpha1.Tailoring) float64
	// StartedAt is when the process started; analyses that fell due before it
	// are spread after it.
	StartedAt time.Time
}

// analysisInterval returns the configured analysis interval or the default.
func (e *Engine) analysisInterval() time.Duration {
	if e.AnalysisInterval > 0 {
		return e.AnalysisInterval
	}
	return DefaultAnalysisInterval
}

func (e *Engine) clock() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}
