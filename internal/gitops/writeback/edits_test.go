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
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

const scaledObjectForAPI = `---
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: api
spec:
  scaleTargetRef:
    name: api
  triggers:
    - type: cpu
      metricType: Utilization
      metadata:
        value: "60"
`

func editLines(edits []FileEdit) (out []string) {
	for _, e := range edits {
		out = append(out, e.String())
	}
	return out
}

// everyWriter has a request for each kind of file, with everything that it changes.
func everyWriter(t *testing.T) map[string]struct {
	files map[string]string
	req   Request
	want  []string
} {
	t.Helper()
	type write = struct {
		files map[string]string
		req   Request
		want  []string
	}
	const (
		path      = "a.yaml"
		container = "spec.template.spec.containers[name=api].resources.requests.cpu of Deployment api in "
	)
	simple := func(typ autoscalingv1alpha1.WriteBackType, file, helmPath string, want ...string) write {
		req := baseRequest(typ, path, helmPath)
		req.Updates = cpuUpdate("300m")
		return write{map[string]string{path: file}, req, want}
	}
	all := map[string]write{
		"VPA": simple(autoscalingv1alpha1.WriteBackTypeRaw, deployment+vpaForAPI, "",
			container+"a.yaml from 100m to 300m",
			"spec.resourcePolicy.containerPolicies[containerName=api].maxAllowed.cpu of VerticalPodAutoscaler api in a.yaml from 200m to 300m"),
		"ScaledObject": simple(autoscalingv1alpha1.WriteBackTypeRaw, deployment+scaledObjectForAPI, "",
			container+"a.yaml from 100m to 300m",
			"spec.triggers[type=cpu].metadata.value of ScaledObject api in a.yaml from 60 to 20"),
		"Kustomize": simple(autoscalingv1alpha1.WriteBackTypeKustomize, deployment, "", container+"a.yaml from 100m to 300m"),
		"Helm, an anchor that others use": simple(autoscalingv1alpha1.WriteBackTypeHelm,
			"api:\n  resources: &shared\n    requests: {cpu: 100m}\nworker:\n  resources: *shared\n", "api.resources",
			"api.resources.requests.cpu in a.yaml from 100m to 300m", "worker.resources.requests.cpu in a.yaml from 100m to 300m"),
	}
	where := map[string]string{
		"HelmRelease":                     "spec.values.api.resources.requests.cpu of HelmRelease api",
		"HelmRelease, several containers": "spec.values.api.resources.requests.cpu of HelmRelease api",
		"ConfigMap":                       `data["values.yaml"].api.resources.requests.cpu of ConfigMap api-values`,
		"Kustomization":                   "spec.patches[0].patch[Deployment/api].spec.template.spec.containers[name=api].resources.requests.cpu of Kustomization apps",
		"helm, several containers":        "api.resources.requests.cpu",
	}
	for name, tt := range fluxCases {
		w := simple(tt.typ, tt.file, "api.resources", where[name]+" in a.yaml from 500m to 300m")
		tt.apply(&w.req)
		all[name] = w
	}
	_, req := inOwnFile()
	all["HPA"] = write{map[string]string{workloadFile: deployment, hpaFile: hpaForAPI}, req, []string{
		container + workloadFile + " from 100m to 80m",
		"spec.metrics[type=Resource,name=cpu].resource.target.averageUtilization of HorizontalPodAutoscaler api in " + hpaFile + " from 70 to nothing",
		"spec.metrics[type=Resource,name=cpu].resource.target.averageValue of HorizontalPodAutoscaler api in " + hpaFile + " from nothing to 70m",
		"spec.metrics[type=Resource,name=cpu].resource.target.type of HorizontalPodAutoscaler api in " + hpaFile + " from Utilization to AverageValue",
	}}
	return all
}

// TestApply_Approved lets every writer write exactly what Preview says, and nothing when one value
// of it isn't approved.
func TestApply_Approved(t *testing.T) {
	for name, tt := range everyWriter(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			p := fake.New("main", tt.files)
			edits, err := previewEdits(ctx, p, tt.req, false)
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.want, editLines(edits))
			assert.Zero(t, p.Commits())
			assert.Empty(t, p.PullRequests())

			for i, e := range edits {
				req := tt.req
				req.Approved = append([]FileEdit{}, edits...)
				req.Approved = slices.Delete(req.Approved, i, i+1)
				_, err := Apply(ctx, p, req)
				var more *NotApprovedError
				require.ErrorAs(t, err, &more)
				assert.Equal(t, e.String(), more.Edit.String())
			}
			other := "other"
			for _, change := range []func(*FileEdit){
				func(e *FileEdit) { e.From = &other }, func(e *FileEdit) { e.To = &other }, func(e *FileEdit) { e.Path = other },
				func(e *FileEdit) { e.Field = other }, func(e *FileEdit) { e.Document = 7 },
				func(e *FileEdit) { e.Object = &writer.EditedObject{Kind: other, Name: other} },
			} {
				req := tt.req
				req.Approved = slices.Clone(edits)
				change(&req.Approved[0])
				_, err := Apply(ctx, p, req)
				require.ErrorAs(t, err, new(*NotApprovedError))
			}
			assert.Zero(t, p.Commits())
			assert.Empty(t, p.PullRequests())

			req := tt.req
			req.Approved = edits
			res, err := Apply(ctx, p, req)
			require.NoError(t, err)
			assert.Equal(t, OutcomeCreated, res.Outcome)
			edits, err = previewEdits(ctx, p, tt.req, false)
			require.NoError(t, err)
			assert.Empty(t, edits, "the open pull request has everything")

			base, err := previewEdits(ctx, p, tt.req, true)
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.want, editLines(base), "without the pull request")
		})
	}
}

// TestApply_ApprovedFileMoved has files that somebody changes after the approval.
func TestApply_ApprovedFileMoved(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*fake.Provider, Request) {
		p := fake.New("main", map[string]string{"a.yaml": deployment})
		req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
		req.Updates = cpuUpdate("300m")
		var err error
		req.Approved, err = previewEdits(ctx, p, req, false)
		require.NoError(t, err)
		require.Len(t, req.Approved, 1)
		return p, req
	}
	t.Run("more would change", func(t *testing.T) {
		p, req := setup(t)
		p.SetFile("main", "a.yaml", deployment+vpaForAPI)
		_, err := Apply(ctx, p, req)
		require.ErrorAs(t, err, new(*NotApprovedError))
		assert.Contains(t, err.Error(), "maxAllowed.cpu")
		assert.Zero(t, p.Commits())
	})
	t.Run("another value is replaced", func(t *testing.T) {
		p, req := setup(t)
		p.SetFile("main", "a.yaml", strings.Replace(deployment, "cpu: 100m", "cpu: 2", 1))
		_, err := Apply(ctx, p, req)
		require.ErrorAs(t, err, new(*NotApprovedError))
		assert.Zero(t, p.Commits())
	})
	t.Run("something else is different", func(t *testing.T) {
		p, req := setup(t)
		p.SetFile("main", "a.yaml", deployment+"  replicas: 3\n")
		_, err := Apply(ctx, p, req)
		require.NoError(t, err)
	})
	t.Run("nothing is left to do", func(t *testing.T) {
		p, req := setup(t)
		p.SetFile("main", "a.yaml", strings.Replace(deployment, "cpu: 100m", "cpu: 300m", 1))
		res, err := Apply(ctx, p, req)
		require.NoError(t, err)
		assert.Equal(t, OutcomeUnchanged, res.Outcome)
	})
	t.Run("while it is written", func(t *testing.T) {
		p, req := setup(t)
		_, err := Apply(ctx, p, req)
		require.NoError(t, err)
		req.Updates, req.Approved = cpuUpdate("400m"), nil
		req.Approved, err = previewEdits(ctx, p, req, false)
		require.NoError(t, err)
		p.BeforeCommit = func() {
			content, _ := p.File(req.Branch, "a.yaml")
			p.SetFile(req.Branch, "a.yaml", content+vpaForAPI)
		}
		_, err = Apply(ctx, p, req)
		require.ErrorAs(t, err, new(*NotApprovedError))
		assert.Equal(t, 1, p.Commits())
	})
}

// TestPreview_Closing has an open pull request that is about to be closed, which can fail.
func TestPreview_Closing(t *testing.T) {
	ctx := context.Background()
	p := fake.New("main", map[string]string{"a.yaml": deployment})
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
	req.Updates = cpuUpdate("300m")
	res, err := Apply(ctx, p, req)
	require.NoError(t, err)

	req.Updates = cpuUpdate("400m")
	req.Approved, err = previewEdits(ctx, p, req, true)
	require.NoError(t, err)
	require.Len(t, req.Approved, 2)
	assert.Equal(t, "100m", *req.Approved[0].From)
	assert.False(t, req.Approved[0].OpenPullRequest)
	assert.Equal(t, "300m", *req.Approved[1].From)
	assert.True(t, req.Approved[1].OpenPullRequest)

	for _, state := range []string{provider.StateOpen, provider.StateClosed} {
		if state == provider.StateClosed {
			p.SetPRState(res.PR.Number, state, false)
		}
		_, err = Apply(ctx, p, req)
		require.NoError(t, err, state)
	}
}
