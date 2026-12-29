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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestConfiguredWindow(t *testing.T) {
	const hint = " Write durations in hours, for example 168h."
	for name, tt := range map[string]struct {
		own, fallback string
		want          time.Duration
		message       string
	}{
		"own":              {"1h30m", "24h", 90 * time.Minute, ""},
		"Atelier default":  {"", "24h", 24 * time.Hour, ""},
		"none":             {"", "", DefaultWindow, ""},
		"own unreadable":   {"14d", "336h", 336 * time.Hour, `spec.analysisWindow "14d" is not a valid duration. The last 14 days were analyzed instead.` + hint},
		"other unreadable": {"24h", "7d", 24 * time.Hour, ""},
		"default unreadable": {"", "7d", DefaultWindow,
			`The Atelier's spec.defaultAnalysisWindow "7d" is not a valid duration. The last 7 days were analyzed instead.` + hint},
		"both unreadable": {"7d", "2w", DefaultWindow,
			`spec.analysisWindow "7d" is not a valid duration. The Atelier's spec.defaultAnalysisWindow "2w" is not a valid duration. The last 7 days were analyzed instead.` + hint},
	} {
		t.Run(name, func(t *testing.T) {
			tailoring, atelier := &autoscalingv1alpha1.Tailoring{}, &autoscalingv1alpha1.Atelier{}
			if tt.own != "" {
				tailoring.Spec.AnalysisWindow = ptr.To(autoscalingv1alpha1.Duration(tt.own))
			}
			if tt.fallback != "" {
				atelier.Spec.DefaultAnalysisWindow = ptr.To(autoscalingv1alpha1.Duration(tt.fallback))
			}
			window, message := ConfiguredWindow(tailoring, atelier)
			assert.Equal(t, tt.want, window)
			assert.Equal(t, tt.message, message)
		})
	}
}
