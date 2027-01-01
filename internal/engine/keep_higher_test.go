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

package engine

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
)

func TestKeptInGit_WithoutGit(t *testing.T) {
	for name, tt := range map[string]struct {
		agent *writeback.AgentTarget
		want  string
	}{
		"pull requests":                        {want: "One stays."},
		"the agent applies the changes by now": {agent: &writeback.AgentTarget{}},
	} {
		t.Run(name, func(t *testing.T) {
			e := &Engine{EnableGitWriteBack: true, decided: &Decided{Agent: tt.agent}}
			tl := &autoscalingv1alpha1.Tailoring{}
			e.setCondition(tl, ConditionTypeHigherInGit, metav1.ConditionTrue, ReasonNotRunningYet, "One stays.")

			e.carryOut(t.Context(), tl, &collected{atelier: &autoscalingv1alpha1.Atelier{}}, &analyzed{},
				decision{status: metav1.ConditionTrue, reason: "Ready", message: "Recommendations calculated"}, logr.Discard())
			assert.Equal(t, tt.want, KeptInGit(tl))
		})
	}
}
