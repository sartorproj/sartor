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
package collect

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/agentlink"
)

func kargoItem(t *testing.T, manifest string) *Item {
	t.Helper()
	u := parse(t, "apiVersion: kargo.akuity.io/v1alpha1\n"+manifest)
	for _, c := range Kargo() {
		if c.Kind == u.GetKind() {
			i, err := c.item(u)
			require.NoError(t, err)
			return i
		}
	}
	t.Fatalf("no collector for %s", u.GetKind())
	return nil
}

func TestKargo_IsSeparate(t *testing.T) {
	for _, c := range All(registry(t)) {
		assert.NotEqual(t, agentlink.CapabilityKargo, c.Capability)
	}
	assert.Contains(t, Capabilities(), agentlink.CapabilityKargo, "also when it is off, so that the server can say so")
}

func TestStage(t *testing.T) {
	i := kargoItem(t, `kind: Stage
metadata:
  name: prod
  namespace: shop
  labels: {owner: hidden}
  ownerReferences: [{kind: Hidden, name: hidden}]
  annotations:
    kargo.akuity.io/argocd-context: '[{"name": "web", "namespace": "argocd"}]'
    other: hidden
spec:
  shard: hidden
  vars: [{name: repo, value: "https://me:hidden@example.com/a.git"}, {name: password, value: hidden}]
  promotionTemplate:
    spec:
      vars: [{name: path, value: out}]
      steps:
      - {uses: git-clone, config: {repoURL: "${{ vars.repo }}", checkout: [{path: src}]}}
      - {uses: http, config: {headers: [{name: Authorization, value: hidden}]}}
      - {uses: copy, config: {inPath: hidden, outPath: "src/${{ vars.path }}"}}
      - {uses: git-push, config: {path: src}}
      - {uses: argocd-update, config: {apps: [{name: web}]}}
  verification: {args: [{name: a, value: hidden}]}
status:
  observedGeneration: 5
  health: {status: Healthy, issues: [hidden], config: {a: hidden}, output: {a: hidden}}
  lastPromotion: {name: prod.2, status: {message: hidden}}
  currentPromotion: {name: prod.3}
  freightHistory:
  - id: x
    items:
      Warehouse/b: {name: f2, charts: [{repoURL: "oci://me:hidden@example.com/c", name: c, version: 1.0.0}]}
      Warehouse/a:
        name: f1
        images: [{repoURL: example.com/web, tag: v2, digest: "sha256:1", annotations: {a: hidden}}]
        commits: [{repoURL: "https://me:hidden@example.com/a.git", id: abc, branch: main, message: hidden, author: hidden, committer: hidden}]
  - items: {Warehouse/a: {name: old}}
`)
	got := content(t, i)
	assert.NotContains(t, got, "hidden")
	assert.JSONEq(t, `{"apiVersion": "kargo.akuity.io/v1alpha1", "kind": "Stage", "metadata": {"name": "prod", "namespace": "shop"},
		"findings": {"shard": true, "applications": [{"name": "web", "namespace": "argocd"}],
			"writes": [{"repository": "https://example.com/a.git", "path": "out", "overwrites": true, "merged": true}]},
		"status": {"health": {"status": "Healthy"}, "lastPromotion": {"name": "prod.2"}, "currentPromotion": {"name": "prod.3"}, "freight": [
			{"name": "f1", "images": [{"repoURL": "example.com/web", "tag": "v2", "digest": "sha256:1"}],
				"commits": [{"repoURL": "https://example.com/a.git", "id": "abc", "branch": "main"}]},
			{"name": "f2", "charts": [{"repoURL": "oci://example.com/c", "name": "c", "version": "1.0.0"}]}]}}`, got)
	assert.JSONEq(t, `{"apiVersion": "kargo.akuity.io/v1alpha1", "kind": "Stage", "metadata": {"name": "new", "namespace": "shop"}, "findings": {}}`,
		content(t, kargoItem(t, "kind: Stage\nmetadata: {name: new, namespace: shop}\nspec: {}")))
}

func TestPromotion(t *testing.T) {
	promotion := func(status string) string {
		return `kind: Promotion
metadata: {name: prod.3, namespace: shop, annotations: {kargo.akuity.io/create-actor: "email:hidden"}}
spec:
  stage: prod
  freight: f1
  vars: [{name: password, value: hidden}]
  steps:
  - {uses: argocd-update, as: a, config: {apps: [{name: web}], token: hidden}}
  - {uses: git-wait-for-pr, as: b, config: {prNumber: 1}}
  - {uses: http, as: c, config: {url: hidden}}
status: ` + status
	}
	i := kargoItem(t, promotion(`{phase: Running, currentStep: 1, startedAt: "2026-01-02T03:04:05Z", state: {a: hidden}, stepExecutionMetadata: [{message: hidden}], freight: {name: f1}}`))
	assert.JSONEq(t, `{"apiVersion": "kargo.akuity.io/v1alpha1", "kind": "Promotion", "metadata": {"name": "prod.3", "namespace": "shop"},
		"findings": {"applications": [{"name": "web"}]}, "waitsFor": "pullRequest", "spec": {"stage": "prod", "freight": "f1"},
		"status": {"phase": "Running", "startedAt": "2026-01-02T03:04:05Z", "freight": [{"name": "f1"}]}}`, content(t, i))

	sharded := strings.Replace(promotion("{}"), "annotations:", "labels: {kargo.akuity.io/shard: hidden}, annotations:", 1)
	assert.Contains(t, content(t, kargoItem(t, sharded)), `"shard":true`)
	assert.NotContains(t, content(t, kargoItem(t, sharded)), "hidden")

	// The other steps look the same, so nothing is sent for each of them.
	first, last := kargoItem(t, promotion("{phase: Running, currentStep: 0}")), kargoItem(t, promotion("{phase: Running, currentStep: 2, state: {a: b}}"))
	assert.Equal(t, first.Object.GetHash(), last.Object.GetHash())
	assert.NotContains(t, content(t, first), "waitsFor")
	for _, status := range []string{"{phase: Running, currentStep: 9}", "{phase: Running, currentStep: -1}", "{phase: Succeeded, currentStep: 1}", "{}"} {
		assert.NotContains(t, content(t, kargoItem(t, promotion(status))), "waitsFor", status)
	}

	got := content(t, kargoItem(t, promotion(`{phase: Failed, message: "push to https://me:hidden@example.com/a.git failed `+strings.Repeat("é", 2*maxMessage)+`"}`)))
	assert.NotContains(t, got, "hidden")
	assert.Contains(t, got, "push to https://example.com/a.git failed")
	assert.Equal(t, maxMessage, strings.Count(got, "é")+len("push to https://example.com/a.git failed "))
	got = content(t, kargoItem(t, promotion(`{phase: Failed, message: "step \"deploy\" failed: token=hidden refused"}`)))
	assert.NotContains(t, got, "hidden")
	assert.Contains(t, got, `step \"deploy\" failed: token=REDACTED`)

	for message, want := range map[string]string{
		"Promotion terminated by kubernetes:hidden name":                                            "Promotion terminated by somebody",
		`current operation was initiated by "hidden \"x\" name": waiting for operation to complete`: "current operation was initiated by somebody: waiting for operation to complete",
		"process terminated by signal 9":                                                            "process terminated by signal 9",
	} {
		text, err := json.Marshal(message)
		require.NoError(t, err)
		got = content(t, kargoItem(t, promotion(`{phase: Aborted, message: `+string(text)+`}`)))
		assert.NotContains(t, got, "hidden")
		assert.Contains(t, got, want)
	}
}
