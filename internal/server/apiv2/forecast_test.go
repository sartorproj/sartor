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

package apiv2

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/forecast"
)

func TestScalingForecast(t *testing.T) {
	atelier := atelierOf(newBackend(t), "cluster")
	atelier.Spec.Pricing = &autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "us-east-1"}
	c := newFleetTester(t, atelier, full())
	c.cluster("east", []*autoscalingv1alpha1.Tailoring{analyzed("", "apps", "web", "2"), analyzed("", "apps", "worker", "2")})
	fleettest.Forecast(t, c.db, "east", "apps", "Deployment", "web")

	var list WorkloadList
	c.get("/workloads", &list)
	require.Equal(t, []string{"east/apps/web", "east/apps/worker", home + "/apps/web"}, names(list.Items))
	assert.Nil(t, list.Items[1].Autoscaling)
	assert.Nil(t, list.Items[2].Autoscaling.Forecast)

	var one WorkloadDetail
	c.get(webOf("east"), &one)
	for _, a := range []*Autoscaling{list.Items[0].Autoscaling, one.Autoscaling} {
		require.NotNil(t, a)
		assert.Equal(t, []AutoscalingTarget{}, a.Targets, "no analysis has said anything about its targets")
		f := a.Forecast
		require.NotNil(t, f)
		assert.Equal(t, forecast.StateReady, f.State)
		assert.EqualValues(t, 2, *f.Pods)
		require.NotNil(t, f.Replay.ExtraCost)
		assert.Equal(t, "USD", f.Replay.ExtraCost.Currency)
		assert.Positive(t, f.Replay.ExtraCost.PerMonth)
	}

	var series ScalingForecastSeries
	c.get(webOf("east")+"/scaling-forecast", &series)
	assert.InDelta(t, 0.5, *series.CPUPerPod, 1e-9)
	require.Len(t, series.Measured, 1, "a gap is left out")
	assert.InDelta(t, 1.1, *series.Measured[0].ForecastCPUCores, 1e-9)
	require.Len(t, series.Forecast, 288, "what is only for the pods ahead is left out")
	assert.EqualValues(t, 2, series.Forecast[11].Pods)
	assert.EqualValues(t, 10, series.Forecast[11].PodsAhead, "it would need 12, but the maximum is 10")
	require.Len(t, series.Checks, 1)
	assert.Equal(t, series.Forecast[0].Time.Format(time.DateOnly), series.Checks[0].Day)
	assert.EqualValues(t, 20, series.Checks[0].Limits.MaxErrorPercent)

	for _, path := range []string{webOf(home), "/clusters/east/namespaces/apps/workloads/Deployment/worker"} {
		var empty ScalingForecastSeries
		c.get(path+"/scaling-forecast", &empty)
		assert.Equal(t, ScalingForecastSeries{Measured: []forecast.MeasuredPoint{}, Forecast: []forecast.Point{}, Checks: []forecast.DayCheck{}}, empty)
	}
}

func TestScalingForecast_DatabaseAway(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	c := newFleetTesterOn(t, databasetest.Connect(t, proxy.URL), atelierOf(newBackend(t), "cluster"), full())
	c.cluster("east", []*autoscalingv1alpha1.Tailoring{analyzed("", "apps", "web", "2")})
	fleettest.Forecast(t, c.db, "east", "apps", "Deployment", "web")
	var list WorkloadList
	c.get("/workloads", &list)
	require.NotNil(t, list.Items[0].Autoscaling)

	proxy.Cut()
	c.get("/workloads", &list)
	require.Equal(t, []string{"east/apps/web", home + "/apps/web"}, names(list.Items))
	assert.Nil(t, list.Items[0].Autoscaling)
}
