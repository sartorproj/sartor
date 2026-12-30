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
	"fmt"
	"slices"
	"strings"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
)

// RecordPRMessage reports a problem that did not stop the write-back in
// status.prMessage. Labels are only added when a pull request is opened, so
// the message stays until the labels are on it or a new pull request opens.
func RecordPRMessage(tailoring *autoscalingv1alpha1.Tailoring, req writeback.Request, result *writeback.Result) {
	pr := result.PR
	if pr == nil {
		return
	}
	missing := func(label string) bool {
		// Label names ignore case on GitHub, and nothing is lost where they do not.
		return !slices.ContainsFunc(pr.Labels, func(l string) bool { return strings.EqualFold(l, label) })
	}
	switch {
	case pr.Warning != "":
		tailoring.Status.PRMessage = fmt.Sprintf("%s was opened, but Sartor %s",
			provider.Sentence(provider.WordingFor(req.Provider).Numbered(pr.Number)), pr.Warning)
	case result.Outcome == writeback.OutcomeCreated || !slices.ContainsFunc(req.Labels, missing):
		tailoring.Status.PRMessage = ""
	}
}
