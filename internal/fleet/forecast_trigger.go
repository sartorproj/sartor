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

package fleet

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/policies"
)

// forecastWish decides about the trigger of t in Git, from its mode, its
// forecast and its ScaledObject in the cluster. home is the cluster of the
// Tailoring that the analysis is for; for another Tailoring both are its own.
func (f *Fleet) forecastWish(
	ctx context.Context, run *analysis, home string, t *autoscalingv1alpha1.Tailoring,
	mode autoscalingv1alpha1.ForecastMode,
) (*engine.TriggerWish, error) {
	if mode == "" {
		resolved, err := f.resolveForecast(ctx, run, home, t)
		if err != nil {
			return nil, err
		}
		mode = resolved
	}
	workload := workloadOf(t, home)
	made, err := f.forecastOf(ctx, workload)
	if err != nil {
		return nil, err
	}
	name := ""
	if made != nil {
		name = made.data.ScaledObject
	}
	if name == "" {
		for _, a := range t.Status.Autoscalers {
			if a.Kind == autoscalingv1alpha1.AutoscalerKindScaledObject {
				name = a.Name
			}
		}
	}
	wish := &engine.TriggerWish{ScaledObject: name}
	fillWish(wish, made, f.Now())
	live, liveFound, address, err := f.liveScaled(ctx, workload, name)
	if err != nil {
		return nil, err
	}
	wish.LiveHas, wish.LiveOnly, wish.MinReplicas = live.Reads, live.Only, live.Min
	if liveFound && address != "" {
		wish.URL = strings.TrimSuffix(address, "/") + "/v1/" + live.Workload.Namespace + "/" + name
	}

	nothing := func(reason, message string) (*engine.TriggerWish, error) {
		wish.Reason, wish.Message = reason, message
		return wish, nil
	}
	switch mode != autoscalingv1alpha1.ForecastWrite {
	case true:
		if live.Reads || t.Status.ForecastTrigger != nil {
			wish.Want = engine.TriggerRemove
			return wish, nil
		}
		return nothing("ModeOff", "The forecast isn't written, so KEDA doesn't need the trigger")
	}
	switch {
	case name == "":
		return nothing("NoScaledObject", "No ScaledObject scales the workload, so there is no trigger to add")
	case !liveFound:
		return nothing("ScaledObjectGone", "The ScaledObject "+name+" isn't there any more")
	case address == "":
		if live.Reads {
			wish.Want = engine.TriggerKeep
			return wish, nil
		}
		return nothing("NoAddress", "The agent of the cluster doesn't answer KEDA with forecasts. "+
			"Turn on --forecast-bind-address in the agent, with its permissions and service")
	}
	if made == nil || made.current(f.Now()).State != forecast.StateReady {
		if live.Reads {
			wish.Want = engine.TriggerKeep
			return wish, nil
		}
		reason, message := "NotReady", "The forecast of the load isn't ready yet, so the trigger isn't added"
		if made != nil {
			report := made.current(f.Now())
			if len(report.Reasons) > 0 {
				reason = string(report.Reasons[0].Code)
				message = report.Reasons[0].Message
			}
		}
		return nothing(reason, message)
	}
	wish.Want = engine.TriggerAdd
	return wish, nil
}

// fillWish copies what the pull request text says about the forecast.
func fillWish(wish *engine.TriggerWish, made *madeForecast, now time.Time) {
	if made == nil {
		return
	}
	report := made.current(now)
	if report.Lead != nil {
		wish.LeadMinutes = report.Lead.Minutes
	}
	wish.ErrorPercent = report.ErrorPercent
	if report.Replay != nil {
		wish.BadMinutesBefore, wish.BadMinutesAfter = report.Replay.BadMinutesBefore, report.Replay.BadMinutesAfter
		wish.PodHoursBefore, wish.PodHoursAfter = report.Replay.PodHoursBefore, report.Replay.PodHoursAfter
		extra := report.Replay.ExtraPodHoursPercent
		wish.ExtraPodHoursPercent = &extra
	}
}

// liveScaled returns the ScaledObject as the agent sent it and the address
// where its agent answers KEDA.
func (f *Fleet) liveScaled(
	ctx context.Context, w policies.Workload, name string,
) (live agentlink.Scaled, found bool, address string, err error) {
	if name != "" {
		content, err := f.scaledObjectContent(ctx, w, name)
		if err != nil {
			return live, false, "", err
		}
		if content != nil {
			if live, err = agentlink.ScaledOf(w.Namespace, content); err != nil {
				return live, false, "", err
			}
			found = true
		}
	}
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return live, found, "", err
	}
	for _, p := range places {
		if p.Name == w.Cluster {
			address = p.ForecastAddress
		}
	}
	return live, found, address, nil
}

// resolveForecast resolves the mode of another Tailoring, for which the
// engine doesn't know the decided one.
func (f *Fleet) resolveForecast(
	ctx context.Context, run *analysis, home string, t *autoscalingv1alpha1.Tailoring,
) (autoscalingv1alpha1.ForecastMode, error) {
	atelier, err := engine.GetAtelier(ctx, run.results)
	if err != nil {
		return "", err
	}
	in, _, err := f.policyInput(ctx, run.results, run.objects(), home, t, atelier, nil)
	if err != nil {
		return "", err
	}
	resolved := policies.Resolve(in)
	return resolved.Forecast(), nil
}

// scaledObjectContent returns the ScaledObject as the agent sent it, or nil.
func (f *Fleet) scaledObjectContent(ctx context.Context, w policies.Workload, name string) (content []byte, err error) {
	err = f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&content) },
		`SELECT o.content FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id
		WHERE c.name = $1 AND o.api_group = 'keda.sh' AND o.kind = 'ScaledObject' AND o.namespace = $2 AND o.name = $3`,
		w.Cluster, w.Namespace, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return content, err
}
