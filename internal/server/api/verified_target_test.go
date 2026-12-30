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

package api

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func TestVerifiedSavings_StayWithTheirTarget(t *testing.T) {
	merged := time.Now().Add(-time.Hour)
	tl := fleetTailoring("example-api", "app")
	tl.Spec.Target.Cluster = "east"
	tl.Status.Changes = []autoscalingv1alpha1.ChangeRecord{verifiedChange(1, merged)}
	observed(&tl)
	before := buildVerifiedSavingsReport([]autoscalingv1alpha1.Tailoring{tl}, SavingsPricing{})
	require.Positive(t, before.Totals.CPUCores)
	total := func(t *testing.T, tl *autoscalingv1alpha1.Tailoring) {
		t.Helper()
		got := buildVerifiedSavingsReport([]autoscalingv1alpha1.Tailoring{*tl}, SavingsPricing{})
		assert.InDelta(t, before.Totals.CPUCores, got.Totals.CPUCores, 1e-9)
		assert.Equal(t, "east", got.Changes[0].Cluster)
	}

	deleted := *tl.DeepCopy()
	gone(&deleted)
	total(t, &deleted)

	// The new target requests more than the pull request wrote for the old one.
	moved := *tl.DeepCopy()
	moved.Spec.Target.Name, moved.Spec.Target.Cluster = "example-web", "west"
	hideOtherTarget(&moved)
	total(t, &moved)
	target := moved.TargetIdentity()
	moved.Status.ObservedTarget = &target
	moved.Status.LastAnalysis = tl.Status.LastAnalysis.DeepCopy()
	moved.Status.LastAnalysis.Containers[0].Current = resourceRecord("app", "64", "64Gi", "").ResourceRequirements
	total(t, &moved)

	events := func(query string) []FleetEvent {
		return fleetChanges([]autoscalingv1alpha1.Tailoring{moved}, newFleetQuery(t, query), merged.Add(-time.Hour), nil).Events
	}
	assert.Len(t, events("cluster=east"), 1, "listed in the cluster it was made in")
	assert.Empty(t, events("cluster=west"))
}

func TestManagedWorkloads_WithoutDeletedTargets(t *testing.T) {
	web, deleted, pending := fleetTailoring("web", "app"), fleetTailoring("deleted", "app"), fleetTailoring("pending")
	observed(&web)
	observed(&deleted)
	gone(&deleted)
	pending.Status = autoscalingv1alpha1.TailoringStatus{}
	gone(&pending)
	managed, excluded := managedWorkloads([]*autoscalingv1alpha1.Tailoring{&web, &deleted, &pending}, "")
	require.Len(t, managed, 1)
	assert.Equal(t, "web", managed[0].Name)
	assert.Equal(t, FleetExcluded{NotAnalyzed: 1, TargetNotFound: 1}, excluded)
}
