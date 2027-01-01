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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

const scaledFile = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
      - name: api
        resources:
          requests: {cpu: 500m, memory: 1Gi}
---
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: api
spec:
  scaleTargetRef: {name: api}
  minReplicaCount: 2
  triggers:
    - type: cpu
      metadata: {type: Utilization, value: "70"}
`

const forecastTestURL = "http://sartor-forecast.agent.svc:8082/v1/default/api"

func triggerRequest() Request {
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, correctionPath, "")
	req.Body = writer.TargetLine(writer.TargetName{Kind: "Deployment", Name: "api", Namespace: "default"}) + "\n\nbody\n"
	req.Trigger = &TriggerEdit{
		Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: "api", Trigger: "sartor-forecast",
		Change:        writer.TriggerChange{URL: forecastTestURL, Fallback: new(int32(2))},
		Title:         "let KEDA scale on the forecast",
		Body:          req.Body,
		CommitMessage: "let KEDA scale on the forecast",
		Section:       "### Forecast of the cpu load\n\nIt can only add pods.\n",
	}
	return req
}

func TestApplyTrigger_Creates(t *testing.T) {
	ctx := context.Background()
	p := fake.New("main", map[string]string{correctionPath: scaledFile})
	req := triggerRequest()

	state, err := ReadTriggerAt(ctx, p, req, "main", autoscalingv1alpha1.AutoscalerKindScaledObject, "api", "sartor-forecast")
	require.NoError(t, err)
	assert.Equal(t, writer.TriggerState{Only: true}, state)

	first, err := ApplyTrigger(ctx, p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeCreated, first.Outcome)
	content, _ := p.File(req.Branch, correctionPath)
	assert.Contains(t, content, "type: metrics-api")
	assert.Contains(t, content, "url: \""+forecastTestURL+"\"")
	assert.Contains(t, content, "fallback:")
	base, _ := p.File("main", correctionPath)
	assert.NotContains(t, base, "metrics-api")
	body := p.Body(first.PR.Number)
	assert.Contains(t, body, forecastSectionStart)
	assert.Contains(t, body, "### Forecast of the cpu load")

	commits := p.Commits()
	again, err := ApplyTrigger(ctx, p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUnchanged, again.Outcome)
	assert.Equal(t, first.PR.Number, again.PR.Number)
	assert.Equal(t, commits, p.Commits())

	state, err = ReadTriggerAt(ctx, p, req, req.Branch, autoscalingv1alpha1.AutoscalerKindScaledObject, "api", "sartor-forecast")
	require.NoError(t, err)
	assert.True(t, state.Found && state.Only && state.HasFallback)
	require.NotNil(t, state.Fallback)
	assert.EqualValues(t, 2, *state.Fallback)
}

func TestApplyTrigger_IntoOpenPR(t *testing.T) {
	ctx := context.Background()
	p := fake.New("main", map[string]string{correctionPath: scaledFile})
	req := triggerRequest()
	req.Updates = []writer.ResourceUpdate{
		{ContainerName: "api", Requests: &writer.ResourceValues{CPU: q("250m")}},
	}
	opened, err := Apply(ctx, p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeCreated, opened.Outcome)

	updated, err := ApplyTrigger(ctx, p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUpdated, updated.Outcome)
	assert.Equal(t, opened.PR.Number, updated.PR.Number)
	content, _ := p.File(req.Branch, correctionPath)
	assert.Contains(t, content, "cpu: 250m")
	assert.Contains(t, content, "type: metrics-api")
	assert.Contains(t, p.Body(opened.PR.Number), "### Forecast of the cpu load")

	// A later right-sizing keeps the section of the trigger.
	req.Updates = []writer.ResourceUpdate{
		{ContainerName: "api", Requests: &writer.ResourceValues{CPU: q("300m")}},
	}
	again, err := Apply(ctx, p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUpdated, again.Outcome)
	assert.Contains(t, p.Body(opened.PR.Number), "### Forecast of the cpu load")
	assert.Contains(t, p.Body(opened.PR.Number), forecastSectionEnd)
}

func TestApplyTrigger_Removes(t *testing.T) {
	ctx := context.Background()
	p := fake.New("main", map[string]string{correctionPath: scaledFile})
	req := triggerRequest()
	created, err := ApplyTrigger(ctx, p, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeCreated, created.Outcome)

	req.Trigger.Change = writer.TriggerChange{RemoveFallback: true}
	req.Trigger.Section = "### Forecast of the cpu load\n\nThis pull request takes the trigger out.\n"
	req.Trigger.CommitMessage = "take the trigger out"
	updated, err := ApplyTrigger(ctx, p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUpdated, updated.Outcome)
	content, _ := p.File(req.Branch, correctionPath)
	assert.Equal(t, scaledFile, content, "the file is as it was")
	assert.Contains(t, p.Body(created.PR.Number), "takes the trigger out")
	assert.NotContains(t, p.Body(created.PR.Number), "It can only add pods.")

	req.Trigger.Section = ""
	updated, err = ApplyTrigger(ctx, p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUpdated, updated.Outcome, "only the description changes")
	assert.Empty(t, updated.CommitSHA)
	assert.NotContains(t, p.Body(created.PR.Number), forecastSectionStart)
}

func TestCorrectOpen_KeepsForecastSection(t *testing.T) {
	ctx := context.Background()
	p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
	body := "body\n\n" + forecastSectionStart + "\n### Forecast of the cpu load\n\nIt can only add pods.\n" +
		forecastSectionEnd + "\n"
	_, err := p.UpdatePullRequest(ctx, req.Repository, req.Change.PRNumber, "title", body)
	require.NoError(t, err)

	res, err := CorrectOpen(ctx, p, req, describe)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUpdated, res.Outcome)
	updated := p.Body(req.Change.PRNumber)
	assert.Contains(t, updated, "### Forecast of the cpu load")
	assert.NotContains(t, updated, "can be closed")
}

// failingCalls is a provider whose calls fail while a test says so.
type failingCalls struct {
	*fake.Provider
	commit, create, update error
	branch, read, find     error
	// beforeCreate runs before a pull request is opened.
	beforeCreate func()
}

func (f *failingCalls) GetBranchSHA(ctx context.Context, repo, branch string) (string, error) {
	if f.branch != nil {
		return "", f.branch
	}
	return f.Provider.GetBranchSHA(ctx, repo, branch)
}

func (f *failingCalls) GetFileContent(ctx context.Context, repo, path, ref string) ([]byte, error) {
	if f.read != nil {
		return nil, f.read
	}
	return f.Provider.GetFileContent(ctx, repo, path, ref)
}

func (f *failingCalls) FindOpenPullRequest(ctx context.Context, repo, head, base string) (*provider.PullRequest, error) {
	if f.find != nil {
		return nil, f.find
	}
	return f.Provider.FindOpenPullRequest(ctx, repo, head, base)
}

func (f *failingCalls) Commit(ctx context.Context, req provider.CommitRequest) (string, error) {
	if f.commit != nil {
		return "", f.commit
	}
	return f.Provider.Commit(ctx, req)
}

func (f *failingCalls) CreatePullRequest(ctx context.Context, req provider.CreatePRRequest) (*provider.PullRequest, error) {
	if f.beforeCreate != nil {
		f.beforeCreate()
	}
	if f.create != nil {
		return nil, f.create
	}
	return f.Provider.CreatePullRequest(ctx, req)
}

func (f *failingCalls) UpdatePullRequest(ctx context.Context, repo string, number int, title, body string) (*provider.PullRequest, error) {
	if f.update != nil {
		return nil, f.update
	}
	return f.Provider.UpdatePullRequest(ctx, repo, number, title, body)
}

func TestApplyTrigger_Fails(t *testing.T) {
	down := errors.New("down")
	files := map[string]string{correctionPath: scaledFile}
	t.Run("nothing to do", func(t *testing.T) {
		req := triggerRequest()
		req.Trigger = nil
		_, err := ApplyTrigger(t.Context(), fake.New("main", files), req)
		require.ErrorContains(t, err, "no trigger")
		_, err = ApplyTrigger(t.Context(), fake.New("main", files), Request{})
		require.Error(t, err)
	})
	t.Run("already gone", func(t *testing.T) {
		p, req := fake.New("main", files), triggerRequest()
		req.Trigger.Change = writer.TriggerChange{}
		res, err := ApplyTrigger(t.Context(), p, req)
		require.NoError(t, err)
		assert.Equal(t, OutcomeUnchanged, res.Outcome)
		assert.Zero(t, p.Commits())
	})
	t.Run("not in the file", func(t *testing.T) {
		p, req := fake.New("main", map[string]string{correctionPath: rawExample}), triggerRequest()
		_, err := ApplyTrigger(t.Context(), p, req)
		var why *writer.TargetsError
		require.ErrorAs(t, err, &why)
		assert.Equal(t, writer.ReasonAutoscalerNotInGit, why.Reason)
		assert.Empty(t, p.PullRequests())
	})
	t.Run("a new pull request", func(t *testing.T) {
		p := &failingCalls{Provider: fake.New("main", files), commit: down}
		_, err := ApplyTrigger(t.Context(), p, triggerRequest())
		require.ErrorIs(t, err, down)
		p.commit, p.create = nil, down
		_, err = ApplyTrigger(t.Context(), p, triggerRequest())
		require.ErrorIs(t, err, down)
		p.create = nil
		res, err := ApplyTrigger(t.Context(), p, triggerRequest())
		require.NoError(t, err)
		assert.Equal(t, OutcomeCreated, res.Outcome, "the next try goes on")
	})
	t.Run("somebody else opened it", func(t *testing.T) {
		p, req := &failingCalls{Provider: fake.New("main", files)}, triggerRequest()
		p.create = provider.ErrAlreadyExists
		_, err := ApplyTrigger(t.Context(), p, req)
		require.ErrorIs(t, err, provider.ErrAlreadyExists, "but it isn't there")

		p = &failingCalls{Provider: fake.New("main", files)}
		p.beforeCreate = func() {
			p.beforeCreate = nil
			_, err := p.Provider.CreatePullRequest(t.Context(), provider.CreatePRRequest{
				Repository: req.Repository, Title: "theirs", Body: req.Body, HeadBranch: req.Branch, BaseBranch: req.BaseBranch,
			})
			require.NoError(t, err)
			p.create = provider.ErrAlreadyExists
		}
		res, err := ApplyTrigger(t.Context(), p, req)
		require.NoError(t, err)
		assert.Equal(t, OutcomeUpdated, res.Outcome)
		assert.Contains(t, p.Body(res.PR.Number), "It can only add pods.")
	})
	t.Run("the open pull request", func(t *testing.T) {
		p, req := &failingCalls{Provider: fake.New("main", files)}, triggerRequest()
		_, err := ApplyTrigger(t.Context(), p, req)
		require.NoError(t, err)
		req.Trigger.Change.URL = "http://new.agent.svc:8082/v1/default/api"
		req.Trigger.Section = "### Another address\n"
		p.commit = down
		_, err = ApplyTrigger(t.Context(), p, req)
		require.ErrorIs(t, err, down)
		p.commit, p.update = nil, down
		_, err = ApplyTrigger(t.Context(), p, req)
		require.ErrorContains(t, err, "its description was not updated")
		p.update = nil
		res, err := ApplyTrigger(t.Context(), p, req)
		require.NoError(t, err)
		assert.Equal(t, OutcomeUpdated, res.Outcome, "the next try does the rest")
		assert.Empty(t, res.CommitSHA)
		assert.Contains(t, p.Body(res.PR.Number), "Another address")

		p.SetFile(req.Branch, correctionPath, rawExample)
		_, err = ApplyTrigger(t.Context(), p, req)
		require.ErrorContains(t, err, correctionPath)
	})
}

// When Git can't be read, nothing is written that is based on a guess.
func TestApplyTrigger_CantRead(t *testing.T) {
	down := errors.New("down")
	for _, open := range []bool{false, true} {
		p, req := &failingCalls{Provider: fake.New("main", map[string]string{correctionPath: scaledFile})}, triggerRequest()
		if open {
			_, err := ApplyTrigger(t.Context(), p, req)
			require.NoError(t, err)
			req.Trigger.Change.URL = "http://new.agent.svc:8082/v1/default/api"
		}
		commits := p.Commits()
		for _, fails := range []*error{&p.find, &p.read, &p.branch} {
			if open && fails == &p.branch {
				continue // The open pull request says what its head is.
			}
			*fails = down
			_, err := ApplyTrigger(t.Context(), p, req)
			require.ErrorIs(t, err, down)
			*fails = nil
		}
		assert.Equal(t, commits, p.Commits())
	}
	p := &failingCalls{Provider: fake.New("main", nil), read: down}
	_, err := ReadTriggerAt(t.Context(), p, triggerRequest(), "main", autoscalingv1alpha1.AutoscalerKindScaledObject, "api", "sartor-forecast")
	require.ErrorIs(t, err, down)
}

// Without the path of the triggers in Helm values, nobody can tell where they are.
func TestReadTriggerAt_HelmWithoutPath(t *testing.T) {
	req := triggerRequest()
	req.Type, req.HelmValuePath = autoscalingv1alpha1.WriteBackTypeHelm, "api.resources"
	p := fake.New("main", map[string]string{correctionPath: "api:\n  resources: {}\n"})
	_, err := ReadTriggerAt(t.Context(), p, req, "main", autoscalingv1alpha1.AutoscalerKindScaledObject, "api", "sartor-forecast")
	var why *writer.TargetsError
	require.ErrorAs(t, err, &why)
}

func TestReadTriggerAt_NoFile(t *testing.T) {
	_, err := ReadTriggerAt(t.Context(), fake.New("main", nil), triggerRequest(), "main",
		autoscalingv1alpha1.AutoscalerKindScaledObject, "api", "sartor-forecast")
	var why *writer.TargetsError
	require.ErrorAs(t, err, &why)
	assert.Equal(t, writer.ReasonAutoscalerNotInGit, why.Reason)
}

func TestForecastSection(t *testing.T) {
	assert.Empty(t, forecastSection("no markers"))
	assert.Empty(t, forecastSection(forecastSectionStart+"\nno end"))
	with := withForecastSection("text\n", "the section\n")
	assert.Equal(t, "the section", forecastSection(with))
	assert.Equal(t, "text\n", withForecastSection(with, ""))
	assert.Empty(t, withForecastSection(withForecastSection("", "x"), ""))
}
