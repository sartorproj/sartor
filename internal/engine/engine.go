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

// Package engine analyzes the target of a Tailoring and writes the result back
// to Git. The controller and the server run it, and it depends on neither.
package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/workload"
)

// Engine analyzes Tailorings and writes the results back to Git. It does not
// know what triggers an analysis.
type Engine struct {
	// Store has the Tailorings and the settings they are analyzed with.
	Store store.Store

	// Cluster reads workloads and credential Secrets.
	Cluster client.Reader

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

	// APIReader reads the cluster without a cache; defaults to Cluster.
	APIReader client.Reader

	// Metrics returns where the usage of the target comes from. Defaults to the
	// source of the Atelier, with a Secret that Cluster reads.
	Metrics func(context.Context, *autoscalingv1alpha1.Atelier) (metricsapi.Source, error)

	// MetricsCluster returns the value of the cluster label in the metrics for
	// that of spec.target.cluster. Defaults to the same one.
	MetricsCluster func(string) string

	// Secrets reads the Git credentials; defaults to Cluster.
	Secrets client.Reader
	// GitLog is told about writes to Git. Nil for none.
	GitLog GitLog
	// ToGit decides once more, for changes that go to Git instead of the agent.
	ToGit func(ctx context.Context) (*Decided, error)
	// SendToAgent lets the agent of the cluster apply a change with this id. The outcome is
	// writeback.OutcomeSent or OutcomeRefused.
	SendToAgent func(ctx context.Context, req *writeback.Request, change string) (*writeback.Result, error)
	// Overlay changes what was read of the target to what new pods get. Nil when that is the same.
	Overlay func(ctx context.Context, t *autoscalingv1alpha1.Tailoring, view *analysis.WorkloadView) error
	// ClusterName is the cluster of the target, for the texts and the branch of a
	// pull request. It is empty when a controller writes to Git.
	ClusterName string
	// LikeController leaves the cluster out and uses the branch of a controller, so
	// that one can go on with the pull requests of a server.
	LikeController bool

	// Decide returns what the policies of a server decide about the Tailoring. Nil
	// means that there are none. An engine with it is for one Tailoring only.
	Decide  DecideFunc
	decided *Decided

	// Others returns the Tailorings that write to Git except this one. Nil means
	// those of the Store.
	Others func(context.Context, *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error)

	// ForecastTrigger says what to do in Git about the trigger that lets KEDA
	// scale on the forecast. Only a server sets it; without it, the trigger
	// step does nothing.
	ForecastTrigger ForecastTriggerFunc
	// TriggerSeen tells what came of the trigger in a ScaledObject of the
	// workload of t. It is nil where ForecastTrigger is.
	TriggerSeen func(ctx context.Context, t *autoscalingv1alpha1.Tailoring, scaledObject string) (TriggerSeen, error)
	// OtherWriters adds to status.gitOps what else writes to the files that the
	// Tailoring changes. Nil means that nobody knows.
	OtherWriters func(context.Context, *autoscalingv1alpha1.Tailoring, *autoscalingv1alpha1.Atelier) error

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

// Clock returns the current time.
func (e *Engine) Clock() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// metricsSource returns where the usage of the target comes from.
func (e *Engine) metricsSource(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (metricsapi.Source, error) {
	if e.Metrics != nil {
		return e.Metrics(ctx, atelier)
	}
	return factory.New(ctx, e.Cluster, atelier, e.ControllerNamespace, factory.Options{
		// Without the Kubernetes API, ownership always comes from kube-state-metrics.
		OwnerJoinOnly: e.metricsOnly(),
	})
}

// checkStatusWritable returns an error when the store refuses status updates
// because of an unreadable analysisWindow in the spec, as Kubernetes
// before 1.33 does. Without a saved status every retry would analyze again,
// and open another pull request after the last one was closed.
func (e *Engine) checkStatusWritable(ctx context.Context, tailoring *autoscalingv1alpha1.Tailoring) error {
	if tailoring.Spec.AnalysisWindow == nil {
		return nil
	}
	if _, err := tailoring.Spec.AnalysisWindow.Parse(); err == nil {
		return nil
	}
	return e.Store.CheckStatus(ctx, tailoring)
}

// GetAtelier retrieves the Atelier configuration.
func GetAtelier(ctx context.Context, s store.Store) (*autoscalingv1alpha1.Atelier, error) {
	atelier, err := s.Atelier(ctx)
	if err != nil && !errors.Is(err, store.ErrNoAtelier) {
		return nil, fmt.Errorf("failed to list Ateliers: %w", err)
	}
	return atelier, err
}

// analysisInput resolves the settings of the analysis of tailoring.
// windowFallback says which analysis window could not be read, if any.
func (e *Engine) analysisInput(
	atelier *autoscalingv1alpha1.Atelier,
	tailoring *autoscalingv1alpha1.Tailoring,
	target *workload.Target,
	view *analysis.WorkloadView,
	profile resolvedFitProfile,
) (input analysis.Input, windowFallback string) {
	window, windowFallback := analysis.ConfiguredWindow(tailoring, atelier)
	safetyRails := e.rails(atelier, profile)
	if target.Definition != nil {
		safetyRails.RequireCPU()
	}

	return analysis.Input{
		Namespace:           tailoring.TargetNamespace(),
		Workload:            target.Metrics,
		View:                *view,
		Window:              window,
		ExcludeContainers:   tailoring.Spec.ExcludeContainers,
		Containers:          target.SizedContainers(),
		LastRuns:            target.LastRuns(),
		WriteBackType:       tailoring.Spec.WriteBack.Type,
		Strategy:            profile.strategy,
		Parameters:          profile.params,
		EnablePeakDetection: profile.enablePeakDetection,
		EnableNormalization: profile.enableNormalization,
		Policy:              e.recommendationPolicy(atelier, tailoring),
		SafetyRails:         safetyRails,
		MinChangePercent:    MinChangePercent(atelier),
		Profile:             profileOptions(tailoring, profile),
		Now:                 e.Clock,
	}, windowFallback
}
