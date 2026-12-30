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

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// Numbers are per repository, so after a change of the provider an old pull
// request can have the number of a new merge request.
func TestSameNumberOfTwoProviders(t *testing.T) {
	const github, gitlab = "https://github.com/example/apps/pull/7", "https://gitlab.com/example/apps/-/merge_requests/7"
	s := &autoscalingv1alpha1.TailoringStatus{
		PRNumber: 7,
		Changes: []autoscalingv1alpha1.ChangeRecord{
			{Provider: provider.TypeGitLab, PRNumber: 7, PRUrl: gitlab},
			{Provider: provider.TypeGitHub, PRNumber: 7, PRUrl: github},
		},
	}
	for url, want := range map[string]struct{ provider, name string }{
		github: {provider.TypeGitHub, "Pull request " + github},
		gitlab: {provider.TypeGitLab, "Merge request " + gitlab},
	} {
		s.PRUrl = url
		c := findChange(s.Changes, s.PRNumber, s.PRUrl)
		require.NotNil(t, c)
		assert.Equal(t, want.provider, c.Provider)
		assert.Equal(t, want.name, PullRequestName(s))
	}
}
