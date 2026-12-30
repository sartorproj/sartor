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

package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestSummarizeTailoring_GitOps(t *testing.T) {
	summary := func(tl *autoscalingv1alpha1.Tailoring) map[string]any {
		data, err := json.Marshal(summarizeTailoring(tl))
		require.NoError(t, err)
		var out map[string]any
		require.NoError(t, json.Unmarshal(data, &out))
		return out
	}
	tl := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps"}}
	got := summary(tl)
	assert.NotContains(t, got, "gitOps", "not checked")
	assert.NotContains(t, got, "gitProvider")
	assert.Nil(t, pullRequestOf(tl))

	tl.Status.GitOps = &autoscalingv1alpha1.GitOpsStatus{Owners: []autoscalingv1alpha1.GitOpsOwner{}}
	tl.Status.PRNumber, tl.Status.PRUrl = 12, "https://gitlab.example/shop/deploy/-/merge_requests/12"
	tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{
		{Provider: "github", PRNumber: 12, PRUrl: "https://github.example/shop/deploy/pull/12"},
		{Provider: "gitlab", PRNumber: 12, PRUrl: tl.Status.PRUrl},
	}
	got = summary(tl)
	assert.Equal(t, map[string]any{"owners": []any{}}, got["gitOps"], "checked, none found")
	assert.Equal(t, "gitlab", got["gitProvider"])
	assert.Equal(t, "gitlab", pullRequestOf(tl).Provider)

	tl.Status.Changes = nil
	assert.NotContains(t, summary(tl), "gitProvider", "not known")
}
