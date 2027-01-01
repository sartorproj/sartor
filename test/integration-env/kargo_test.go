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

package integrationenv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/api/v1alpha1"
)

const (
	kargoProject = "example-project"
	kargoImage   = "test-host.integration-env:18443/example/api"
	// registryAddress is separate, because Kargo reads registries only with TLS.
	registryAddress = ":18443"
)

// Without replicas, because the nodes can't pull from the registry of the test.
const exampleDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: example-api
spec:
  replicas: 0
  selector:
    matchLabels: {app: example-api}
  template:
    metadata:
      labels: {app: example-api}
    spec:
      containers:
      - name: api
        image: test-host.integration-env:18443/example/api:1.0.0
`

func kargoGVK(kind string) schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "kargo.akuity.io", Version: "v1alpha1", Kind: kind}
}

// TestKargo promotes a new image through Git and Argo CD, and reads the fields
// that tell which version runs in which stage.
func TestKargo(t *testing.T) {
	c := cluster(t)
	repo := gitServer(t)
	digests := imageRegistry(t, "1.0.0", "1.1.0", "2.0.0")
	applyFile(t, c, "kargo/resources.yaml")

	stage := func(ctx context.Context, name string) (*unstructured.Unstructured, error) {
		s := &unstructured.Unstructured{}
		s.SetGroupVersionKind(kargoGVK("Stage"))
		return s, c.Get(ctx, client.ObjectKey{Namespace: kargoProject, Name: name}, s)
	}
	finished := func(name, phase string) *unstructured.Unstructured {
		var found *unstructured.Unstructured
		eventually(t, "the promotion of "+name+" is "+phase, 5*time.Minute, func(ctx context.Context) (err error) {
			if found, err = stage(ctx, name); err != nil {
				return err
			}
			got, _, _ := unstructured.NestedString(found.Object, "status", "lastPromotion", "status", "phase")
			if got != phase {
				status, _, _ := unstructured.NestedMap(found.Object, "status")
				return fmt.Errorf("phase %q in %v", got, status)
			}
			return nil
		})
		return found
	}

	good := finished("test", "Succeeded")
	eventually(t, "the stage is healthy", 3*time.Minute, func(ctx context.Context) (err error) {
		if good, err = stage(ctx, "test"); err != nil {
			return err
		}
		if health, _, _ := unstructured.NestedString(good.Object, "status", "health", "status"); health != "Healthy" {
			return fmt.Errorf("health %q", health)
		}
		return nil
	})
	assert.JSONEq(t, `[{"name": "example-api-test", "namespace": "argocd"}]`, good.GetAnnotations()["kargo.akuity.io/argocd-context"],
		"the stage names the Applications it promotes")
	history, _, err := unstructured.NestedSlice(good.Object, "status", "freightHistory")
	require.NoError(t, err)
	assert.Len(t, history, 1)
	summary, _, _ := unstructured.NestedString(good.Object, "status", "freightSummary")
	assert.NotEmpty(t, summary)

	name, _, _ := unstructured.NestedString(good.Object, "status", "lastPromotion", "name")
	promotion := &unstructured.Unstructured{}
	promotion.SetGroupVersionKind(kargoGVK("Promotion"))
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: kargoProject, Name: name}, promotion))
	for _, path := range [][]string{{"spec", "stage"}, {"spec", "freight"}, {"status", "startedAt"}, {"status", "finishedAt"}} {
		value, _, _ := unstructured.NestedString(promotion.Object, path...)
		assert.NotEmpty(t, value, "%v", path)
	}
	images, _, err := unstructured.NestedSlice(promotion.Object, "status", "freight", "images")
	require.NoError(t, err)
	require.Len(t, images, 1)
	image := images[0].(map[string]any)
	assert.Equal(t, kargoImage, image["repoURL"])
	assert.Equal(t, "1.1.0", image["tag"])
	assert.Equal(t, digests["1.1.0"], image["digest"])
	commits, _, err := unstructured.NestedSlice(promotion.Object, "status", "freight", "commits")
	require.NoError(t, err)
	require.Len(t, commits, 1)
	assert.Equal(t, git(t, repo, "rev-parse", "main"), commits[0].(map[string]any)["id"])

	want := fmt.Sprintf("%s@%s", kargoImage, image["digest"])
	assert.Contains(t, git(t, repo, "show", "stage/test:example-api/deployment.yaml"), want, "Kargo wrote the image to Git")
	var deployed appsv1.Deployment
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "example-kargo", Name: "example-api"}, &deployed))
	assert.Equal(t, want, deployed.Spec.Template.Spec.Containers[0].Image, "Argo CD deployed it")

	bad := finished("broken", "Failed")
	assert.Empty(t, bad.GetAnnotations()["kargo.akuity.io/argocd-context"])
	history, _, _ = unstructured.NestedSlice(bad.Object, "status", "freightHistory")
	assert.Empty(t, history, "freight of a failed promotion isn't in the stage")

	finished("replaced", "Succeeded")
	t.Run("Sartor", func(t *testing.T) { testPromotions(t, c) })
}

type promotion struct {
	Name     string `json:"name"`
	Cluster  string `json:"cluster"`
	Project  string `json:"project"`
	Stage    string `json:"stage"`
	Phase    string `json:"phase"`
	Message  string `json:"message"`
	Finished string `json:"finishedAt"`
	Freight  struct {
		Images []struct {
			Tag string `json:"tag"`
		} `json:"images"`
	} `json:"freight"`
	Workloads []workloadIdentity `json:"workloads"`
}

type promotionStage struct {
	Project string     `json:"project"`
	Name    string     `json:"name"`
	Health  string     `json:"health"`
	Last    *promotion `json:"lastPromotion"`
	Writes  []struct {
		Repository, Branch, Path string
	} `json:"writesTo"`
	Workloads []workloadIdentity `json:"workloads"`
}

// testPromotions checks what Sartor says about the promotions of TestKargo.
func testPromotions(t *testing.T, c client.Client) {
	s := newSartor(t, c, "--role", "viewer")
	s.skipWithout(t, "/api/v2/promotion-stages")
	stages := map[string]promotionStage{}
	eventually(t, "Sartor knows the promotions", 2*time.Minute, func(ctx context.Context) error {
		var list struct {
			Items []promotionStage `json:"items"`
		}
		if err := s.request(ctx, http.MethodGet, "/api/v2/promotion-stages?pageSize=100", &list); err != nil {
			return err
		}
		clear(stages)
		for _, stage := range list.Items {
			if stage.Project == kargoProject {
				stages[stage.Name] = stage
			}
		}
		for name, phase := range map[string]string{"test": "Succeeded", "replaced": "Succeeded", "broken": "Failed"} {
			stage := stages[name]
			if stage.Last == nil || stage.Last.Phase != phase || phase == "Succeeded" && len(stage.Workloads) == 0 {
				return fmt.Errorf("the stage %s is %+v", name, stage)
			}
		}
		return nil
	})
	for name, namespace := range map[string]string{"test": "example-kargo", "replaced": "example-kargo-replaced"} {
		stage := stages[name]
		workloads := []workloadIdentity{{Cluster: testCluster, Namespace: namespace, Group: "apps", Kind: "Deployment", Name: "example-api"}}
		assert.Equal(t, workloads, stage.Workloads, name)
		assert.Equal(t, workloads, stage.Last.Workloads, name)
		assert.NotEmpty(t, stage.Last.Finished)
		if assert.Len(t, stage.Last.Freight.Images, 1) {
			assert.Equal(t, "1.1.0", stage.Last.Freight.Images[0].Tag)
		}
		if assert.Len(t, stage.Writes, 1, name) {
			assert.Equal(t, "stage/"+name, stage.Writes[0].Branch)
			assert.Equal(t, "example-api/deployment.yaml", stage.Writes[0].Path)
		}
	}
	assert.Contains(t, stages["broken"].Last.Message, "this stage always fails")
	assert.Empty(t, stages["broken"].Workloads)

	var list struct {
		Items []promotion `json:"items"`
	}
	require.NoError(t, s.request(t.Context(), http.MethodGet, "/api/v2/promotions?pageSize=100", &list))
	for name, stage := range stages {
		i := slices.IndexFunc(list.Items, func(p promotion) bool { return p.Name == stage.Last.Name })
		if assert.GreaterOrEqual(t, i, 0, "the promotion of %s is in the list", name) {
			assert.Equal(t, *stage.Last, list.Items[i])
		}
	}

	// The project of a stage is a namespace too, so a key needs both.
	for _, limited := range []struct {
		namespaces, stages []string
	}{
		{[]string{"example-kargo"}, nil},
		{[]string{kargoProject}, nil},
		{[]string{"example-kargo", kargoProject}, []string{"test"}},
	} {
		access := make([]string, 0, 4+2*len(limited.namespaces))
		access = append(access, "--role", "viewer", "--cluster", testCluster)
		for _, name := range limited.namespaces {
			access = append(access, "--namespace", name)
		}
		var seen struct {
			Items []promotionStage `json:"items"`
		}
		require.NoError(t, s.with(newKey(t, access...)).request(t.Context(), http.MethodGet, "/api/v2/promotion-stages?pageSize=100", &seen))
		names := make([]string, 0, len(seen.Items))
		for _, stage := range seen.Items {
			names = append(names, stage.Name)
		}
		assert.ElementsMatch(t, limited.stages, names, "with a key for %v", limited.namespaces)
	}

	// Only now, so that the first analysis already knows the stages.
	applyFile(t, c, "kargo/sartor.yaml")
	gitOps := func(namespace string) *v1alpha1.GitOpsStatus {
		var workload struct {
			GitOps *v1alpha1.GitOpsStatus `json:"gitOps"`
		}
		eventually(t, "Sartor checked the workload in "+namespace, 3*time.Minute, func(ctx context.Context) error {
			path := "/api/v2/clusters/" + testCluster + "/namespaces/" + namespace + "/workloads/Deployment/example-api"
			if err := s.request(ctx, http.MethodGet, path, &workload); err != nil {
				return err
			}
			if workload.GitOps == nil {
				return errors.New("nothing is known about its GitOps tools")
			}
			return nil
		})
		return workload.GitOps
	}
	replaced := gitOps("example-kargo-replaced")
	if assert.Len(t, replaced.Warnings, 1) {
		assert.Equal(t, "OtherWriter", replaced.Warnings[0].Reason)
		assert.Contains(t, replaced.Warnings[0].Message, "A stage of Kargo also replaces this file")
		assert.NotContains(t, replaced.Warnings[0].Message, kargoProject, "not everybody who reads it may see the stage")
	}
	image := gitOps("example-kargo")
	assert.Empty(t, image.Warnings, "a new image does no harm")
	for _, status := range []*v1alpha1.GitOpsStatus{replaced, image} {
		assert.Empty(t, status.Note, "Sartor knows all of the steps")
		if assert.Len(t, status.Owners, 1) {
			assert.Equal(t, v1alpha1.GitOpsToolArgoCD, status.Owners[0].Tool)
		}
	}
}

// gitServer serves a repository with an example application to the cluster and
// returns its directory. Everybody in the cluster may push.
func gitServer(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	repo, work := filepath.Join(root, "apps.git"), filepath.Join(root, "work")
	git(t, root, "init", "--quiet", "--bare", "--initial-branch=main", repo)
	git(t, repo, "config", "http.receivepack", "true")
	git(t, root, "init", "--quiet", "--initial-branch=main", work)
	require.NoError(t, os.Mkdir(filepath.Join(work, "example-api"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(work, "example-api", "deployment.yaml"), []byte(exampleDeployment), 0o600))
	git(t, work, "add", ".")
	git(t, work, "commit", "--quiet", "--message=Add example-api")
	git(t, work, "push", "--quiet", repo, "main", "main:stage/test", "main:stage/replaced")

	path, err := exec.LookPath("git")
	require.NoError(t, err)
	serve(t, "/git/", &cgi.Handler{
		Path: path, Args: []string{"http-backend"}, Root: "/git",
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER="},
	})
	return repo
}

// imageRegistry serves images without layers to Kargo, which only reads their
// tags and descriptions, and returns the digests by tag.
func imageRegistry(t *testing.T, tags ...string) map[string]string {
	t.Helper()
	digest := func(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }
	const manifestType, configType = "application/vnd.oci.image.manifest.v1+json", "application/vnd.oci.image.config.v1+json"
	manifests, configs, digests := map[string][]byte{}, map[string][]byte{}, map[string]string{}
	for i, tag := range tags {
		config := fmt.Appendf(nil, `{"created":"2026-01-%02dT00:00:00Z","architecture":%q,"os":"linux","config":{},"rootfs":{"type":"layers","diff_ids":[]}}`, i+1, runtime.GOARCH)
		manifest := fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":%q,"digest":%q,"size":%d},"layers":[]}`,
			manifestType, configType, digest(config), len(config))
		configs[digest(config)], digests[tag] = config, digest(manifest)
		manifests[tag], manifests[digest(manifest)] = manifest, manifest
	}
	content := func(contentType string, from map[string][]byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			b, ok := from[r.PathValue("reference")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Docker-Content-Digest", digest(b))
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2/{$}", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /v2/example/api/tags/list", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"name": "example/api", "tags": tags}))
	})
	mux.HandleFunc("GET /v2/example/api/manifests/{reference}", content(manifestType, manifests))
	mux.HandleFunc("GET /v2/example/api/blobs/{reference}", content(configType, configs))
	listener, err := net.Listen("tcp", registryAddress)
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(mux)
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.StartTLS()
	t.Cleanup(server.Close)
	return digests
}

// git runs a command without the settings and hooks of the person who runs
// the tests.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_COUNT=0",
		"GIT_AUTHOR_NAME=Example", "GIT_AUTHOR_EMAIL=dev@example.com", "GIT_COMMITTER_NAME=Example", "GIT_COMMITTER_EMAIL=dev@example.com")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// applyFile applies the objects of a file. It tries again, because webhooks
// and namespaces that Kargo creates need a moment.
func applyFile(t *testing.T, c client.Client, file string) {
	t.Helper()
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(content), 4096)
	for {
		object := &unstructured.Unstructured{}
		err := decoder.Decode(object)
		if errors.Is(err, io.EOF) {
			return
		}
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.IgnoreNotFound(c.Delete(context.Background(), object)) })
		eventually(t, object.GetKind()+" "+object.GetName()+" is applied", time.Minute, func(ctx context.Context) error {
			return c.Apply(ctx, client.ApplyConfigurationFromUnstructured(object.DeepCopy()), client.FieldOwner("integration-env"), client.ForceOwnership)
		})
	}
}
