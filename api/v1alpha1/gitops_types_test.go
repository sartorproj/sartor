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

package v1alpha1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func exampleGitOps() *GitOpsStatus {
	yes, no := true, false
	return &GitOpsStatus{
		Owners: []GitOpsOwner{
			{Tool: GitOpsToolFlux, Kind: "HelmRelease", Namespace: "apps", Name: "web", Suspended: &yes, Ready: &no},
			{Tool: GitOpsToolArgoCD, Kind: "Application", Name: "shop"},
		},
		Warnings: []GitOpsWarning{{Reason: GitOpsSuspended, Message: "example"}},
		Note:     "example",
	}
}

func TestGitOpsStatus_JSON(t *testing.T) {
	data, err := json.Marshal(exampleGitOps())
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"owners": [
			{"tool": "flux", "kind": "HelmRelease", "namespace": "apps", "name": "web", "suspended": true, "ready": false},
			{"tool": "argocd", "kind": "Application", "name": "shop"}
		],
		"warnings": [{"reason": "Suspended", "message": "example"}],
		"note": "example"
	}`, string(data))

	data, err = json.Marshal(GitOpsStatus{Owners: []GitOpsOwner{}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"owners": []}`, string(data), "none found differs from not checked")
}

// TestGitOpsStatus_DeepCopy checks that a copied status shares nothing with the
// original, which can be in the cache of the controller.
func TestGitOpsStatus_DeepCopy(t *testing.T) {
	original := &TailoringStatus{GitOps: exampleGitOps()}
	copied := original.DeepCopy()
	require.Equal(t, original, copied)

	*copied.GitOps.Owners[0].Suspended = false
	*copied.GitOps.Owners[0].Ready = true
	copied.GitOps.Owners[1].Name = "changed"
	copied.GitOps.Warnings[0].Message = "changed"
	assert.Equal(t, exampleGitOps(), original.GitOps)

	owner, warning := &original.GitOps.Owners[0], &original.GitOps.Warnings[0]
	assert.Equal(t, original.GitOps, original.GitOps.DeepCopy())
	assert.Equal(t, owner, owner.DeepCopy())
	assert.Equal(t, warning, warning.DeepCopy())
	assert.Nil(t, (*GitOpsStatus)(nil).DeepCopy())
	assert.Nil(t, (*GitOpsOwner)(nil).DeepCopy())
	assert.Nil(t, (*GitOpsWarning)(nil).DeepCopy())
}

func TestFluxConfig_DeepCopy(t *testing.T) {
	original := &AtelierSpec{Flux: &FluxConfig{Enabled: true}}
	copied := original.DeepCopy()
	require.Equal(t, original, copied)
	copied.Flux.Enabled = false
	assert.True(t, original.Flux.Enabled)
	assert.Equal(t, original.Flux, original.Flux.DeepCopy())
	assert.Nil(t, (*FluxConfig)(nil).DeepCopy())
}
