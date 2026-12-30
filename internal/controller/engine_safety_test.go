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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
)

func TestSetProvisioning(t *testing.T) {
	yes, no := true, false
	for under, want := range map[*bool]metav1.ConditionStatus{nil: metav1.ConditionUnknown, &no: metav1.ConditionFalse, &yes: metav1.ConditionTrue} {
		tl := &autoscalingv1alpha1.Tailoring{}
		(&Engine{}).setProvisioning(tl, analysis.Provisioning{
			State: autoscalingv1alpha1.ProvisioningOver, Under: under, Reason: "Example", Message: "example",
		})
		assert.Equal(t, autoscalingv1alpha1.ProvisioningOver, tl.Status.Provisioning)
		c := meta.FindStatusCondition(tl.Status.Conditions, ConditionTypeUnderProvisioned)
		require.NotNil(t, c)
		assert.Equal(t, want, c.Status)
	}
}
