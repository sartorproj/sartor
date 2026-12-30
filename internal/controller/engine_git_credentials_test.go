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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

func TestNewGitProviderDefaultFactory(t *testing.T) {
	token := map[string]string{"token": "example-token"}
	tests := []struct {
		name    string
		mutate  func(*autoscalingv1alpha1.GitProviderConfig)
		secret  map[string]string
		want    string
		wantErr string
	}{
		{name: "github", secret: token, want: provider.TypeGitHub},
		{name: "gitlab", secret: token, mutate: func(c *autoscalingv1alpha1.GitProviderConfig) { c.Type = autoscalingv1alpha1.GitProviderGitLab },
			want: provider.TypeGitLab},
		{name: "gitlab without a token", mutate: func(c *autoscalingv1alpha1.GitProviderConfig) { c.Type = autoscalingv1alpha1.GitProviderGitLab },
			wantErr: "git provider secret " + wbControllerNS + "/github-token: "},
		{name: "bitbucket", secret: token, mutate: func(c *autoscalingv1alpha1.GitProviderConfig) { c.Type = autoscalingv1alpha1.GitProviderBitbucket },
			wantErr: `git provider "bitbucket" is not supported yet (only github and gitlab)`},
		{name: "no secretRef", secret: token, mutate: func(c *autoscalingv1alpha1.GitProviderConfig) { c.SecretRef.Name = "" },
			wantErr: "gitProvider.secretRef.name is required"},
		{name: "missing Secret", secret: token, mutate: func(c *autoscalingv1alpha1.GitProviderConfig) { c.SecretRef.Name = "other" },
			wantErr: "failed to get Git provider secret " + wbControllerNS + "/other: "},
		{name: "empty Secret",
			wantErr: "git provider secret " + wbControllerNS + "/github-token: GitHub authentication requires a token, or appId, installationId and privateKey"},
		{name: "invalid app ID", secret: map[string]string{"appId": "x"},
			wantErr: "git provider secret " + wbControllerNS + "/github-token: invalid appId: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			atelier := wbAtelier("http://unused", "")
			if tt.mutate != nil {
				tt.mutate(&atelier.Spec.GitProvider)
			}
			c := fake.NewClientBuilder().WithScheme(wbScheme(t)).WithObjects(gitSecret(tt.secret)).Build()
			p, err := newGitProvider(context.Background(), c, atelier, wbControllerNS, nil)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, p)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, p.Name())
		})
	}
}

func TestWriteBackRepositoryFollowsTheProviderType(t *testing.T) {
	tests := []struct {
		name, repository string
		typ              autoscalingv1alpha1.GitProviderType
		baseURL          string
		want, wantErr    string
	}{
		{name: "github", repository: "git@github.com:acme/gitops.git", typ: autoscalingv1alpha1.GitProviderGitHub, want: "acme/gitops"},
		{name: "nested on github", repository: "acme/platform/gitops", typ: autoscalingv1alpha1.GitProviderGitHub, wantErr: "expected owner/repo"},
		{name: "nested on gitlab", repository: "https://gitlab.example.com/acme/platform/gitops", typ: autoscalingv1alpha1.GitProviderGitLab,
			baseURL: "https://gitlab.example.com", want: "acme/platform/gitops"},
		{name: "foreign host", repository: "https://gitlab.com/acme/gitops", typ: autoscalingv1alpha1.GitProviderGitHub,
			wantErr: "the repository is on gitlab.com, but the Git provider is configured for github.com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			atelier := wbAtelier("http://unused", "")
			atelier.Spec.GitProvider.Type, atelier.Spec.GitProvider.BaseURL = tt.typ, tt.baseURL
			tl := wbTailoring("130m")
			tl.Spec.WriteBack.Repository = tt.repository
			req, err := buildWriteBackRequest(tl, atelier)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, req.Repository)
		})
	}
}
