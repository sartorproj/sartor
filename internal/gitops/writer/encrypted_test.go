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

package writer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/sartorproj/sartor/internal/targetkind"
)

func sopsFile(t *testing.T, name string) []byte {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", "sops", name))
	require.NoError(t, err)
	return content
}

func TestEncryptedFilesAreRefused(t *testing.T) {
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	deployment := ManifestTarget{Kind: "Deployment", Name: "api"}
	search := ManifestTarget{
		Kind: "Elasticsearch", Name: "search", Component: "hot",
		Definition: kinds.Lookup(schema.GroupKind{Group: "elasticsearch.k8s.elastic.co", Kind: "Elasticsearch"}),
	}
	require.NotNil(t, search.Definition)
	api := []ResourceUpdate{{ContainerName: "api", Requests: &ResourceValues{CPU: qty("250m")}}}
	elasticsearch := []ResourceUpdate{{ContainerName: "elasticsearch", Requests: &ResourceValues{CPU: qty("250m")}}}

	helm := func(content []byte) error {
		_, err := NewHelmWriter().UpdateValues(content, api, "api.resources")
		return err
	}
	helmContainers := func(content []byte) error {
		_, err := NewHelmWriter().UpdateValuesMultiContainer(content, api, map[string]string{"api": "api.resources"})
		return err
	}
	readHelm := func(content []byte) error {
		_, err := ReadHelmValues(content, "api.resources")
		return err
	}
	raw := func(content []byte) error {
		_, err := NewRawWriter().Update(content, deployment, api, RawOptions{})
		return err
	}
	kustomize := func(content []byte) error {
		_, _, err := NewKustomizeWriter().UpdateExistingPatchFor(content, deployment, api, false)
		return err
	}
	readContainers := func(content []byte) error {
		_, err := ReadContainers(content, deployment)
		return err
	}
	defined := func(content []byte) error {
		_, err := UpdateDefined(content, search, elasticsearch, DefinedOptions{})
		return err
	}
	definedPatch := func(content []byte) error {
		_, err := UpdateDefined(content, search, elasticsearch, DefinedOptions{Patch: true})
		return err
	}
	kustomization := func(content []byte) error {
		_, err := NewKustomizeWriter().UpdateKustomization(content, KustomizationEntry{PatchPath: "api.yaml"})
		return err
	}

	for _, tt := range []struct {
		name, file string
		run        func([]byte) error
	}{
		{"every value", "values.yaml", helm},
		{"JSON", "values.json", helm},
		{"another value", "values-partly.yaml", helm},
		{"checksum of the encrypted values only", "values-mac-only.yaml", helm},
		{"only the checksum", "values-nothing-encrypted.yaml", helm},
		{"several Helm containers", "values-partly.yaml", helmContainers},
		{"read Helm values", "values-partly.yaml", readHelm},
		{"raw, another document", "manifests.yaml", raw},
		{"custom resource, another document", "manifests.yaml", defined},
		{"custom resource patch, another document", "manifests.yaml", definedPatch},
		{"read containers", "manifests.yaml", readContainers},
		{"kustomize", "patch.yaml", kustomize},
		{"kustomization", "patch.yaml", kustomization},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.ErrorIs(t, tt.run(sopsFile(t, tt.file)), ErrEncrypted)
		})
	}
}

// TestFilesThatOnlyLookEncrypted: values that mention SOPS or use a similar
// format are no reason to refuse a file.
func TestFilesThatOnlyLookEncrypted(t *testing.T) {
	const resources = `
api:
  resources:
    requests:
      cpu: 100m
`
	const value = "ENC[AES256_GCM,data:ZXhhbXBsZQ==,iv:aXY=,tag:dGFn,type:str]"
	for name, content := range map[string]string{
		"settings of a chart named sops": "sops:\n  enabled: true\n  version: 3.13.3\n  mac: aa:bb:cc:dd:ee:ff\n",
		"a comment":                      "# " + value + "\npassword: example\n",
		"part of a text":                 "help: 'Encrypted values look like " + value + "'\n",
		"text after the value":           "example: '" + value + " and more'\n",
		"an encrypted file as text":      "files:\n  secret.yaml: |\n    password: " + value + "\n    sops:\n      mac: " + value + "\n",
		"another tool":                   "password: ENC[PKCS7,ZXhhbXBsZQ==]\n",
		"no algorithm":                   "list: ENC[a,b]\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := NewHelmWriter().UpdateValues([]byte(content+resources), []ResourceUpdate{{
				ContainerName: "api", Requests: &ResourceValues{CPU: qty("250m")},
			}}, "api.resources")
			require.NoError(t, err)
			assert.Equal(t, content+`
api:
  resources:
    requests:
      cpu: 250m
`, string(got))
		})
	}
}
