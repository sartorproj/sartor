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

package scan

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"

	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
)

func nodeScan(t *testing.T, api *collecttest.API, opts Options) *Report {
	t.Helper()
	cfg := api.Config()
	cfg.Wrap(ReadOnly)
	reader, err := collect.NewReader(cfg)
	require.NoError(t, err)
	opts.Nodes, opts.Cluster = reader, "example-cluster"
	return gpuScan(t, testSource(testUsage()), opts, testObjects()...)
}

func TestRun_Consolidation(t *testing.T) {
	r := nodeScan(t, collecttest.KarpenterNodes(t, 4, 0, 1), Options{})
	c := r.Consolidation
	require.NotNil(t, c)
	assert.Empty(t, c.Unavailable)
	assert.False(t, c.Partial)
	assert.Equal(t, []consolidation.AutoscalerInfo{{Name: consolidation.Karpenter, Version: "1.14.0", Nodes: 3}}, c.Autoscalers)
	assert.Equal(t, 2, c.Totals.Removable.Nodes, "the pods are three days old")
	require.Len(t, c.Blockers, 2)
	assert.Equal(t, consolidation.CodeDoNotDisrupt, c.Blockers[0].Code)
	assert.Equal(t, collecttest.NodesAt.AddDate(0, 0, -3), c.Blockers[0].Since.UTC())
	assert.Positive(t, r.Totals.Analyzed)

	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(write(t, r, FormatJSON)), &out))
	assert.EqualValues(t, SchemaVersion, out["schemaVersion"])
	section := out["consolidation"].(map[string]any)
	assert.NotContains(t, section, "unavailable")
	assert.Len(t, section["blockers"], 2)
	assert.Len(t, section["nodes"], 4)
}

func TestRun_ConsolidationUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opts   Options
		change func(*collecttest.API)
		want   string
	}{
		{name: "some namespaces", opts: Options{Namespaces: []string{"shop"}}, want: "This needs the pods of all namespaces"},
		{name: "no pods", change: func(a *collecttest.API) { a.Forbid("pods") }, want: "missing permission to list pods in the whole cluster."},
		{name: "no nodes", change: func(a *collecttest.API) { a.Forbid("nodes") }, want: "missing permission to list nodes in the whole cluster."},
		{name: "broken", want: "can't read pods", change: func(a *collecttest.API) {
			a.Before(func(resource, _ string) error {
				if resource == "pods" {
					return errors.New("no")
				}
				return nil
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := collecttest.KarpenterNodes(t, 3, 0)
			if tc.change != nil {
				tc.change(api)
			}
			r := nodeScan(t, api, tc.opts)
			require.NotNil(t, r.Consolidation)
			assert.Contains(t, r.Consolidation.Unavailable, tc.want)
			assert.Nil(t, r.Consolidation.Report)
			assert.Contains(t, write(t, r, FormatTable), r.Consolidation.Unavailable)
			assert.JSONEq(t, `{"unavailable":`+quoted(t, r.Consolidation.Unavailable)+`}`, consolidationJSON(t, r))
			if len(tc.opts.Namespaces) > 0 {
				assert.Empty(t, api.Requests())
			}
		})
	}
}

func quoted(t *testing.T, s string) string {
	t.Helper()
	data, err := json.Marshal(s)
	require.NoError(t, err)
	return string(data)
}

func consolidationJSON(t *testing.T, r *Report) string {
	t.Helper()
	var out map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(write(t, r, FormatJSON)), &out))
	return string(out["consolidation"])
}

func TestRun_ConsolidationPartly(t *testing.T) {
	api := collecttest.KarpenterNodes(t, 3, 0)
	api.Forbid("poddisruptionbudgets")
	r := nodeScan(t, api, Options{})
	require.NotNil(t, r.Consolidation.Report)
	assert.True(t, r.Consolidation.Partial)
	assert.Zero(t, r.Consolidation.Totals.Removable.Nodes)
	text := write(t, r, FormatTable)
	assert.Contains(t, text, "These kinds couldn't be read: PodDisruptionBudget.")
	assert.Contains(t, text, "Warning: missing permission to list poddisruptionbudgets.policy in the whole cluster.")
}

func TestRun_NoAutoscaler(t *testing.T) {
	api := collecttest.New(t)
	api.Serve("deployments", collecttest.Of(func(l []appsv1.Deployment) runtime.Object { return &appsv1.DeploymentList{Items: l} }))
	r := nodeScan(t, api, Options{})
	assert.Contains(t, write(t, r, FormatTable), "Neither Karpenter nor the Cluster Autoscaler was found")
}

func TestRun_WithoutNodes(t *testing.T) {
	r := gpuScan(t, testSource(testUsage()), Options{}, testObjects()...)
	assert.Nil(t, r.Consolidation)
	assert.NotContains(t, write(t, r, FormatJSON), `"consolidation"`)
	assert.NotContains(t, write(t, r, FormatTable), "Nodes that can't be removed")
}

// TestReadOnce_TimeOut has nothing to say when the time runs out.
func TestReadOnce_TimeOut(t *testing.T) {
	reader, err := collect.NewReader(&rest.Config{Host: collecttest.KarpenterNodes(t, 3, 0).URL})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.Contains(t, checkNodes(ctx, Options{Nodes: reader}).Unavailable, "before the time ran out")
}

func TestWrite_Consolidation(t *testing.T) {
	r := nodeScan(t, collecttest.KarpenterNodes(t, 4, 0, 1), Options{})
	price := &r.Consolidation.Pricing
	price.AsOf = "2026-12-31"
	for format, file := range map[string]string{FormatTable: "testdata/consolidation.txt", FormatMarkdown: "testdata/consolidation.md"} {
		out := write(t, r, format)
		i := strings.Index(out, "Nodes that can't be removed\n")
		require.Positive(t, i)
		if os.Getenv("UPDATE_GOLDEN") != "" {
			require.NoError(t, os.WriteFile(file, []byte(out[i:]), 0o600))
		}
		want, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.Equal(t, string(want), out[i:])
	}
}

// TestConsolidationTexts makes sure that every code and reason has a text.
func TestConsolidationTexts(t *testing.T) {
	for _, code := range consolidation.Codes {
		assert.NotEmpty(t, blockerTexts[code], code)
	}
	assert.Equal(t, "3 nodes", savingText(consolidation.Saving{Nodes: 3, WithoutPrice: 3}, "USD"))
	assert.Equal(t, "$12", savingText(consolidation.Saving{Nodes: 3, WithoutPrice: 1, PerMonth: 12}, "USD"))
	assert.Equal(t, "-", savingText(consolidation.Saving{}, "USD"))
}
