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
	"fmt"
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

const helmValues = `# api chart values
api:
  resources:
    requests:
      cpu: 100m # keep me
      memory: 128Mi
`

const deployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
      - name: api
        resources:
          requests:
            cpu: 100m
            memory: 128Mi
`

func cpuUpdate(cpu string) []writer.ResourceUpdate {
	return []writer.ResourceUpdate{{ContainerName: "api", Requests: &writer.ResourceValues{CPU: q(cpu)}}}
}

func baseRequest(t autoscalingv1alpha1.WriteBackType, path, helmPath string) Request {
	return Request{
		Repository:    "acme/gitops",
		BaseBranch:    "main",
		Branch:        "sartor/default/api",
		Path:          path,
		Type:          t,
		HelmValuePath: helmPath,
		Target:        Target{Kind: "Deployment", Name: "api", Namespace: "default"},
		Containers:    []string{"api"},
		Title:         "right-size api",
		Body:          "body",
		CommitMessage: "right-size api",
	}
}

func TestApplyIsIdempotent(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		req   Request
		file  string
	}{
		{name: "helm", files: map[string]string{"apps/api/values.yaml": helmValues},
			req: baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "apps/api/values.yaml", "api.resources"), file: "apps/api/values.yaml"},
		{name: "raw", files: map[string]string{"apps/api/deploy.yaml": deployment},
			req: baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "apps/api/deploy.yaml", ""), file: "apps/api/deploy.yaml"},
		{name: "kustomize existing patch", files: map[string]string{"overlays/example/api-patch.yaml": deployment},
			req: baseRequest(autoscalingv1alpha1.WriteBackTypeKustomize, "overlays/example/api-patch.yaml", ""), file: "overlays/example/api-patch.yaml"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			p := fake.New("main", tt.files)

			tt.req.Updates = cpuUpdate("150m")
			first, err := Apply(ctx, p, tt.req)
			require.NoError(t, err)
			assert.Equal(t, OutcomeCreated, first.Outcome)
			content, _ := p.File(tt.req.Branch, tt.file)
			assert.Contains(t, content, "cpu: 150m")

			// Same recommendation again: no commit, no PR update, no second PR.
			commits := p.Commits()
			again, err := Apply(ctx, p, tt.req)
			require.NoError(t, err)
			assert.Equal(t, OutcomeUnchanged, again.Outcome)
			assert.Equal(t, first.PR.Number, again.PR.Number)
			assert.Equal(t, commits, p.Commits())

			// New recommendation: the same PR is updated.
			tt.req.Updates = cpuUpdate("180m")
			updated, err := Apply(ctx, p, tt.req)
			require.NoError(t, err)
			assert.Equal(t, OutcomeUpdated, updated.Outcome)
			assert.Equal(t, first.PR.Number, updated.PR.Number)
			content, _ = p.File(tt.req.Branch, tt.file)
			assert.Contains(t, content, "cpu: 180m")

			assert.Len(t, p.PullRequests(), 1, "exactly one PR per Tailoring")
			base, _ := p.File("main", tt.file)
			assert.Equal(t, tt.files[tt.file], base, "base branch is never written")
		})
	}
}

// TestApplyKeepsTheThrottlingWarningCurrent: the warning follows the signals
// although the values, and with them the files, stay the same.
func TestApplyKeepsTheThrottlingWarningCurrent(t *testing.T) {
	ctx := context.Background()
	p := fake.New("main", map[string]string{"values.yaml": helmValues})
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
	req.Updates = cpuUpdate("150m")
	first, err := Apply(ctx, p, req)
	require.NoError(t, err)
	edited := "An edited description\n\n### Changes\n"
	_, err = p.UpdatePullRequest(ctx, req.Repository, first.PR.Number, "An edited title", edited)
	require.NoError(t, err)
	commits := p.Commits()

	for _, undetected := range [][]string{{"api"}, {"api"}, nil, nil, {"api"}} {
		calls := len(p.Calls)
		before := p.Body(1)
		req.Undetected = undetected
		got, err := Apply(ctx, p, req)
		require.NoError(t, err)
		assert.Equal(t, OutcomeUnchanged, got.Outcome)
		assert.Empty(t, got.CommitSHA, "a commit would start the cooldown again")
		assert.Equal(t, commits, p.Commits())
		assert.Equal(t, "An edited title", got.PR.Title)
		assert.Equal(t, writer.WithThrottlingWarning(edited, undetected, ""), p.Body(1))
		assert.Equal(t, len(undetected) > 0, strings.Contains(p.Body(1), "was not detected due to lack of signal** for container `api`"))
		assert.Equal(t, before != p.Body(1), slices.Contains(p.Calls[calls:], "UpdatePullRequest 1"), "only written when it changes")
	}
}

func TestApplyReusesPRWhenCreateRaces(t *testing.T) {
	p := fake.New("main", map[string]string{"values.yaml": helmValues})
	p.CreatePRErr = &wrapErr{provider.ErrAlreadyExists}

	req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
	req.Updates = cpuUpdate("150m")
	res, err := Apply(context.Background(), p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUpdated, res.Outcome)
	assert.Len(t, p.PullRequests(), 1)
}

type wrapErr struct{ err error }

func (w *wrapErr) Error() string { return "create PR: " + w.err.Error() }
func (w *wrapErr) Unwrap() error { return w.err }

func TestApplyAfterMergeOpensNewPRFromFreshBase(t *testing.T) {
	ctx := context.Background()
	p := fake.New("main", map[string]string{"values.yaml": helmValues})
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
	req.Updates = cpuUpdate("150m")
	first, err := Apply(ctx, p, req)
	require.NoError(t, err)

	merged, _ := p.File(req.Branch, "values.yaml")
	p.SetFile("main", "values.yaml", merged)
	p.SetPRState(first.PR.Number, "closed", true)

	// The merged values are already on main: nothing to do.
	res, err := Apply(ctx, p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUnchanged, res.Outcome)
	assert.Nil(t, res.PR)

	req.Updates = cpuUpdate("200m")
	res, err = Apply(ctx, p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeCreated, res.Outcome)
	assert.Equal(t, 2, res.PR.Number)
	open := 0
	for _, pr := range p.PullRequests() {
		if pr.State == "open" {
			open++
		}
	}
	assert.Equal(t, 1, open)
}

func TestApplyRejectsInvalidRequestsBeforeTouchingGit(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Request)
		wantErr string
	}{
		{name: "missing helmValuePath", mutate: func(r *Request) { r.Type = autoscalingv1alpha1.WriteBackTypeHelm; r.HelmValuePath = "" },
			wantErr: "helmValuePath is required"},
		{name: "missing path", mutate: func(r *Request) { r.Path = "" }, wantErr: "path is required"},
		{name: "head equals base", mutate: func(r *Request) { r.Branch = "main" }, wantErr: "must differ"},
		{name: "unknown type", mutate: func(r *Request) { r.Type = "jsonnet" }, wantErr: "unsupported"},
		{name: "bad repository", mutate: func(r *Request) { r.Repository = "acme" }, wantErr: "invalid repository"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := fake.New("main", map[string]string{"deploy.yaml": deployment})
			req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "deploy.yaml", "")
			req.Updates = cpuUpdate("150m")
			tt.mutate(&req)
			_, err := Apply(context.Background(), p, req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Empty(t, p.Calls, "no Git call may happen for an invalid request")
		})
	}
}

func TestApplyErrorsWithoutWriting(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		req     Request
		updates []writer.ResourceUpdate
		wantErr string
	}{
		{
			name:    "helm path does not exist in values.yaml",
			files:   map[string]string{"values.yaml": helmValues},
			req:     baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "app.resources"),
			wantErr: "path not found",
		},
		{
			name:    "file missing",
			files:   map[string]string{},
			req:     baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "deploy.yaml", ""),
			wantErr: "not found",
		},
		{
			name:    "raw manifest for another workload",
			files:   map[string]string{"deploy.yaml": strings.Replace(deployment, "name: api\nspec", "name: web\nspec", 1)},
			req:     baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "deploy.yaml", ""),
			wantErr: `Deployment "api" not found`,
		},
		{
			name:    "kustomize patch missing",
			files:   map[string]string{"overlays/example/kustomization.yaml": "resources:\n- ../../base\n"},
			req:     baseRequest(autoscalingv1alpha1.WriteBackTypeKustomize, "overlays/example/api-patch.yaml", ""),
			wantErr: "not found",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := fake.New("main", tt.files)
			tt.req.Updates = tt.updates
			if tt.req.Updates == nil {
				tt.req.Updates = cpuUpdate("150m")
			}
			_, err := Apply(context.Background(), p, tt.req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Zero(t, p.Commits())
			assert.Empty(t, p.PullRequests())
		})
	}
}

// TestApplyHelmNeedsOneContainer: helmValuePath holds the values of one
// container, so Apply fails closed before any Git call unless the update is
// for the workload's only container.
func TestApplyHelmNeedsOneContainer(t *testing.T) {
	agent := writer.ResourceUpdate{ContainerName: "agent", Requests: &writer.ResourceValues{CPU: q("10m")}}
	const refused = "the pods run agent, api; list the other containers in spec.excludeContainers"
	tests := []struct {
		name       string
		containers []string
		updates    []writer.ResourceUpdate
		wantErr    string
	}{
		{name: "single container", containers: []string{"api"}, updates: cpuUpdate("150m")},
		{name: "two updates", containers: []string{"api", "agent"}, updates: append([]writer.ResourceUpdate{agent}, cpuUpdate("150m")...), wantErr: refused},
		{name: "one update but two containers", containers: []string{"api", "agent"}, updates: cpuUpdate("150m"), wantErr: refused},
		{name: "update for a container that is not listed", containers: []string{"api"}, updates: []writer.ResourceUpdate{agent}, wantErr: refused},
		{name: "containers unknown", updates: cpuUpdate("150m"), wantErr: "needs the names of the workload's containers"},
	}
	for _, liveFromPods := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("liveFromPods=%v/%s", liveFromPods, tt.name), func(t *testing.T) {
				p := fake.New("main", map[string]string{"values.yaml": helmValues})
				req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
				req.LiveFromPods, req.Containers, req.Updates = liveFromPods, tt.containers, tt.updates

				res, err := Apply(context.Background(), p, req)
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
					assert.Empty(t, p.Calls, "no Git call may happen")
					return
				}
				require.NoError(t, err)
				assert.Equal(t, OutcomeCreated, res.Outcome)
				content, _ := p.File(req.Branch, "values.yaml")
				assert.Contains(t, content, "cpu: 150m")
			})
		}
	}
}

// TestApplyRawAndKustomizeWriteSeveralContainers: the other write-back types
// find each container by name, so they are not limited to one.
func TestApplyRawAndKustomizeWriteSeveralContainers(t *testing.T) {
	manifest := deployment + "      - name: agent\n        resources:\n          requests:\n            cpu: 50m\n"
	for _, typ := range []autoscalingv1alpha1.WriteBackType{autoscalingv1alpha1.WriteBackTypeRaw, autoscalingv1alpha1.WriteBackTypeKustomize} {
		t.Run(string(typ), func(t *testing.T) {
			p := fake.New("main", map[string]string{"deploy.yaml": manifest})
			req := baseRequest(typ, "deploy.yaml", "")
			req.Containers = []string{"api", "agent"}
			req.Updates = append(cpuUpdate("150m"), writer.ResourceUpdate{ContainerName: "agent", Requests: &writer.ResourceValues{CPU: q("10m")}})
			_, err := Apply(context.Background(), p, req)
			require.NoError(t, err)
			content, _ := p.File(req.Branch, "deploy.yaml")
			want := strings.Replace(strings.Replace(manifest, "cpu: 100m", "cpu: 150m", 1), "cpu: 50m", "cpu: 10m", 1)
			assert.Equal(t, want, content)
		})
	}
}

func TestOpenPullRequestOfAnotherTarget(t *testing.T) {
	ctx := context.Background()
	describe := func(kind, namespace, name string) string {
		return writer.GeneratePRDescriptionDetailed(nil, writer.PRDescriptionOptions{TargetKind: kind, Namespace: namespace, TargetName: name})
	}
	for name, tt := range map[string]struct {
		body  string
		other bool
	}{
		"same target":          {body: describe("Deployment", "default", "api")},
		"edited around":        {body: "Please review.\r\n\r\n" + strings.ReplaceAll(describe("Deployment", "default", "api"), "\n", "\r\n")},
		"no line about it":     {body: "Rewritten by hand"},
		"other name":           {body: describe("Deployment", "default", "worker"), other: true},
		"other kind":           {body: describe("StatefulSet", "default", "api"), other: true},
		"other namespace":      {body: describe("Deployment", "jobs", "api"), other: true},
		"other, CRLF endings":  {body: strings.ReplaceAll(describe("Deployment", "jobs", "api"), "\n", "\r\n"), other: true},
		"name is only a start": {body: describe("Deployment", "default", "api-2"), other: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := fake.New("main", map[string]string{"values.yaml": helmValues})
			req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
			req.Updates, req.Body = cpuUpdate("150m"), tt.body
			_, err := Apply(ctx, p, req)
			require.NoError(t, err)

			commits := p.Commits()
			req.Updates = cpuUpdate("180m")
			result, err := Apply(ctx, p, req)
			if !tt.other {
				require.NoError(t, err)
				assert.Equal(t, OutcomeUpdated, result.Outcome)
				return
			}
			require.ErrorIs(t, err, ErrOtherTarget)
			assert.ErrorContains(t, err, "pull request #1 changes `")
			assert.Equal(t, commits, p.Commits(), "the pull request is left as it is")

			req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": resources("100m", "128Mi", "256Mi")}
			req.NoShrink = map[string]NoShrink{"api": {Memory: "the container was OOM-killed"}}
			_, err = CorrectOpen(ctx, p, req, func(Plan) string { return "" })
			require.ErrorIs(t, err, ErrOtherTarget)
			assert.Equal(t, commits, p.Commits())
		})
	}
}
