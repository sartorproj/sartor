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

package policy

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestWrittenOnly(t *testing.T) {
	q := new(resource.MustParse("58Mi"))
	const kills = "The container was OOM-killed: the memory request and limit are never lowered below the current values"
	for name, tt := range map[string]struct {
		guard          autoscalingv1alpha1.GuardKind
		message        string
		request, limit *resource.Quantity
		want           string
	}{
		"both":          {autoscalingv1alpha1.GuardOOMHistory, kills + " and were raised to 58Mi and 58Mi.", q, q, kills + ". This change sets the request to 58Mi and the limit to 58Mi."},
		"only request":  {autoscalingv1alpha1.GuardOOMHistory, kills + " and were raised to 58Mi and 58Mi.", q, nil, kills + ". This change sets the request to 58Mi."},
		"only limit":    {autoscalingv1alpha1.GuardOOMHistory, kills + " and were raised to 58Mi and 58Mi.", nil, q, kills + ". This change sets the limit to 58Mi."},
		"neither":       {autoscalingv1alpha1.GuardOOMHistory, kills + " and were raised to 58Mi and 58Mi.", nil, nil, ""},
		"other limit":   {autoscalingv1alpha1.GuardObservedPeak, "The memory limit was raised from 1Mi to 2Mi, the peak.", q, nil, ""},
		"written limit": {autoscalingv1alpha1.GuardObservedPeak, "The memory limit was raised from 1Mi to 2Mi, the peak.", nil, q, "The memory limit was raised from 1Mi to 2Mi, the peak."},
		"other request": {autoscalingv1alpha1.GuardNodeAllocatable, "The memory request was lowered from 2Mi to 1Mi, the node.", nil, q, ""},
	} {
		t.Run(name, func(t *testing.T) {
			g := autoscalingv1alpha1.AppliedGuard{Guard: tt.guard, Resource: ResourceMemory, Clamped: true, Message: tt.message}
			assert.Equal(t, tt.want, WrittenOnly(g, tt.request, tt.limit))
		})
	}

	capped := "x needs a memory limit of at least 2Gi" + limitRaised + "1Gi to 2Gi."
	assert.False(t, WarnsAboutWritten(capped, q, nil))
	assert.True(t, WarnsAboutWritten(capped, nil, q))
	tooLarge := "The memory request 2Gi" + requestLowered + "1Gi."
	assert.False(t, WarnsAboutWritten(tooLarge, nil, q))
	assert.True(t, WarnsAboutWritten(tooLarge, q, nil))
}
