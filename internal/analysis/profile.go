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

package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/pattern"
	"github.com/sartorproj/sartor/internal/recommender/policy"
)

// ParamMaxChangePercent limits how far one analysis may move a value. It is
// the user's choice, not a property of the usage pattern.
const ParamMaxChangePercent = "maxChangePercent"

// DefaultMaxChangePercent is how far one pull request moves a value when nothing
// sets maxChangePercent.
const DefaultMaxChangePercent = 50

// ChangeLimitOrigin is what a ChangeLimit was chosen with.
type ChangeLimitOrigin int

const (
	// LimitFromDefault is DefaultMaxChangePercent. Like LimitFromAtelier, nobody
	// chose it for the workload.
	LimitFromDefault ChangeLimitOrigin = iota
	LimitFromAtelier
	LimitFromParameters
	LimitFromGuardrail
)

// ChangeLimit is how far one change moves a value, in percent. 0 keeps values that
// are sized from usage, and doesn't limit what is written.
type ChangeLimit struct {
	Percent float64
	From    ChangeLimitOrigin
}

// Chosen reports whether somebody chose the limit for the workload.
func (l ChangeLimit) Chosen() bool {
	return l.From == LimitFromParameters || l.From == LimitFromGuardrail
}

// LimitChange decides the limit of a workload. The stricter one of the parameters of
// its strategy and the guardrail counts, and that of the Atelier only without both.
// Any of them can be nil.
func LimitChange(parameters map[string]any, guardrail *int32, atelier *autoscalingv1alpha1.Atelier) ChangeLimit {
	percent, ok := parameters[ParamMaxChangePercent].(float64)
	ok = ok && percent >= 0
	switch {
	case guardrail != nil && (!ok || percent == 0 || percent >= float64(*guardrail)):
		return ChangeLimit{float64(*guardrail), LimitFromGuardrail}
	case ok:
		return ChangeLimit{percent, LimitFromParameters}
	case atelier != nil && atelier.Spec.PRSettings != nil && atelier.Spec.PRSettings.MaxChangePercent != nil:
		return ChangeLimit{float64(*atelier.Spec.PRSettings.MaxChangePercent), LimitFromAtelier}
	}
	return ChangeLimit{DefaultMaxChangePercent, LimitFromDefault}
}

// ProfileOptions turns on the recommendation of strategy settings.
type ProfileOptions struct {
	// Auto sizes the workload with the recommended settings when their
	// confidence is at least MinConfidence and Previous agrees with them.
	Auto          bool
	MinConfidence int32
	// Previous is the recommendation of the previous analysis; nil without one.
	Previous *autoscalingv1alpha1.ProfileRecommendation
}

// recommendProfile classifies the usage of the workload and returns the
// strategy settings that suit it. In auto mode it also replaces the settings
// of in with them, and with nothing else: the guards and floors that follow
// apply to every strategy.
func recommendProfile(
	ctx context.Context,
	in *Input,
	metrics []metricsapi.ContainerMetrics,
	safety *safetyState,
	history *historyReader,
	logger logr.Logger,
) *autoscalingv1alpha1.ProfileRecommendation {
	opts := in.Profile
	if opts == nil {
		return nil
	}

	patternIn := pattern.Input{Containers: safety.patternContainers(metrics, in.View.Current)}
	if in.Workload.Kind != metricsapi.KindDaemonSet {
		patternIn.HPAs = horizontalAutoscalers(&in.View)
	}
	// OOM kills, throttling and autoscalers decide without the history, which
	// is expensive to read.
	class := pattern.Classify(patternIn)
	if class.Pattern == pattern.Unknown && len(patternIn.Containers) > 0 {
		usage := history.read(ctx, min(in.Window, pattern.MaxWindow), pattern.SampleInterval, logger)
		for i := range patternIn.Containers {
			c := &patternIn.Containers[i]
			c.CPU, c.Memory = usage[c.Name].CPU, usage[c.Name].Memory
		}
		class = pattern.Classify(patternIn)
	}

	out := &autoscalingv1alpha1.ProfileRecommendation{
		Pattern:     string(class.Pattern),
		Confidence:  class.Confidence,
		Reason:      class.Reason,
		EvaluatedAt: metav1.NewTime(in.Now()),
	}
	for _, e := range class.Evidence {
		out.Evidence = append(out.Evidence, autoscalingv1alpha1.PatternEvidence{Key: e.Key, Label: e.Label, Value: e.Value})
	}

	// An unknown pattern is no reason to change anything.
	if class.Pattern == pattern.Unknown {
		out.Strategy, out.Parameters, out.MatchesActive = in.Strategy, rawParameters(in.Parameters), true
		return out
	}
	profile := class.Pattern.Profile()
	parameters := maps.Clone(profile.Parameters)
	if v, ok := in.Parameters[ParamMaxChangePercent]; ok {
		parameters[ParamMaxChangePercent] = v
	}
	out.Strategy, out.Parameters = profile.Strategy, rawParameters(parameters)
	out.MatchesActive = profile.Matches(in.Strategy, in.Parameters)
	if opts.Auto && !out.MatchesActive && class.Confidence >= opts.MinConfidence && agrees(opts.Previous, profile) {
		in.Strategy, in.Parameters = profile.Strategy, parameters
		in.EnablePeakDetection, in.EnableNormalization = false, false
		out.MatchesActive, out.Applied = true, true
	}
	return out
}

// agrees reports whether the previous analysis recommended profile too.
func agrees(previous *autoscalingv1alpha1.ProfileRecommendation, profile pattern.Profile) bool {
	if previous == nil || previous.Pattern == string(pattern.Unknown) {
		return false
	}
	return reflect.DeepEqual(pattern.Pattern(previous.Pattern).Profile(), profile)
}

func rawParameters(parameters map[string]interface{}) *runtime.RawExtension {
	if len(parameters) == 0 {
		return nil
	}
	raw, err := json.Marshal(parameters)
	if err != nil {
		return nil
	}
	return &runtime.RawExtension{Raw: raw}
}

// patternContainers returns the measured containers of the workload with
// their signals. Containers injected into the pods are not sized, so they do
// not count.
func (st *safetyState) patternContainers(metrics []metricsapi.ContainerMetrics,
	current map[string]autoscalingv1alpha1.ResourceRequirements) []pattern.Container {
	var out []pattern.Container
	for _, m := range metrics {
		name := m.ContainerName
		if _, ok := current[name]; !ok {
			continue
		}
		s := st.signals[name]
		c := pattern.Container{Name: name, OOMKills: s.OOMKills, OOMKillsAtLeast: s.OOMKillsAtLeast}
		if p := throttledPercent(s); p != nil {
			v := float64(*p)
			c.ThrottledPercent = &v
		}
		// Throttling that ended with the cpu limit still cut off the usage
		// the pattern is judged by.
		if p, ok := st.throttledBefore[name]; ok && p >= policy.ThrottledPercent {
			v := float64(p)
			c.ThrottledPercent = &v
		}
		// The OOM kill of the last termination is not counted.
		if slices.Contains(st.oomKilled, name) && (c.OOMKills == nil || *c.OOMKills == 0) {
			once := int32(1)
			c.OOMKills = &once
		}
		out = append(out, c)
	}
	return out
}

// historyReader reads the usage history once per window and step, because the
// pattern and the strategy usually need the same one.
type historyReader struct {
	src  metricsapi.Source
	in   *Input
	seen map[historyRange]map[string]metricsapi.ContainerHistory
}

type historyRange struct{ window, step time.Duration }

// read returns the history by container. It is empty when the query fails:
// strategies then fall back to the percentiles and the pattern is unknown, so
// a failed query does not fail the analysis.
func (r *historyReader) read(ctx context.Context, window, step time.Duration, logger logr.Logger) map[string]metricsapi.ContainerHistory {
	key := historyRange{window, step}
	if h, ok := r.seen[key]; ok {
		return h
	}
	h, err := r.src.GetContainerHistory(ctx, r.in.Namespace, r.in.Workload, window, step)
	if err != nil {
		h = nil
		if !errors.Is(err, metricsapi.ErrNotSupported) {
			logger.Error(err, "Failed to get usage history")
		}
	}
	if r.seen == nil {
		r.seen = map[historyRange]map[string]metricsapi.ContainerHistory{}
	}
	r.seen[key] = h
	return h
}
