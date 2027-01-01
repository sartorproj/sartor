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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

func TestKeepFix(t *testing.T) {
	tl := mmTailoring("api")
	pr := &provider.PullRequest{Number: 7, URL: "https://example.com/7"}
	raise := func(name, memory string) {
		updates := []writer.ResourceUpdate{{ContainerName: name, Limits: &writer.ResourceValues{Memory: q(memory)}}}
		recordWrittenChange(&tl.Status, writeback.Request{Updates: updates, Raise: &writeback.Raise{Why: "Because of " + memory}},
			&writeback.Result{PR: pr, Raised: updates}, time.Now())
	}
	raise("app", "615Mi")
	raise("app", "600Mi")
	raise("proxy", "100Mi")
	tl.Status.PRNumber, tl.Status.PRUrl, tl.Status.PRState = 7, pr.URL, autoscalingv1alpha1.PRStateOpen
	require.Len(t, tl.Status.Changes, 1)
	require.Len(t, tl.Status.Changes[0].Fix.Values, 2)
	assert.Equal(t, "Because of 100Mi", fixReason(tl, writeback.Plan{}))

	plan := func(name, memory string) *writeback.Plan {
		return &writeback.Plan{Updates: []writer.ResourceUpdate{{
			ContainerName: name, Requests: &writer.ResourceValues{CPU: q("1"), Memory: q("50Mi")}, Limits: &writer.ResourceValues{Memory: q(memory)},
		}}}
	}
	lower := plan("app", "520Mi")
	limits := lower.Updates[0].Limits
	keepFix(tl, lower, false)
	assert.Equal(t, "615Mi", lower.Updates[0].Limits.Memory.String())
	assert.Equal(t, "50Mi", lower.Updates[0].Requests.Memory.String(), "nobody asked for a request")
	assert.Len(t, lower.Notes["app"], 1)
	assert.Equal(t, "520Mi", limits.Memory.String(), "the recommendation stays")

	higher := plan("app", "1Gi")
	keepFix(tl, higher, false)
	assert.Equal(t, "1Gi", higher.Updates[0].Limits.Memory.String())
	assert.Empty(t, higher.Notes)

	other := plan("other", "200Mi")
	keepFix(tl, other, false)
	assert.Equal(t, "200Mi", other.Updates[0].Limits.Memory.String())
	keepFix(tl, other, true)
	assert.Equal(t, "615Mi", other.Updates[0].Limits.Memory.String(), "all containers have the same values")

	before := &writeback.Hold{Why: "another reason"}
	assert.Contains(t, holdForFix(tl, &autoscalingv1alpha1.Atelier{}, nil).Why, "has a fix for an alert")
	assert.Contains(t, holdForFix(tl, &autoscalingv1alpha1.Atelier{}, before).Why, "has a fix for an alert")

	tl.Status.PRState = autoscalingv1alpha1.PRStateMerged
	assert.Same(t, before, holdForFix(tl, &autoscalingv1alpha1.Atelier{}, before))
	merged := plan("app", "520Mi")
	keepFix(tl, merged, false)
	assert.Equal(t, "520Mi", merged.Updates[0].Limits.Memory.String())
	assert.Empty(t, fixReason(tl, writeback.Plan{}))
}

// TestRestoredRecord has a normal change that wrote less, and then a fix in the same pull request that
// sets a part of it back.
func TestRestoredRecord(t *testing.T) {
	tl := mmTailoring("api")
	pr := &provider.PullRequest{Number: 7, URL: "https://example.com/7"}
	normal := []writer.ResourceUpdate{{
		ContainerName: "app", Requests: &writer.ResourceValues{CPU: q("100m"), Memory: q("32Mi")}, Limits: &writer.ResourceValues{Memory: q("39Mi")},
	}}
	recordWrittenChange(&tl.Status, writeback.Request{Updates: normal}, &writeback.Result{PR: pr}, time.Now())
	tl.Status.PRNumber, tl.Status.PRUrl, tl.Status.PRState = 7, pr.URL, autoscalingv1alpha1.PRStateOpen
	require.Equal(t, "39Mi", tl.Status.Changes[0].Written[0].Limits.Memory.String())

	raised := []writer.ResourceUpdate{{ContainerName: "app", Requests: &writer.ResourceValues{Memory: q("64Mi")}}}
	recordWrittenChange(&tl.Status, writeback.Request{Updates: raised, Raise: &writeback.Raise{Why: "An alert"}},
		&writeback.Result{PR: pr, Raised: raised}, time.Now())
	wrote := tl.Status.Changes[0].Written[0]
	assert.Equal(t, "64Mi", wrote.Requests.Memory.String())
	assert.Equal(t, "100m", wrote.Requests.CPU.String())

	// What a later normal analysis wants isn't what was written.
	recordWrittenChange(&tl.Status, writeback.Request{Updates: normal}, &writeback.Result{PR: pr, OnlyRaised: true}, time.Now())
	assert.Equal(t, "64Mi", tl.Status.Changes[0].Written[0].Requests.Memory.String())
}

func TestHigher(t *testing.T) {
	record := func(name, cpu, memory, limit string) autoscalingv1alpha1.ContainerResourcesRecord {
		value := func(v string) *resource.Quantity {
			if v == "" {
				return nil
			}
			return q(v)
		}
		r := autoscalingv1alpha1.ContainerResourcesRecord{Name: name}
		r.Requests = &autoscalingv1alpha1.ResourceValues{CPU: value(cpu), Memory: value(memory)}
		r.Limits = &autoscalingv1alpha1.ResourceValues{Memory: value(limit)}
		return r
	}
	type records = []autoscalingv1alpha1.ContainerResourcesRecord
	const more = "The pull request has more than this fix asked for by now: "
	for name, tt := range map[string]struct {
		fix, before, now records
		want             string
	}{
		"the same":         {records{record("app", "", "64Mi", "64Mi")}, records{record("app", "20m", "32Mi", "32Mi")}, records{record("app", "20m", "64Mi", "64Mi")}, ""},
		"more of it":       {records{record("app", "", "", "64Mi")}, nil, records{record("app", "", "", "80Mi")}, more + "a memory limit of 80Mi instead of 64Mi for the container app"},
		"something else":   {records{record("app", "", "", "64Mi")}, records{record("app", "20m", "", "32Mi")}, records{record("app", "30m", "", "64Mi")}, more + "a CPU request of 30m, up from 20m, for the container app"},
		"lower":            {records{record("app", "", "", "64Mi")}, records{record("app", "20m", "", "32Mi")}, records{record("app", "10m", "", "64Mi")}, ""},
		"another one":      {records{record("app", "", "", "64Mi")}, records{record("proxy", "20m", "", "")}, records{record("proxy", "30m", "", "")}, more + "a CPU request of 30m, up from 20m, for the container proxy"},
		"a new request":    {records{record("app", "", "", "64Mi")}, nil, records{record("app", "30m", "", "64Mi")}, more + "a CPU request of 30m, which wasn't set, for the container app"},
		"a new limit only": {records{record("app", "30m", "", "")}, nil, records{record("app", "30m", "", "64Mi")}, ""},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tt.want, Higher(tt.fix, tt.before, tt.now)) })
	}
}
