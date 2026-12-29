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
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// upstreamCRDFiles returns the CRDs that "make upstream-crds" downloads, of the
// newest release of each operator.
func upstreamCRDFiles(t *testing.T) []string {
	t.Helper()
	const root = "../../.."
	data, err := os.ReadFile(filepath.Join(root, "hack/crds/sources.json"))
	require.NoError(t, err)
	var releases []struct {
		Preset, Ref string
		Fixed       bool
		Files       []struct{ Path string }
	}
	require.NoError(t, json.Unmarshal(data, &releases))
	var out []string
	for _, r := range releases {
		for _, f := range r.Files {
			file := filepath.Join(root, "bin/crds", r.Preset+"-"+r.Ref, path.Base(f.Path))
			if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) && os.Getenv("SARTOR_REQUIRE_UPSTREAM_CRDS") == "" {
				t.Skipf("%s is missing, run make upstream-crds", file)
			}
			if !r.Fixed {
				out = append(out, file)
			}
		}
	}
	return out
}

// TestUpdateDefined_Cluster changes every container of every preset kind in a
// file, and creates the result on an API server that has the operators' CRDs.
func TestUpdateDefined_Cluster(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("needs the envtest binaries in KUBEBUILDER_ASSETS")
	}
	files := upstreamCRDFiles(t)
	env := &envtest.Environment{CRDDirectoryPaths: files, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	require.NoError(t, err)
	defer func() { assert.NoError(t, env.Stop()) }()
	c, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	require.NoError(t, err)
	strict := client.WithFieldValidation(c, metav1.FieldValidationStrict)

	for _, s := range sampleUpdates(t) {
		id := s.target.Kind + "/" + s.target.Name + "/" + s.target.Component + "/" + s.update.ContainerName
		res, err := UpdateDefined([]byte(s.doc), s.target, []ResourceUpdate{s.update}, DefinedOptions{})
		require.NoError(t, err, id)
		f, err := parseYAMLFile(res.Content)
		require.NoError(t, err, id)
		root, err := f.rootMapping(0)
		require.NoError(t, err, id)
		obj, err := toObject(root)
		require.NoError(t, err, id)
		obj.SetNamespace("default")
		if !assert.NoError(t, strict.Create(t.Context(), obj, client.DryRunAll), "%s\n%s", id, res.Content) {
			continue
		}

		// Nothing that the update set was dropped or replaced by a default.
		views, err := s.target.Definition.View(obj)
		require.NoError(t, err, id)
		found := false
		for _, v := range views {
			for _, ct := range v.Containers {
				if (s.target.Component == "" || v.Name == s.target.Component) && ct.Name == s.update.ContainerName {
					found = true
					assert.True(t, sameValues(s.update, updateOf(ct.Name, ct.Resources)), id)
				}
			}
		}
		assert.True(t, found, id)
	}
}
