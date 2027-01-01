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

package service

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
	"github.com/sartorproj/sartor/internal/store"
)

// recommendationPoint asks for milli CPU and 1 GiB per pod.
func recommendationPoint(at time.Time, replicas int32, milli int64) autoscalingv1alpha1.RecommendationPoint {
	mib := int64(1024)
	return autoscalingv1alpha1.RecommendationPoint{
		Time: metav1.NewTime(at), Replicas: &replicas, CPURequestMilli: &milli, MemoryRequestMiB: &mib,
	}
}

func resourceRecord(container, cpu, memory, cpuLimit string) autoscalingv1alpha1.ContainerResourcesRecord {
	quantity := func(s string) *resource.Quantity {
		if s == "" {
			return nil
		}
		q := resource.MustParse(s)
		return &q
	}
	r := autoscalingv1alpha1.ContainerResourcesRecord{Name: container}
	if cpu != "" || memory != "" {
		r.Requests = &autoscalingv1alpha1.ResourceValues{CPU: quantity(cpu), Memory: quantity(memory)}
	}
	if cpuLimit != "" {
		r.Limits = &autoscalingv1alpha1.ResourceValues{CPU: quantity(cpuLimit)}
	}
	return r
}

// mergedChange lowers a request from 2 to 0.5 cores and from 3 to 1 GiB in 4
// replicas, created an hour before it was merged.
func mergedChange(number int, at time.Time) autoscalingv1alpha1.ChangeRecord {
	replicas := int32(4)
	merged := metav1.NewTime(at)
	return autoscalingv1alpha1.ChangeRecord{
		Provider: "github", PRNumber: number, PRUrl: fmt.Sprintf("https://example.com/pull/%d", number),
		State: "merged", CreatedAt: metav1.NewTime(at.Add(-time.Hour)), MergedAt: &merged, Replicas: &replicas,
		Before:  []autoscalingv1alpha1.ContainerResourcesRecord{resourceRecord("app", "2", "3Gi", "")},
		Written: []autoscalingv1alpha1.ContainerResourcesRecord{resourceRecord("app", "500m", "1Gi", "")},
	}
}

func floats(values []*float64) []any {
	out := make([]any, len(values))
	for i, v := range values {
		if v != nil {
			out[i] = *v
		}
	}
	return out
}

func TestChangeSize(t *testing.T) {
	type records = []autoscalingv1alpha1.ContainerResourcesRecord
	for name, tt := range map[string]struct {
		before, written records
		cores, gib      float64
	}{
		"decrease":              {records{resourceRecord("app", "2", "3Gi", "")}, records{resourceRecord("app", "500m", "1Gi", "")}, -6, -8},
		"increase":              {records{resourceRecord("app", "500m", "1Gi", "")}, records{resourceRecord("app", "1", "2Gi", "")}, 2, 4},
		"only CPU written":      {records{resourceRecord("app", "2", "3Gi", "")}, records{resourceRecord("app", "1", "", "")}, -4, 0},
		"only limits written":   {records{resourceRecord("app", "2", "3Gi", "")}, records{resourceRecord("app", "", "", "1")}, 0, 0},
		"nothing requested":     {records{resourceRecord("app", "", "", "")}, records{resourceRecord("app", "1", "1Gi", "")}, 4, 4},
		"limit was the default": {records{resourceRecord("app", "", "1Gi", "2")}, records{resourceRecord("app", "1", "1Gi", "")}, -4, 0},
		"two containers": {
			records{resourceRecord("app", "2", "1Gi", ""), resourceRecord("sidecar", "1", "1Gi", "")},
			records{resourceRecord("sidecar", "500m", "1Gi", ""), resourceRecord("app", "1", "1Gi", "")}, -6, 0,
		},
	} {
		c := mergedChange(1, time.Now())
		c.Before, c.Written = tt.before, tt.written
		cores, gib := changeSize(&c)
		require.NotNil(t, cores, name)
		assert.InDelta(t, tt.cores, *cores, 1e-9, name)
		assert.InDelta(t, tt.gib, *gib, 1e-9, name)
	}

	c := mergedChange(1, time.Now())
	c.Replicas = nil
	cores, gib := changeSize(&c)
	assert.Nil(t, cores)
	assert.Nil(t, gib)
	c.PodSecondsPerDay = ptr.To[int64](43200) // Half a pod on average.
	cores, gib = changeSize(&c)
	assert.InDelta(t, -0.75, *cores, 1e-9)
	assert.InDelta(t, -1, *gib, 1e-9)
	c = mergedChange(1, time.Now())
	c.Before, c.Written = nil, nil
	cores, _ = changeSize(&c)
	assert.Nil(t, cores)
}

func TestFleetChanges(t *testing.T) {
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	at := func(hour float64) time.Time { return start.Add(time.Duration(hour * float64(time.Hour))) }
	timestamps := []int64{at(0).Unix(), at(1).Unix(), at(2).Unix(), at(3).Unix(), at(4).Unix()}

	api, web := fleetTailoring("example-api", "app"), fleetTailoring("example-web")
	closed, open := mergedChange(8, at(2)), mergedChange(9, at(2))
	closed.State, open.State, open.MergedAt = "closed", "open", nil
	api.Status.Changes = []autoscalingv1alpha1.ChangeRecord{open, closed, verifiedChange(7, at(3)), verifiedChange(6, at(-1))}
	// Merged before changes were recorded, and one that grows the requests.
	unsized, grown := mergedChange(3, at(0.5)), verifiedChange(4, at(2.5))
	unsized.Before, unsized.Written, unsized.Replicas = nil, nil, nil
	grown.Before, grown.Written = grown.Written, grown.Before
	grown.Provider = "gitlab"
	web.Status.Changes = []autoscalingv1alpha1.ChangeRecord{grown, unsized}

	got := fleetChanges([]autoscalingv1alpha1.Tailoring{web, api}, FleetQuery{}, start, timestamps)
	value := func(v float64) *float64 { return &v }
	assert.Equal(t, []FleetEvent{
		{Time: "2026-12-01T10:30:00Z", Type: "merged", ApplyWith: "pullRequest", Provider: "github", Number: 3, Verification: "AwaitingRollout", URL: "https://example.com/pull/3", Namespace: "apps", Tailoring: "example-web"},
		{Time: "2026-12-01T12:30:00Z", Type: "merged", ApplyWith: "pullRequest", Provider: "gitlab", Number: 4, Verification: "Verified", URL: "https://example.com/pull/4", Namespace: "apps", Tailoring: "example-web", CPUCores: value(6), MemoryGiB: value(8)},
		{Time: "2026-12-01T13:00:00Z", Type: "merged", ApplyWith: "pullRequest", Provider: "github", Number: 7, Verification: "Verified", URL: "https://example.com/pull/7", Namespace: "apps", Tailoring: "example-api", CPUCores: value(-6), MemoryGiB: value(-8)},
	}, got.Events)
	assert.Equal(t, "2026-12-01T08:00:00Z", got.EventsFrom, "the oldest record with values")
	assert.Equal(t, []any{0.0, 0.0, 0.0, 0.0, 0.0}, floats(got.Savings.CPUCores), "both take effect before 13:00")
	assert.Equal(t, "verified", got.Savings.Basis)

	api.Status.Changes = []autoscalingv1alpha1.ChangeRecord{verifiedChange(7, at(3)), verifiedChange(6, at(2))}
	api.Status.Changes[1].Before = []autoscalingv1alpha1.ContainerResourcesRecord{resourceRecord("app", "3500m", "5Gi", "")}
	api.Status.Changes[1].Written = []autoscalingv1alpha1.ContainerResourcesRecord{resourceRecord("app", "2", "3Gi", "")}
	got = fleetChanges([]autoscalingv1alpha1.Tailoring{api}, FleetQuery{}, start, timestamps)
	assert.Equal(t, []any{nil, 0.0, 6.0, 12.0, 12.0}, floats(got.Savings.CPUCores), "unknown before the first record")
	assert.Equal(t, []any{nil, 0.0, 8.0, 16.0, 16.0}, floats(got.Savings.MemoryGiB))

	api.Status.Changes[0].Verification = nil
	got = fleetChanges([]autoscalingv1alpha1.Tailoring{api}, FleetQuery{}, start, timestamps)
	assert.Equal(t, []any{nil, 0.0, 6.0, 6.0, 6.0}, floats(got.Savings.CPUCores), "not verified yet")
	assert.Len(t, got.Events, 2)

	// A full list of records may have dropped older ones.
	web.Status.Changes = nil
	for i := range autoscalingv1alpha1.MaxChangeRecords {
		web.Status.Changes = append(web.Status.Changes, mergedChange(20-i, at(4-0.1*float64(i))))
	}
	got = fleetChanges([]autoscalingv1alpha1.Tailoring{api, web}, FleetQuery{}, start, timestamps)
	assert.Equal(t, "2026-12-01T12:06:00Z", got.EventsFrom)
	assert.Equal(t, []any{nil, nil, nil}, floats(got.Savings.CPUCores[:3]))

	api.Status.Changes = nil
	got = fleetChanges([]autoscalingv1alpha1.Tailoring{api}, FleetQuery{}, start, timestamps)
	assert.Equal(t, FleetChanges{Events: []FleetEvent{}}, got, "no records is not zero savings")
}

func TestRecommendationOn(t *testing.T) {
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	noReplicas := recommendationPoint(day.Add(6*time.Hour), 1, 100)
	noReplicas.Replicas = nil
	runs := recommendationPoint(day, 1, 1000)
	runs.Replicas, runs.PodSecondsPerDay = nil, ptr.To[int64](43200)
	workload := func(name string, history ...autoscalingv1alpha1.RecommendationPoint) managedWorkload {
		return managedWorkload{WorkloadRef: metrics.WorkloadRef{Workload: metrics.Workload{Name: name}}, history: history}
	}
	names := func(refs []metrics.WorkloadRef) (out []string) {
		for _, r := range refs {
			out = append(out, r.Name)
		}
		return out
	}

	r := recommendationOn(day, []managedWorkload{
		workload("same-day", recommendationPoint(day.Add(-time.Minute), 9, 9000), recommendationPoint(day.Add(23*time.Hour), 2, 1500)),
		workload("two-days-old", recommendationPoint(day.Add(-48*time.Hour), 1, 250)),
		workload("three-days-old", recommendationPoint(day.Add(-48*time.Hour-time.Minute), 1, 100)),
		workload("next-day", recommendationPoint(day.Add(24*time.Hour), 1, 100)),
		workload("incomplete", recommendationPoint(day.Add(-24*time.Hour), 1, 500), noReplicas),
		workload("none"), workload("runs", runs),
	})
	assert.Equal(t, []string{"same-day", "two-days-old", "incomplete", "runs"}, names(r.recorded))
	assert.Equal(t, []string{"three-days-old", "next-day", "none"}, names(r.others))
	assert.InDelta(t, 2*1.5+0.25+0.5+0.5, r.cores, 1e-9)
	assert.InDelta(t, 4.5*(1<<30), r.bytes, 1e-9)
}

// Two workloads request 10 and 4 cores and GiB, and other pods 100 more.
// example-api has recommendations since yesterday, example-web since today.
func TestFleetReport_Recommended(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(12 * time.Hour)
		now := time.Now().UTC()
		today := now.Truncate(fleetDay)
		api, web := fleetTailoring("example-api", "app"), fleetTailoring("example-web", "app")
		api.Status.RecommendationHistory = []autoscalingv1alpha1.RecommendationPoint{
			recommendationPoint(today.Add(-3*time.Hour), 3, 2000), recommendationPoint(today.Add(3*time.Hour), 2, 2000),
		}
		web.Status.RecommendationHistory = []autoscalingv1alpha1.RecommendationPoint{recommendationPoint(today.Add(5*time.Hour), 1, 1000)}
		items := []autoscalingv1alpha1.Tailoring{api, web}

		var requestedOnly atomic.Int32
		var counterpartErr error
		source := &metricstest.FleetSource{GetFleetSeriesFunc: func(_ context.Context, q metrics.FleetQuery) (*metrics.FleetSeries, error) {
			v := 114.0
			if q.Workloads != nil {
				v = 0
				for _, w := range q.Workloads {
					v += map[string]float64{"example-api": 10, "example-web": 4}[w.Name]
				}
			}
			s := &metrics.FleetSeries{Timestamps: q.Steps()}
			for range s.Timestamps {
				b := v * bytesPerGiB
				s.CPU.Requested, s.Memory.Requested = append(s.CPU.Requested, &v), append(s.Memory.Requested, &b)
			}
			if q.RequestedOnly {
				requestedOnly.Add(1)
				if counterpartErr != nil {
					s.CPU.Requested = make([]*float64, len(s.Timestamps))
					s.Errors = []metrics.FleetSeriesError{{Resource: "cpu", Series: metrics.FleetRequested, Err: counterpartErr}}
				}
			}
			return s, nil
		}}
		get := func(raw string) *FleetReport {
			r, err := newFleetCache().report(t.Context(), source, "a", "", items, newFleetQuery(t, raw))
			require.NoError(t, err)
			return r
		}
		// Points of the day before yesterday, yesterday and today.
		points := func(values []*float64) []any {
			return floats([]*float64{values[130], values[131], values[154], values[155], values[167]})
		}

		r := get("")
		assert.Equal(t, []any{14.0, 14.0, 14.0, 14.0, 14.0}, points(r.CPU.Requested))
		assert.Equal(t, []any{nil, 6.0 + 4, 6.0 + 4, 4.0 + 1, 4.0 + 1}, points(r.CPU.Recommended), "example-web counts at its requests until it has a recommendation")
		assert.Equal(t, []any{nil, 3.0 + 4, 3.0 + 4, 2.0 + 1, 2.0 + 1}, points(r.Memory.Recommended))
		assert.Equal(t, today.Add(-fleetDay).Format(time.RFC3339), r.RecommendedFrom)
		assert.Equal(t, int32(1), requestedOnly.Load(), "only yesterday needs the requests of the others")

		r = get("scope=all")
		assert.Equal(t, []any{nil, 114.0 - 10 + 6, 114.0 - 10 + 6, 114.0 - 14 + 5, 114.0 - 14 + 5}, points(r.CPU.Recommended))

		// Filters apply to the recommendations too.
		assert.Nil(t, get("scope=all&namespace=other").CPU.Recommended)

		counterpartErr = errors.New("too many samples")
		r = get("")
		assert.Equal(t, []any{nil, nil, nil, 5.0, 5.0}, points(r.CPU.Recommended), "never a partial total")
		assert.Equal(t, []any{nil, 7.0, 7.0, 3.0, 3.0}, points(r.Memory.Recommended))
		assert.Equal(t, []FleetError{{Resource: "cpu", Series: "recommended", Message: "too many samples"}}, r.Errors)

		items[0].Status.RecommendationHistory, items[1].Status.RecommendationHistory = nil, nil
		r = get("")
		assert.Nil(t, r.CPU.Recommended)
		assert.Empty(t, r.RecommendedFrom)
	})
}

// Without data from the backend the requests of the other workloads are
// unknown; when only they have none, they had no pods.
func TestFleetReport_RecommendedWithoutData(t *testing.T) {
	day := metrics.FleetQuery{Start: time.Unix(0, 0), End: time.Unix(7200, 0), Step: time.Hour}
	v := 5.0
	done := make(chan struct{})
	close(done)
	r := dayRecommendation{
		recorded: make([]metrics.WorkloadRef, 1), others: make([]metrics.WorkloadRef, 1), cores: 2,
		part: &fleetPart{done: done, series: &metrics.FleetSeries{CPU: metrics.FleetResource{Requested: []*float64{&v, nil, nil}}}},
	}
	for scope, want := range map[string][]any{
		FleetScopeManaged: {2.0 + 5, 2.0, nil},
		FleetScopeAll:     {2.0, 2.0 + 5, nil},
	} {
		total := newFleetTotal(day.Steps())
		total.cpu.Requested = []*float64{&v, &v, nil}
		total.addRecommendation(day.Steps(), r, scope)
		assert.Equal(t, want, floats(total.cpu.recommended), scope)
	}
}

// TestFleetSavings_Cost has the default prices of an Atelier, and a change that saves 6 cores
// and 8 GiB.
func TestFleetSavings_Cost(t *testing.T) {
	cost := func(prices *autoscalingv1alpha1.PricingConfig) *FleetSavings {
		atelier := atelierFor("http://prometheus.example:9090")
		atelier.Spec.Pricing = prices
		c := newFakeClient(atelier)
		var p SavingsPricing
		New(Options{Store: store.Kubernetes{Client: c}, Cluster: c}).AddDefaultPrices(t.Context(), &p)
		s := &FleetSavings{CPUCores: []*float64{nil, ptrFloat(6)}, MemoryGiB: []*float64{nil, ptrFloat(8)}}
		s.addCost(p)
		return s
	}
	s := cost(&autoscalingv1alpha1.PricingConfig{CPUPerCoreHour: "0.03", MemoryPerGiBHour: "0.004"})
	require.Len(t, s.CostPerMonth, 2)
	assert.Nil(t, s.CostPerMonth[0], "unknown like the resources")
	assert.InDelta(t, (6*0.03+8*0.004)*730, *s.CostPerMonth[1], 1e-6)
	assert.Equal(t, "override", s.Pricing.Source)
	assert.Empty(t, s.Pricing.Note)

	s = cost(&autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "eu-west-1"})
	assert.Positive(t, *s.CostPerMonth[1])
	assert.Equal(t, []string{"static", "eu-west-1", "USD"}, []string{s.Pricing.Source, s.Pricing.Region, s.Pricing.Currency})

	// OpenCost is not configured, so the price table replaces it.
	s = cost(&autoscalingv1alpha1.PricingConfig{Source: "opencost", Provider: "aws"})
	assert.Positive(t, *s.CostPerMonth[1])
	assert.Equal(t, "static", s.Pricing.Source)
	assert.Contains(t, s.Pricing.Note, "OpenCost prices are not available")

	s = cost(&autoscalingv1alpha1.PricingConfig{CPUPerCoreHour: "0.03"})
	assert.InDelta(t, 6*0.03*730, *s.CostPerMonth[1], 1e-6)
	assert.Contains(t, s.Pricing.Note, "memory has no price")

	s = cost(&autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "example-1"})
	assert.Nil(t, s.CostPerMonth)
	assert.Contains(t, s.Pricing.Note, "example-1")

	s = cost(nil)
	assert.Nil(t, s.CostPerMonth)
	assert.Nil(t, s.Pricing)
}
