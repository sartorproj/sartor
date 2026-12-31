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
