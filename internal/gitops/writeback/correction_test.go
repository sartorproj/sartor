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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

const (
	correctionPath = "apps/example-api.yaml"

	rawExample = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  replicas: 3 # reviewed
  template:
    spec:
      containers:
      - name: api
        resources:
          requests:
            cpu: 500m # keep me
            memory: 1Gi
          limits:
            memory: 1Gi
      - name: sidecar
        resources:
          requests:
            cpu: 100m
`
	helmExample = `api:
  resources:
    requests:
      cpu: 500m # keep me
      memory: 1Gi
    limits:
      memory: 1Gi
`
)

func resources(cpu, memory, memLimit string) autoscalingv1alpha1.ResourceRequirements {
	return autoscalingv1alpha1.ResourceRequirements{
		Requests: &autoscalingv1alpha1.ResourceValues{CPU: q(cpu), Memory: q(memory)},
		Limits:   &autoscalingv1alpha1.ResourceValues{Memory: q(memLimit)},
	}
}

// openShrinking opens a pull request that halves container api and returns
// the request of a later analysis that found it OOM-killed.
func openShrinking(t *testing.T, typ autoscalingv1alpha1.WriteBackType, content string, mutate ...func(*Request)) (*fake.Provider, Request) {
	t.Helper()
	p := fake.New("main", map[string]string{correctionPath: content})
	req := baseRequest(typ, correctionPath, "api.resources")
	for _, m := range mutate {
		m(&req)
	}
	req.Updates = []writer.ResourceUpdate{{
		ContainerName: "api",
		Requests:      &writer.ResourceValues{CPU: q("250m"), Memory: q("512Mi")},
		Limits:        &writer.ResourceValues{Memory: q("512Mi")},
	}}
	opened, err := Apply(context.Background(), p, req)
	require.NoError(t, err)
	req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": resources("500m", "1Gi", "1Gi")}
	req.NoShrink = map[string]NoShrink{"api": {Memory: "the container was OOM-killed"}}
	req.Change = &autoscalingv1alpha1.ChangeRecord{
		PRNumber: opened.PR.Number, PRUrl: opened.PR.URL,
		Before:  []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "api", ResourceRequirements: resources("500m", "1Gi", "1Gi")}},
		Written: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "api", ResourceRequirements: resources("250m", "512Mi", "512Mi")}},
	}
	return p, req
}

func describe(plan Plan) string {
	var b strings.Builder
	for _, u := range plan.Updates {
		fmt.Fprintf(&b, "%s: cpu %s, memory %s of %s\n", u.ContainerName, u.Requests.CPU, u.Requests.Memory, plan.Current[u.ContainerName].Memory)
	}
	return b.String()
}

func edit(p *fake.Provider, branch, from, to string) {
	content, _ := p.File(branch, correctionPath)
	p.SetFile(branch, correctionPath, strings.Replace(content, from, to, 1))
}

func TestCorrectOpen(t *testing.T) {
	for typ, content := range map[autoscalingv1alpha1.WriteBackType]string{
		autoscalingv1alpha1.WriteBackTypeRaw:       rawExample,
		autoscalingv1alpha1.WriteBackTypeKustomize: rawExample,
		autoscalingv1alpha1.WriteBackTypeHelm:      helmExample,
	} {
		t.Run(string(typ), func(t *testing.T) {
			ctx := context.Background()
			p, req := openShrinking(t, typ, content)
			require.True(t, OpenLowers(req))

			res, err := CorrectOpen(ctx, p, req, describe)
			require.NoError(t, err)
			assert.Equal(t, OutcomeUpdated, res.Outcome)
			assert.NotEmpty(t, res.CommitSHA)
			assert.Equal(t, []string{
				"the memory limit of container api from 1Gi to 512Mi, because the container was OOM-killed",
				"the memory request of container api from 1Gi to 512Mi, because the container was OOM-killed",
			}, res.Shortfall.Corrected)
			assert.Empty(t, res.Shortfall.Kept)

			got, _ := p.File(req.Branch, correctionPath)
			assert.Equal(t, strings.Replace(content, "cpu: 500m", "cpu: 250m", 1), got, "only the memory is set back")
			body := p.Body(res.PR.Number)
			assert.Contains(t, body, "api: cpu 250m, memory 1Gi of 1Gi\n")
			assert.Contains(t, body, "no longer lowers:**\n\n- the memory limit of container api")
			assert.NotContains(t, body, "can be closed")

			// Again: there is nothing left to correct.
			calls, commits := p.CallCount("UpdatePullRequest"), p.Commits()
			res, err = CorrectOpen(ctx, p, req, describe)
			require.NoError(t, err)
			assert.Equal(t, OutcomeUnchanged, res.Outcome)
			assert.Nil(t, res.PR)
			assert.Equal(t, commits, p.Commits())
			assert.Equal(t, calls, p.CallCount("UpdatePullRequest"))
		})
	}
}

func TestCorrectOpen_NothingLeftToChange(t *testing.T) {
	p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
	req.NoShrink = map[string]NoShrink{"api": {CPU: "the container was throttled", Memory: "the container was OOM-killed"}}
	res, err := CorrectOpen(context.Background(), p, req, describe)
	require.NoError(t, err)
	got, _ := p.File(req.Branch, correctionPath)
	assert.Equal(t, rawExample, got)
	assert.Contains(t, p.Body(res.PR.Number), "can be closed")
	assert.Equal(t, "open", p.PullRequests()[0].State, "closing it is up to the reviewer")
}

// TestCorrectOpen_KeepsWhatOthersPushed: other people's commits stay, and so
// do values Sartor did not write, even when they are too low.
func TestCorrectOpen_KeepsWhatOthersPushed(t *testing.T) {
	ctx := context.Background()

	t.Run("another line", func(t *testing.T) {
		p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
		edit(p, req.Branch, "replicas: 3", "replicas: 5")
		res, err := CorrectOpen(ctx, p, req, describe)
		require.NoError(t, err)
		assert.Equal(t, OutcomeUpdated, res.Outcome)
		got, _ := p.File(req.Branch, correctionPath)
		assert.Contains(t, got, "replicas: 5")
		assert.NotContains(t, got, "512Mi")
	})

	t.Run("while the correction is made", func(t *testing.T) {
		p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
		p.BeforeCommit = func() { edit(p, req.Branch, "replicas: 3", "replicas: 5") }
		_, err := CorrectOpen(ctx, p, req, describe)
		require.NoError(t, err)
		got, _ := p.File(req.Branch, correctionPath)
		assert.Contains(t, got, "replicas: 5")
		assert.NotContains(t, got, "512Mi")
	})

	t.Run("a value that is still too low", func(t *testing.T) {
		p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
		edit(p, req.Branch, "memory: 512Mi", "memory: 256Mi")
		before, _ := p.File(req.Branch, correctionPath)
		commits := p.Commits()
		res, err := CorrectOpen(ctx, p, req, describe)
		require.NoError(t, err)
		assert.Equal(t, commits, p.Commits())
		after, _ := p.File(req.Branch, correctionPath)
		assert.Equal(t, before, after)
		require.NotNil(t, res.PR)
		assert.Equal(t, []string{
			"the memory limit of container api from 1Gi to 512Mi", "the memory request of container api from 1Gi to 256Mi",
		}, res.Shortfall.Kept, "the limit alone is not set back: the pair belongs to somebody else")
	})

	t.Run("a value that is high enough", func(t *testing.T) {
		p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
		edit(p, req.Branch, "memory: 512Mi", "memory: 2Gi")
		edit(p, req.Branch, "memory: 512Mi", "memory: 2Gi")
		res, err := CorrectOpen(ctx, p, req, describe)
		require.NoError(t, err)
		assert.Equal(t, &Shortfall{}, res.Shortfall)
	})

	t.Run("opened before changes were recorded", func(t *testing.T) {
		p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
		req.Change = nil
		require.True(t, OpenLowers(req), "only Git can tell")
		commits := p.Commits()
		res, err := CorrectOpen(ctx, p, req, describe)
		require.NoError(t, err)
		assert.Equal(t, commits, p.Commits())
		assert.Len(t, res.Shortfall.Kept, 2)
	})
}

func TestCorrectOpen_WithoutOpenPullRequest(t *testing.T) {
	p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
	p.SetPRState(1, "closed", true)
	commits := p.Commits()
	res, err := CorrectOpen(context.Background(), p, req, describe)
	require.NoError(t, err)
	assert.Nil(t, res.PR)
	assert.Equal(t, commits, p.Commits())
	assert.Len(t, p.PullRequests(), 1, "it never opens one")
}

// TestApply_CorrectsSkippedContainers: an update of the open pull request for
// one container sets back what it lowered for a container that is skipped now.
func TestApply_CorrectsSkippedContainers(t *testing.T) {
	p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
	req.Updates = []writer.ResourceUpdate{{ContainerName: "sidecar", Requests: &writer.ResourceValues{CPU: q("50m")}}}
	res, err := Apply(context.Background(), p, req)
	require.NoError(t, err)
	got, _ := p.File(req.Branch, correctionPath)
	assert.Contains(t, got, "cpu: 50m")
	assert.NotContains(t, got, "512Mi")
	assert.Len(t, res.Shortfall.Corrections, 1)
	assert.Contains(t, p.Body(res.PR.Number), "Set back to the running values.")
}

func TestApply_DoesNotUndoConcurrentPushes(t *testing.T) {
	p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
	req.NoShrink = nil
	req.Updates[0].Requests.CPU = q("300m")
	p.BeforeCommit = func() { edit(p, req.Branch, "replicas: 3", "replicas: 5") }
	_, err := Apply(context.Background(), p, req)
	require.NoError(t, err)
	got, _ := p.File(req.Branch, correctionPath)
	assert.Contains(t, got, "replicas: 5")
	assert.Contains(t, got, "cpu: 300m")
}

func TestOpenLowers(t *testing.T) {
	_, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
	req.NoShrink = map[string]NoShrink{"sidecar": {CPU: "the container was throttled"}}
	assert.False(t, OpenLowers(req), "the pull request does not touch it")
	req.NoShrink = map[string]NoShrink{"api": {CPU: "the container was throttled"}}
	assert.True(t, OpenLowers(req))
	req.Change.Written[0].Requests.CPU = q("500m")
	assert.False(t, OpenLowers(req))
	req.Change.Written[0].Limits.CPU = q("400m")
	assert.True(t, OpenLowers(req), "a limit below the request of a container that runs without one")
}

func TestCorrectOpen_RaisesToWhatIsNeeded(t *testing.T) {
	need := func(cpu, memory, memLimit string) writer.ResourceUpdate {
		return writer.ResourceUpdate{Requests: &writer.ResourceValues{CPU: q(cpu), Memory: q(memory)}, Limits: &writer.ResourceValues{Memory: q(memLimit)}}
	}
	for name, tt := range map[string]struct {
		need   writer.ResourceUpdate
		before func(p *fake.Provider, branch string)
		// want has the cpu request, memory request and memory limit, or none without a commit.
		want     []string
		edited   int
		canClose bool
		body     string
	}{
		"only memory":          {need: need("250m", "768Mi", "900Mi"), want: []string{"250m", "768Mi", "900Mi"}},
		"only cpu":             {need: need("300m", "512Mi", "512Mi"), want: []string{"300m", "512Mi", "512Mi"}},
		"exactly 10%":          {need: need("275m", "512Mi", "512Mi"), want: []string{"275m", "512Mi", "512Mi"}},
		"less than 10%":        {need: need("274m", "563Mi", "563Mi")},
		"lower":                {need: need("100m", "256Mi", "256Mi")},
		"the limit fits":       {need: need("250m", "600Mi", "562Mi"), want: []string{"250m", "600Mi", "562Mi"}},
		"everything as before": {need: need("500m", "1Gi", "1Gi"), want: []string{"500m", "1Gi", "1Gi"}, canClose: true, body: "no longer changes any request or limit and can be closed"},
		"hardly a change":      {need: need("450m", "900Mi", "1Gi"), want: []string{"450m", "900Mi", "1Gi"}, canClose: true, body: "less than 20%, so it can be closed"},
		"somebody set the memory": {
			need:   need("400m", "768Mi", "768Mi"),
			before: func(p *fake.Provider, branch string) { edit(p, branch, "memory: 512Mi", "memory: 400Mi") },
			want:   []string{"400m", "400Mi", "512Mi"}, edited: 2,
		},
		"somebody raised it": {
			need: need("250m", "768Mi", "768Mi"),
			before: func(p *fake.Provider, branch string) {
				edit(p, branch, "memory: 512Mi", "memory: 2Gi")
				edit(p, branch, "memory: 512Mi", "memory: 2Gi")
			},
		},
	} {
		for typ, content := range map[autoscalingv1alpha1.WriteBackType]string{
			autoscalingv1alpha1.WriteBackTypeRaw: rawExample, autoscalingv1alpha1.WriteBackTypeHelm: helmExample,
		} {
			t.Run(name+"/"+string(typ), func(t *testing.T) {
				p, req := openShrinking(t, typ, content)
				req.NoShrink, req.MinChangePercent = nil, 20
				req.Needed = map[string]writer.ResourceUpdate{"api": tt.need}
				if tt.before != nil {
					tt.before(p, req.Branch)
				}
				before, _ := p.File(req.Branch, correctionPath)
				commits := p.Commits()
				res := &Result{}
				if OpenLowers(req) {
					var err error
					res, err = CorrectOpen(t.Context(), p, req, describe)
					require.NoError(t, err)
				}
				got, _ := p.File(req.Branch, correctionPath)
				if tt.want == nil {
					assert.Equal(t, before, got)
					assert.Equal(t, commits, p.Commits())
					return
				}
				assert.Equal(t, commits+1, p.Commits())
				main, _ := p.File("main", correctionPath)
				at := strings.Index(main, "api")
				want := main[at:]
				want = strings.Replace(want, "cpu: 500m", "cpu: "+tt.want[0], 1)
				want = strings.Replace(want, "memory: 1Gi", "memory: <request>", 1)
				want = strings.Replace(want, "memory: 1Gi", "memory: "+tt.want[2], 1)
				want = strings.Replace(want, "<request>", tt.want[1], 1)
				assert.Equal(t, main[:at]+want, got)
				assert.Len(t, res.Shortfall.Edited, tt.edited)
				assert.Equal(t, tt.canClose, res.Shortfall.CanClose)
				assert.Contains(t, p.Body(res.PR.Number), tt.body)
			})
		}
	}
}

// Somebody asked for the values because of an alert, so Sartor doesn't say that they can go.
func TestCorrectOpen_FixStaysOpen(t *testing.T) {
	for _, fix := range []*autoscalingv1alpha1.ChangeFix{nil, {}} {
		p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
		req.NoShrink, req.MinChangePercent, req.Change.Fix = nil, 20, fix
		req.Needed = map[string]writer.ResourceUpdate{"api": {
			Requests: &writer.ResourceValues{CPU: q("450m"), Memory: q("1Gi")}, Limits: &writer.ResourceValues{Memory: q("1Gi")},
		}}
		res, err := CorrectOpen(t.Context(), p, req, describe)
		require.NoError(t, err)
		assert.Equal(t, fix == nil, res.Shortfall.CanClose)
		assert.Equal(t, fix == nil, strings.Contains(p.Body(1), "can be closed"), p.Body(1))
	}
}
