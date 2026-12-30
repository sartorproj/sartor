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

package writeback

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

func sopsFile(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("..", "writer", "testdata", "sops", name))
	require.NoError(t, err)
	return string(content)
}

func TestApplyRefusesEncryptedFiles(t *testing.T) {
	const path = "apps/api/file.yaml"
	definedAt := func(typ autoscalingv1alpha1.WriteBackType) Request {
		req := definedRequest(t, typ, "")
		req.Path = path
		return req
	}
	for _, tt := range []struct {
		name, file string
		req        Request
	}{
		{"helm", "values.yaml", baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, path, "api.resources")},
		{"helm, resources are readable", "values-partly.yaml", baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, path, "api.resources")},
		{"raw", "manifests.yaml", baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, path, "")},
		{"kustomize", "patch.yaml", baseRequest(autoscalingv1alpha1.WriteBackTypeKustomize, path, "")},
		{"custom resource, raw", "manifests.yaml", definedAt(autoscalingv1alpha1.WriteBackTypeRaw)},
		{"custom resource, kustomize", "manifests.yaml", definedAt(autoscalingv1alpha1.WriteBackTypeKustomize)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.req.Updates == nil {
				tt.req.Updates = cpuUpdate("150m")
			}
			content := sopsFile(t, tt.file)
			p := fake.New("main", map[string]string{path: content})

			_, err := Apply(context.Background(), p, tt.req)
			require.ErrorIs(t, err, writer.ErrEncrypted)
			assert.ErrorContains(t, err, path)
			assert.Zero(t, p.Commits())
			assert.Zero(t, p.CallCount("ResetBranch"), "no branch is created")
			assert.Empty(t, p.PullRequests())
			got, _ := p.File("main", path)
			assert.Equal(t, content, got)
		})
	}
}

// TestOpenPullRequestOfEncryptedFile: the file of an open pull request can be
// encrypted later, or an earlier version of Sartor changed an encrypted file.
func TestOpenPullRequestOfEncryptedFile(t *testing.T) {
	for typ, file := range map[autoscalingv1alpha1.WriteBackType]string{
		autoscalingv1alpha1.WriteBackTypeHelm:      "values-partly.yaml",
		autoscalingv1alpha1.WriteBackTypeRaw:       "manifests.yaml",
		autoscalingv1alpha1.WriteBackTypeKustomize: "patch.yaml",
	} {
		t.Run(string(typ), func(t *testing.T) {
			content := rawExample
			if typ == autoscalingv1alpha1.WriteBackTypeHelm {
				content = helmExample
			}
			p, req := openShrinking(t, typ, content)
			p.SetFile(req.Branch, correctionPath, sopsFile(t, file))
			commits := p.Commits()

			_, err := CorrectOpen(context.Background(), p, req, describe)
			require.ErrorIs(t, err, writer.ErrEncrypted)
			req.Updates = cpuUpdate("150m")
			_, err = Apply(context.Background(), p, req)
			require.ErrorIs(t, err, writer.ErrEncrypted)

			assert.Equal(t, commits, p.Commits())
			got, _ := p.File(req.Branch, correctionPath)
			assert.Equal(t, sopsFile(t, file), got)
		})
	}
}
