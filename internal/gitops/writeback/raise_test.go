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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

func TestRaise(t *testing.T) {
	for _, tt := range []struct{ request, limit, fileRequest, fileLimit, wantRequest, wantLimit string }{
		{"200Mi", "300Mi", "100Mi", "200Mi", "200Mi", "300Mi"},
		{"200Mi", "300Mi", "", "", "200Mi", "300Mi"},
		{"200Mi", "300Mi", "200Mi", "300Mi", "", ""},
		{"200Mi", "300Mi", "400Mi", "500Mi", "", ""},
		{"200Mi", "300Mi", "400Mi", "", "", ""},           // The limit would be below the request.
		{"200Mi", "", "100Mi", "150Mi", "200Mi", "200Mi"}, // The request would be above the limit.
		{"200Mi", "300Mi", "100Mi", "400Mi", "200Mi", ""},
		{"", "300Mi", "100Mi", "200Mi", "", "300Mi"},
	} {
		of := func(s string) *resource.Quantity {
			if s == "" {
				return nil
			}
			return new(resource.MustParse(s))
		}
		text := func(q *resource.Quantity) string {
			if q == nil {
				return ""
			}
			return q.String()
		}
		request, limit := raise(of(tt.request), of(tt.limit), of(tt.fileRequest), of(tt.fileLimit))
		assert.Equal(t, [2]string{tt.wantRequest, tt.wantLimit}, [2]string{text(request), text(limit)}, "%+v", tt)
	}
}

func TestApply_OnlyRaises(t *testing.T) {
	request := func(cpu, memory string) Request {
		req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
		req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: &writer.ResourceValues{CPU: q(cpu), Memory: q(memory)}}}
		req.Raise = &Raise{Describe: func(p Plan) string {
			body := "Why:"
			for _, u := range p.Updates {
				body += fmt.Sprintf(" %s cpu=%v memory=%v", u.ContainerName, u.Requests.CPU, u.Requests.Memory)
			}
			return body
		}}
		return req
	}
	p := fake.New("main", map[string]string{"values.yaml": helmValues}) // 100m and 128Mi

	result, err := Apply(t.Context(), p, request("100m", "64Mi"))
	require.NoError(t, err)
	assert.Nil(t, result.PR, "Git has it all")
	assert.Zero(t, p.Commits())

	_, err = Apply(t.Context(), p, request("50m", "256Mi"))
	require.NoError(t, err)
	content, ok := p.File("sartor/default/api", "values.yaml")
	require.True(t, ok)
	assert.Contains(t, content, "cpu: 100m # keep me")
	assert.Contains(t, content, "memory: 256Mi")
	assert.Contains(t, p.Body(1), "memory=256Mi")
	assert.NotContains(t, p.Body(1), "50m", "it says only what it does")

	// The open one has more than the next request.
	commits := p.Commits()
	_, err = Apply(t.Context(), p, request("50m", "200Mi"))
	require.NoError(t, err)
	assert.Equal(t, commits, p.Commits())
	assert.Len(t, p.PullRequests(), 1)
}

func TestApply_RaiseUnreadable(t *testing.T) {
	for name, content := range map[string]string{"not YAML": "api: [", "other values": "api:\n  resources: none\n"} {
		req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
		req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: &writer.ResourceValues{Memory: q("256Mi")}}}
		req.Raise = &Raise{Describe: func(Plan) string { return "" }}
		p := fake.New("main", map[string]string{"values.yaml": content})
		_, err := Apply(t.Context(), p, req)
		require.ErrorContains(t, err, "values.yaml", name)
		assert.Zero(t, p.Commits())
	}
}

// The bounds, targets and containers of a normal change can be lower than what Git has.
func TestApply_RaiseOnlyResources(t *testing.T) {
	const manifest = `apiVersion: apps/v1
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
              memory: 128Mi
            limits:
              memory: 256Mi
---
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: api
spec:
  targetRef:
    kind: Deployment
    name: api
  resourcePolicy:
    containerPolicies:
      - containerName: api
        minAllowed:
          memory: 200Mi
`
	request := func(limit string) Request {
		req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "web.yaml", "")
		req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Limits: &writer.ResourceValues{Memory: q(limit)}}}
		req.VPABounds = map[string]map[string]writer.VPABounds{"api": {"api": {MinAllowed: &writer.ResourceValues{Memory: q("100Mi")}}}}
		req.Raise = &Raise{Describe: func(Plan) string { return "" }}
		return req
	}
	p := fake.New("main", map[string]string{"web.yaml": manifest})
	result, err := Apply(t.Context(), p, request("154Mi"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeUnchanged, result.Outcome)
	assert.True(t, result.Higher)
	assert.Empty(t, p.PullRequests())
	assert.Zero(t, p.Commits())

	result, err = Apply(t.Context(), p, request("300Mi"))
	require.NoError(t, err)
	assert.False(t, result.Higher)
	content, _ := p.File("sartor/default/api", "web.yaml")
	assert.Contains(t, content, "memory: 300Mi")
	assert.Contains(t, content, "memory: 200Mi")

	commits := p.Commits()
	result, err = Apply(t.Context(), p, request("280Mi"))
	require.NoError(t, err)
	assert.Equal(t, OutcomeUnchanged, result.Outcome)
	assert.True(t, result.Higher)
	require.NotNil(t, result.PR)
	assert.Equal(t, commits, p.Commits())
}

// TestPreview_OnlyRaises shows somebody who approves a fix exactly what it writes.
func TestPreview_OnlyRaises(t *testing.T) {
	const (
		cpu     = "spec.template.spec.containers[name=api].resources.requests.cpu of Deployment api in a.yaml "
		maximum = "spec.resourcePolicy.containerPolicies[containerName=api].maxAllowed.cpu of VerticalPodAutoscaler api in a.yaml "
	)
	for name, tt := range map[string]struct {
		file, cpu string
		want      []string
	}{
		"a bound in the way":      {deployment + vpaForAPI, "300m", []string{cpu + "from 100m to 300m", maximum + "from 200m to 300m"}},
		"a percentage stays":      {deployment + scaledObjectForAPI, "300m", []string{cpu + "from 100m to 300m"}},
		"Git has more":            {deployment + vpaForAPI, "50m", nil},
		"Git has the same":        {deployment, "100m", nil},
		"a bound that is no less": {deployment + vpaForAPI, "150m", []string{cpu + "from 100m to 150m"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := fake.New("main", map[string]string{"a.yaml": tt.file})
			req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
			req.Updates = cpuUpdate(tt.cpu)
			req.Raise = &Raise{Describe: func(Plan) string { return "" }}
			edits, err := previewEdits(t.Context(), p, req, false)
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.want, editLines(edits))
			assert.Zero(t, p.Commits())

			req.Approved = append([]FileEdit{}, edits...)
			_, err = Apply(t.Context(), p, req)
			require.NoError(t, err)
			assert.Equal(t, len(tt.want) > 0, len(p.PullRequests()) == 1)

			// The open pull request has it all now.
			edits, err = previewEdits(t.Context(), p, req, false)
			require.NoError(t, err)
			assert.Empty(t, edits)
			if len(tt.want) == 0 {
				return
			}
			req.Updates = cpuUpdate("400m")
			edits, err = previewEdits(t.Context(), p, req, false)
			require.NoError(t, err)
			require.NotEmpty(t, edits)
			_, err = Apply(t.Context(), p, req)
			var more *NotApprovedError
			require.ErrorAs(t, err, &more, "only the first values were approved")
			req.Approved = edits
			_, err = Apply(t.Context(), p, req)
			require.NoError(t, err)
		})
	}
}

// TestRaising has an open pull request, which doesn't count.
func TestRaising(t *testing.T) {
	p := fake.New("main", map[string]string{"values.yaml": helmValues}) // 100m and 128Mi
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
	req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: &writer.ResourceValues{CPU: q("50m"), Memory: q("256Mi")}}}
	req.Raise = &Raise{Describe: func(Plan) string { return "" }}
	for range 2 {
		updates, err := Raising(t.Context(), p, req)
		require.NoError(t, err)
		require.Len(t, updates, 1)
		assert.Nil(t, updates[0].Requests.CPU, "Git has more")
		assert.Equal(t, "256Mi", updates[0].Requests.Memory.String())
		_, err = Apply(t.Context(), p, req)
		require.NoError(t, err)
	}
	req.Path = "away.yaml"
	_, err := Raising(t.Context(), p, req)
	require.Error(t, err)
	req.BaseBranch = "away"
	_, err = Raising(t.Context(), p, req)
	require.Error(t, err)
	req.Repository = ""
	_, err = Raising(t.Context(), p, req)
	require.Error(t, err)
}
