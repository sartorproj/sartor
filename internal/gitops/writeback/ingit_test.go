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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

const (
	lowersGit = "> [!WARNING]\n> **This pull request lowers values in Git.** The tables compare with what is running, and these values are others in Git:\n"
	otherGit  = "> [!NOTE]\n> **Git has other values than what is running.** The tables compare with what is running, and these values are others in Git:\n"
)

// TestApply_GitIsAhead writes to a file that has something else than what is running.
func TestApply_GitIsAhead(t *testing.T) {
	memory := func(request, limit string) []writer.ResourceUpdate {
		return []writer.ResourceUpdate{{ContainerName: "api", Requests: both("", request), Limits: both("", limit)}}
	}
	for name, tt := range map[string]struct {
		live    autoscalingv1alpha1.ResourceRequirements
		updates []writer.ResourceUpdate
		want    string
	}{
		"lower than Git": {resources("500m", "1Gi", "256Mi"), memory("768Mi", "768Mi"),
			lowersGit + "> - the memory limit of container `api` from 1Gi to 768Mi\n\n"},
		"higher than Git": {resources("250m", "1Gi", "1Gi"), []writer.ResourceUpdate{{ContainerName: "api", Requests: both("600m", "")}},
			otherGit + "> - the cpu request of container `api` from 500m to 600m\n\n"},
		"like Git":             {resources("500m", "1Gi", "1Gi"), memory("768Mi", "768Mi"), ""},
		"nothing changes":      {resources("500m", "512Mi", "512Mi"), memory("1Gi", "1Gi"), ""},
		"only Git has a limit": {autoscalingv1alpha1.ResourceRequirements{Requests: resources("500m", "1Gi", "1Gi").Requests}, memory("1Gi", "768Mi"), lowersGit + "> - the memory limit of container `api` from 1Gi to 768Mi\n\n"},
	} {
		for typ, content := range map[autoscalingv1alpha1.WriteBackType]string{
			autoscalingv1alpha1.WriteBackTypeRaw: rawExample, autoscalingv1alpha1.WriteBackTypeHelm: helmExample,
		} {
			t.Run(name+" "+string(typ), func(t *testing.T) {
				p := fake.New("main", map[string]string{correctionPath: content})
				req := baseRequest(typ, correctionPath, "api.resources")
				req.Body = "### Summary\n\n### Changes\n"
				req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": tt.live}
				req.Updates = tt.updates
				res, err := Apply(t.Context(), p, req)
				if tt.want == "" && name == "nothing changes" {
					require.NoError(t, err)
					assert.Empty(t, p.PullRequests())
					return
				}
				require.NoError(t, err)
				assert.Equal(t, "### Summary\n\n"+tt.want+"### Changes\n", p.Body(res.PR.Number))

				// An update compares with the base branch too, not with what it had before.
				req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: both("300m", ""), Limits: both("", "800Mi")}}
				_, err = Apply(t.Context(), p, req)
				require.NoError(t, err)
				if tt.live.Limits == nil || tt.live.Limits.Memory.String() != "1Gi" {
					assert.Contains(t, p.Body(res.PR.Number), "> - the memory limit of container `api` from 1Gi to 800Mi\n")
				} else {
					assert.NotContains(t, p.Body(res.PR.Number), "memory limit")
				}
			})
		}
	}
}

// TestCorrectOpen_GitIsAhead raises one value of a pull request and leaves another below Git.
func TestCorrectOpen_GitIsAhead(t *testing.T) {
	p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
	req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": resources("300m", "1Gi", "1Gi")}
	res, err := CorrectOpen(t.Context(), p, req, func(Plan) string { return "### Changes\n" })
	require.NoError(t, err)
	require.Equal(t, OutcomeUpdated, res.Outcome)
	assert.Contains(t, p.Body(res.PR.Number), lowersGit+"> - the cpu request of container `api` from 500m to 250m\n\n### Changes\n")
	assert.NotContains(t, p.Body(res.PR.Number), "> - the memory", "it has been set back")
}

// TestCheck_Lowered tells which values of an open pull request a fix sets back.
func TestCheck_Lowered(t *testing.T) {
	for name, tt := range map[string]struct {
		live autoscalingv1alpha1.ResourceRequirements
		want []string
	}{
		"Git is live": {resources("500m", "1Gi", "1Gi"), nil},
		"Git is ahead": {resources("500m", "1Gi", "256Mi"), []string{
			"the cpu request of container api from 500m in Git to 250m", "the memory request of container api from 1Gi in Git to 512Mi",
			"the memory limit of container api from 1Gi in Git to 512Mi",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p, req := openShrinking(t, autoscalingv1alpha1.WriteBackTypeRaw, rawExample)
			req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": tt.live}
			req.NoShrink, req.Raise = nil, &Raise{Why: "An alert"}
			req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Limits: both("", "300Mi")}}
			low, err := Check(t.Context(), p, req)
			require.NoError(t, err)
			got := make([]string, 0, len(low))
			for _, v := range low {
				got = append(got, v.Lowered())
			}
			assert.ElementsMatch(t, tt.want, got)
			if len(low) > 0 {
				back := BackTo(low)
				require.Len(t, back, 1)
				assert.Equal(t, "1Gi", back[0].Limits.Memory.String())
			}
		})
	}
}
