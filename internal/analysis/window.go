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
	"fmt"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// ConfiguredWindow returns the analysis window of tailoring: its own, else the
// default of atelier, else DefaultWindow. A setting that can't be read counts
// as unset; fallback then says which and what is used instead.
func ConfiguredWindow(tailoring *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) (window time.Duration, fallback string) {
	unreadable := ""
	for _, s := range []struct {
		name  string
		value *autoscalingv1alpha1.Duration
	}{
		{"spec.analysisWindow", tailoring.Spec.AnalysisWindow},
		{"The Atelier's spec.defaultAnalysisWindow", atelier.Spec.DefaultAnalysisWindow},
	} {
		if s.value == nil {
			continue
		}
		d, err := s.value.Parse()
		if err == nil {
			return d, usedInstead(unreadable, d)
		}
		unreadable += fmt.Sprintf("%s %q is not a valid duration. ", s.name, string(*s.value))
	}
	return DefaultWindow, usedInstead(unreadable, DefaultWindow)
}

func usedInstead(unreadable string, d time.Duration) string {
	if unreadable == "" {
		return ""
	}
	return fmt.Sprintf("%sThe last %s were analyzed instead. Write durations in hours, for example 168h.", unreadable, spanText(d))
}
