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
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/gitops/writer"
)

func TestBranchOf(t *testing.T) {
	api := writer.TargetName{Namespace: "shop", Kind: "Deployment", Name: "api"}
	assert.Equal(t, "east.example-1_shop_deployment_api", branchOf("east.example-1", api))
	component := api
	component.Component = "a_b"
	of := map[string]string{}
	add := func(what, branch string) {
		t.Helper()
		key := strings.ToLower(branch)
		assert.Empty(t, of[key], "%q has the branch of %q", what, of[key])
		of[key] = what
		assert.LessOrEqual(t, len(branch), maxBranch)
		out, err := exec.CommandContext(t.Context(), "git", "check-ref-format", "--branch", "sartor/"+branch).CombinedOutput()
		require.NoError(t, err, "%q: %s", branch, out)
	}
	for _, cluster := range []string{
		"prod", "Prod", "PROD", "prod eu", "prod-eu", "prod/eu", "prod_eu", "prod..eu", "../prod", ".prod", "-prod", "prod.lock", "prod.",
		"it's", `"prod"`, "$(id)", "`id`", "prod;id", "BAD!", "BAD?", "é", "è", "~^:?*[\\", "@{", strings.Repeat("a", 253), strings.Repeat("a", 252) + "b",
	} {
		add(cluster, branchOf(cluster, api))
	}
	add("component", branchOf("prod", component))
	// Without the underscores these are the same.
	add("cluster", branchOf("a_b", writer.TargetName{Namespace: "c", Kind: "d", Name: "e"}))
	add("workload", branchOf("a", writer.TargetName{Namespace: "b", Kind: "c", Name: "d", Component: "e"}))
}
