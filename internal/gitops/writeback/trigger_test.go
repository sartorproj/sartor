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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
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
