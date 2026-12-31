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
	"context"

	"github.com/sartorproj/sartor/internal/forecast"
)

func (h *handler) GetScalingForecast(ctx context.Context, r GetScalingForecastRequestObject) (GetScalingForecastResponseObject, error) {
	if _, err := h.workloadAt(ctx, path{r.Cluster, r.Namespace, r.Kind, r.Name, r.Params.Component}); err != nil {
		return nil, err
	}
	return GetScalingForecast200JSONResponse(forecast.Series{
		Measured: []forecast.MeasuredPoint{}, Forecast: []forecast.Point{}, Checks: []forecast.DayCheck{},
	}), nil
}
