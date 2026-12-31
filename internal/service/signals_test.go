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
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestSummarizeSignals(t *testing.T) {
	signals := func(name string, throttled, ooms int32) autoscalingv1alpha1.ContainerSignals {
		return autoscalingv1alpha1.ContainerSignals{Name: name, CPUThrottledPercent: &throttled, OOMKills: &ooms}
	}
	unlimited := func(name string) autoscalingv1alpha1.ContainerSignals {
		s := signals(name, 0, 0)
		s.NoCPULimit = true
		return s
	}
	oomUnknown := signals("b", 0, 0)
	oomUnknown.OOMKills = nil
	atLeast := signals("b", 0, 1)
	atLeast.OOMKillsAtLeast = true
	tests := []struct {
		name       string
		containers []string
		signals    []autoscalingv1alpha1.ContainerSignals
		want       signalSummary
	}{
		{name: "no containers"},
		{name: "nothing known", containers: []string{"a"}, want: signalSummary{unknown: true}},
		{name: "not throttled", containers: []string{"a"}, signals: []autoscalingv1alpha1.ContainerSignals{signals("a", 0, 0)},
			want: signalSummary{oomKills: ptr.To[int32](0), maxThrottled: ptr.To[int32](0)}},
		{name: "no cpu limits", containers: []string{"a", "b"}, signals: []autoscalingv1alpha1.ContainerSignals{unlimited("a"), unlimited("b")},
			want: signalSummary{oomKills: ptr.To[int32](0), maxThrottled: ptr.To[int32](0), noCPULimit: true}},
		{name: "one cpu limit", containers: []string{"a", "b"}, signals: []autoscalingv1alpha1.ContainerSignals{unlimited("a"), signals("b", 7, 1)},
			want: signalSummary{oomKills: ptr.To[int32](1), maxThrottled: ptr.To[int32](7)}},
		{name: "one container without signals", containers: []string{"a", "b"}, signals: []autoscalingv1alpha1.ContainerSignals{unlimited("a")},
			want: signalSummary{oomKills: ptr.To[int32](0), maxThrottled: ptr.To[int32](0), unknown: true}},
		{name: "one signal unknown", containers: []string{"a", "b"}, signals: []autoscalingv1alpha1.ContainerSignals{signals("a", 41, 2), oomUnknown},
			want: signalSummary{oomKills: ptr.To[int32](2), maxThrottled: ptr.To[int32](41), unknown: true}},
		{name: "one minimum", containers: []string{"a", "b", "c"}, signals: []autoscalingv1alpha1.ContainerSignals{signals("a", 0, 2), atLeast, signals("c", 0, 0)},
			want: signalSummary{oomKills: ptr.To[int32](3), oomKillsAtLeast: true, maxThrottled: ptr.To[int32](0)}},
		{name: "several containers", containers: []string{"a", "b"}, signals: []autoscalingv1alpha1.ContainerSignals{signals("a", 7, 1), signals("b", 41, 2)},
			want: signalSummary{oomKills: ptr.To[int32](3), maxThrottled: ptr.To[int32](41)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &autoscalingv1alpha1.AnalysisResult{Signals: tt.signals}
			for _, name := range tt.containers {
				a.Containers = append(a.Containers, autoscalingv1alpha1.ContainerRecommendation{Name: name})
			}
			assert.Equal(t, tt.want, summarizeSignals(a))
		})
	}
}
