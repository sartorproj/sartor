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
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/store"
)

// onlyAtelier is a store with nothing else.
type onlyAtelier struct {
	store.Store
	atelier *autoscalingv1alpha1.Atelier
}

func (s onlyAtelier) Atelier(context.Context) (*autoscalingv1alpha1.Atelier, error) {
	return s.atelier, nil
}

// TestCompare_SeveralPullRequests has one from a controller and one from a server for
// the same workload.
func TestCompare_SeveralPullRequests(t *testing.T) {
	const controller, server = "sartor/" + wbAppNS + "/api", "sartor/a-server"
	for name, tt := range map[string]struct {
		branches []string // of pull requests 1, 2, ...
		closed   []int
		change   func(s *autoscalingv1alpha1.TailoringStatus, url func(number int) string)
		want     int
		state    autoscalingv1alpha1.PRState
	}{
		"both open":          {branches: []string{controller, server}, want: 2, state: autoscalingv1alpha1.PRStateOpen},
		"the older one open": {branches: []string{controller, server}, closed: []int{2}, want: 1, state: autoscalingv1alpha1.PRStateOpen},
		"both closed":        {branches: []string{server, controller}, closed: []int{1, 2}, want: 2, state: autoscalingv1alpha1.PRStateClosed},
		"one in the changes": {
			branches: []string{server, controller}, closed: []int{1, 2},
			change: func(s *autoscalingv1alpha1.TailoringStatus, url func(int) string) {
				s.Changes = []autoscalingv1alpha1.ChangeRecord{{Provider: "github", PRNumber: 2, PRUrl: url(2), State: provider.StateOpen}}
			},
			want: 1, state: autoscalingv1alpha1.PRStateClosed,
		},
		"the current one on another branch": {
			branches: []string{"elsewhere", controller}, closed: []int{1},
			change: func(s *autoscalingv1alpha1.TailoringStatus, url func(int) string) {
				s.PRNumber, s.PRUrl, s.PRState = 1, url(1), autoscalingv1alpha1.PRStateOpen
			},
			want: 2, state: autoscalingv1alpha1.PRStateOpen,
		},
		"the current one is gone": {
			branches: []string{controller},
			change: func(s *autoscalingv1alpha1.TailoringStatus, url func(int) string) {
				s.PRNumber, s.PRUrl, s.PRState = 9, url(9), autoscalingv1alpha1.PRStateClosed
			},
			want: 1, state: autoscalingv1alpha1.PRStateOpen,
		},
	} {
		t.Run(name, func(t *testing.T) {
			git := fakegit.New("main", nil)
			urls := map[int]string{}
			for _, branch := range tt.branches {
				pr, err := git.CreatePullRequest(t.Context(), provider.CreatePRRequest{Repository: "acme/gitops", HeadBranch: branch, BaseBranch: "main"})
				require.NoError(t, err)
				urls[pr.Number] = pr.URL
			}
			for _, number := range tt.closed {
				git.SetPRState(number, provider.StateClosed, false)
			}
			tracker := &PullRequestTracker{
				Store: onlyAtelier{atelier: wbAtelier("", "")},
				Secrets: fake.NewClientBuilder().WithObjects(&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "github-token", Namespace: wbControllerNS}, Data: map[string][]byte{"token": []byte("x")},
				}).Build(),
				ControllerNamespace: wbControllerNS, Pause: &MemoryPause{}, Now: func() time.Time { return time.Unix(1e9, 0) },
				NewGitProvider: func(provider.Config) (provider.Provider, error) { return git, nil },
			}
			tl := wbTailoring("130m")
			if tt.change != nil {
				tt.change(&tl.Status, func(number int) string { return urls[number] })
			}
			decisive, err := tracker.Compare(t.Context(), tl, Comparison{Cluster: "east", Branch: server})
			require.NoError(t, err)
			assert.True(t, decisive)
			assert.Equal(t, tt.want, tl.Status.PRNumber)
			assert.Equal(t, urls[tt.want], tl.Status.PRUrl)
			assert.Equal(t, tt.state, tl.Status.PRState)
			for _, c := range tl.Status.Changes {
				if c.PRNumber != tt.want {
					assert.Equal(t, provider.StateClosed, c.State)
				}
			}

			decisive, err = tracker.Compare(t.Context(), tl, Comparison{Cluster: "east", Branch: server})
			require.NoError(t, err)
			assert.False(t, decisive, "nothing new")
			assert.Equal(t, tt.want, tl.Status.PRNumber)
		})
	}
}
