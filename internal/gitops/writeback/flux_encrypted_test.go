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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// TestFluxRefusesEncryptedFiles: the file can be encrypted, or only the text in
// it that has the values.
func TestFluxRefusesEncryptedFiles(t *testing.T) {
	inText := func(example, file string) string {
		head, _, ok := strings.Cut(example, "|\n")
		require.True(t, ok)
		text := strings.TrimSuffix(sopsFile(t, file), "\n")
		return head + "|\n      " + strings.ReplaceAll(text, "\n", "\n      ") + "\n"
	}
	files := map[string][]string{
		"ConfigMap":     {inText(valuesExample, "values.yaml"), inText(valuesExample, "values-partly.yaml")},
		"Kustomization": {inText(patchesExample, "patch.yaml")},
	}
	for name, tt := range fluxCases {
		for _, content := range append(files[name], tt.file+"---\n"+sopsFile(t, "manifests.yaml")) {
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				req := baseRequest(tt.typ, correctionPath, "api.resources")
				tt.apply(&req)
				req.Updates = cpuUpdate("150m")
				p := fake.New("main", map[string]string{correctionPath: content})

				_, err := Apply(ctx, p, req)
				require.ErrorIs(t, err, writer.ErrEncrypted)
				assert.ErrorContains(t, err, correctionPath)
				assert.Zero(t, p.Commits())
				assert.Empty(t, p.PullRequests())

				p, req = openShrinking(t, tt.typ, tt.file, tt.apply)
				p.SetFile(req.Branch, correctionPath, content)
				commits := p.Commits()
				_, err = CorrectOpen(ctx, p, req, describe)
				require.ErrorIs(t, err, writer.ErrEncrypted)
				assert.Equal(t, commits, p.Commits())
				got, _ := p.File(req.Branch, correctionPath)
				assert.Equal(t, content, got)
			})
		}
	}
}

// TestFluxOtherTextsCanBeEncrypted: a text of the file that Sartor doesn't
// change is not a reason to refuse it.
func TestFluxOtherTextsCanBeEncrypted(t *testing.T) {
	other := "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: other\ndata:\n  secret.yaml: |\n    " +
		strings.ReplaceAll(strings.TrimSuffix(sopsFile(t, "values.yaml"), "\n"), "\n", "\n    ") + "\n"
	for name, tt := range fluxCases {
		if strings.HasPrefix(name, "helm") {
			continue
		}
		t.Run(name, func(t *testing.T) {
			req := baseRequest(tt.typ, correctionPath, "api.resources")
			tt.apply(&req)
			req.Updates = cpuUpdate("150m")
			p := fake.New("main", map[string]string{correctionPath: tt.file + other})
			_, err := Apply(context.Background(), p, req)
			require.NoError(t, err)
			got, _ := p.File(req.Branch, correctionPath)
			assert.Equal(t, strings.Replace(tt.file, "500m", "150m", 1)+other, got)
		})
	}
}
