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
	"cmp"
	"context"
	"errors"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/service"
)

func (h *handler) GetScalingForecast(ctx context.Context, r GetScalingForecastRequestObject) (GetScalingForecastResponseObject, error) {
	found, err := h.workloadAt(ctx, path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component})
	if err != nil {
		return nil, err
	}
	if h.Fleet == nil {
		return GetScalingForecast200JSONResponse(forecast.Series{
			Measured: []forecast.MeasuredPoint{}, Forecast: []forecast.Point{}, Checks: []forecast.DayCheck{},
		}), nil
	}
	series, err := h.Fleet.ScalingForecast(ctx, policies.Workload(found.Workload))
	if err != nil {
		return nil, err
	}
	return GetScalingForecast200JSONResponse(*series), nil
}

// addForecasts adds to each workload what is known about its forecast, if that is turned
// on. found are the same workloads. While the database is away, nothing is known.
func (h *handler) addForecasts(ctx context.Context, workloads []Workload, found []managed, prices service.SavingsPricing) error {
	if h.Fleet == nil {
		return nil
	}
	keys := make([]policies.Workload, 0, len(found))
	for _, w := range found {
		keys = append(keys, policies.Workload(w.Workload))
	}
	reports, err := h.Fleet.Forecasts(ctx, keys)
	if errors.Is(err, database.ErrUnavailable) {
		return nil
	}
	if err != nil {
		return err
	}
	for i, key := range keys {
		report, ok := reports[key]
		if !ok {
			continue
		}
		t := found[i].tailoring
		if report.Replay != nil {
			report.Replay.ExtraCost = service.ForecastCost(t, report.Replay, prices)
		}
		if workloads[i].Autoscaling == nil {
			workloads[i].Autoscaling = &Autoscaling{
				UtilizationTargets: autoscalingv1alpha1.UtilizationTargetsKeep, CPURequestFloor: autoscalingv1alpha1.CPURequestFloorScalingPoint,
				Targets: []AutoscalingTarget{},
			}
			if s := t.Spec.Autoscaling; s != nil {
				workloads[i].Autoscaling.UtilizationTargets = cmp.Or(s.UtilizationTargets, autoscalingv1alpha1.UtilizationTargetsKeep)
				workloads[i].Autoscaling.CPURequestFloor = cmp.Or(s.CPURequestFloor, autoscalingv1alpha1.CPURequestFloorScalingPoint)
			}
		}
		workloads[i].Autoscaling.Forecast = &report
	}
	return nil
}
