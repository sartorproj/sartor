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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const unblockFile = `# The shop.
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: shop
spec:
  template:
    metadata:
      labels: {app: web}
      annotations:
        team: shop # who to ask
        cluster-autoscaler.kubernetes.io/safe-to-evict: "false"
    spec:
      containers:
        - name: web
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: web
spec:
  minAvailable: 2 # all of them
  selector: {matchLabels: {app: web}}
`

func TestSetUnblock(t *testing.T) {
	const safe = "cluster-autoscaler.kubernetes.io/safe-to-evict"
	const volumes = "cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes"
	web := Unblock{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "web"}
	budget := Unblock{Group: "policy", Kind: "PodDisruptionBudget", Namespace: "shop", Name: "web", OneAtATime: true}
	remove, add := web, web
	remove.Annotation = safe
	add.Annotation, add.Value = volumes, "cache,tmp"

	replace := func(old, with string) string { return replaced(t, unblockFile, old, with) }
	for name, tt := range map[string]struct {
		content string
		u       Unblock
		want    string
	}{
		"removes an annotation": {unblockFile, remove, replace("        "+safe+": \"false\"\n", "")},
		"removes the last annotation": {
			replace("        team: shop # who to ask\n", ""), remove,
			replaced(t, unblockFile, "        team: shop # who to ask\n", "", "      annotations:\n", "", "        "+safe+": \"false\"\n", ""),
		},
		"adds an annotation": {unblockFile, add, replace(safe+": \"false\"\n", safe+": \"false\"\n        "+volumes+": \"cache,tmp\"\n")},
		"adds the first one": {
			"apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec:\n  template:\n    spec:\n      containers: []\n", add,
			"apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec:\n  template:\n    spec:\n      containers: []\n    metadata:\n      annotations:\n        " + volumes + ": \"cache,tmp\"\n",
		},
		"budget":                  {unblockFile, budget, replace("minAvailable: 2 #", "maxUnavailable: 1 #")},
		"budget that allows none": {replace("minAvailable: 2", "maxUnavailable: 0"), budget, replace("minAvailable: 2", "maxUnavailable: 1")},
		"budget with both":        {replace("  minAvailable: 2", "  maxUnavailable: 0\n  minAvailable: 2"), budget, replace("minAvailable: 2 # all of them", "maxUnavailable: 1")},
		"changes an annotation": {
			replace("        team: shop", "        "+volumes+": cache\n        team: shop"), add, replace("        team: shop", "        "+volumes+": \"cache,tmp\"\n        team: shop"),
		},
		"removes the metadata of the pods": {
			"apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec:\n  template:\n    metadata:\n      annotations:\n        " + safe + ": \"false\"\n    spec:\n      containers: []\n", remove,
			"apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec:\n  template:\n    spec:\n      containers: []\n",
		},
		"budget in percent":   {replace("minAvailable: 2", "minAvailable: 100%"), budget, replace("minAvailable: 2", "maxUnavailable: 1")},
		"budget that is fine": {replace("minAvailable: 2", "maxUnavailable: 1"), budget, replace("minAvailable: 2", "maxUnavailable: 1")},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := SetUnblock([]byte(tt.content), tt.u)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
		})
	}

	got, err := SetUnblock([]byte(replace("minAvailable: 2", `minAvailable: "100%"`)), budget)
	require.NoError(t, err)
	assert.Contains(t, string(got), "maxUnavailable: 1")
	assert.NotContains(t, string(got), "minAvailable")

	elsewhere := budget
	elsewhere.Namespace = "bank"
	apart, core := budget, budget
	apart.Elsewhere, core.Group = true, ""
	missing := remove
	missing.Annotation = "karpenter.sh/do-not-disrupt"
	for name, tt := range map[string]struct {
		content string
		u       Unblock
		want    string
	}{
		"another object":         {unblockFile, Unblock{Group: "apps", Kind: "StatefulSet", Name: "web"}, "no StatefulSet web"},
		"another namespace":      {replace("name: web\nspec:\n  minAvailable", "name: web\n  namespace: shop\nspec:\n  minAvailable"), elsewhere, "no PodDisruptionBudget web"},
		"no namespace":           {unblockFile, apart, "doesn't say its namespace"},
		"another group":          {unblockFile, core, "no PodDisruptionBudget web"},
		"twice":                  {unblockFile + "---\n" + unblockFile, remove, "more than once"},
		"set by something else":  {unblockFile, missing, "something else sets it"},
		"Helm values":            {"replicas: 2\n", remove, "no Deployment web"},
		"a variable":             {replace("minAvailable: 2", "minAvailable: ${least}"), budget, "comes from a variable"},
		"an annotation variable": {replace(`"false"`, "${safe}"), remove, "comes from a variable"},
		"no YAML":                {"a: [", remove, ""},
		"no spec":                {"apiVersion: policy/v1\nkind: PodDisruptionBudget\nmetadata: {name: web}\n", budget, "no spec"},
		"no pod template":        {"apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec: {replicas: 1}\n", remove, "no pod template"},
		"no limits":              {replace("  minAvailable: 2 # all of them\n", ""), budget, "neither"},
		"a merge": {
			"x: &x {" + safe + ": \"false\", a: b}\napiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec:\n  template:\n    metadata:\n      annotations:\n        <<: *x\n        " + safe + ": \"false\"\n        c: d\n",
			remove, "another place",
		},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			_, err := SetUnblock([]byte(tt.content), tt.u)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}
