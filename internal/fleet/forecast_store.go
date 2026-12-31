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
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/workload"
)

// ignoreMissing leaves out what the analysis of the workload says as well.
func ignoreMissing(err error) error {
	if errors.Is(err, errNotSeen) || errors.Is(err, workload.ErrNotFound) || errors.Is(err, workload.ErrForbidden) || errors.Is(err, workload.ErrInvalidTarget) {
		return nil
	}
	return err
}

// scaledObject returns the ScaledObject as it is now, or nil when it is gone.
func (a *analysis) scaledObject(ctx context.Context, key client.ObjectKey) (*scaledObject, error) {
	u := &unstructured.Unstructured{}
	gvk := workload.ScaledObjectListKind
	gvk.Kind = string(autoscalingv1alpha1.AutoscalerKindScaledObject)
	u.SetGroupVersionKind(gvk)
	if err := a.engine.Cluster.Get(ctx, key, u); apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	number := func(field string, otherwise int64) int32 {
		v, ok, err := unstructured.NestedFieldNoCopy(u.Object, "spec", field)
		switch n := v.(type) {
		case int64:
			otherwise = n
		case float64:
			otherwise = int64(n)
		default:
			if ok || err != nil {
				otherwise = 0
			}
		}
		return int32(min(max(otherwise, 0), math.MaxInt32))
	}
	out := &scaledObject{min: number("minReplicaCount", 0), max: number("maxReplicaCount", 100), paused: workload.PausedByKEDA(u.GetAnnotations())}
	_, out.idle, _ = unstructured.NestedFieldNoCopy(u.Object, "spec", "idleReplicaCount")
	formula, _, _ := unstructured.NestedString(u.Object, "spec", "advanced", "scalingModifiers", "formula")
	out.formula = formula != ""
	behavior, ok, _ := unstructured.NestedMap(u.Object, "spec", "advanced", "horizontalPodAutoscalerConfig", "behavior")
	if ok {
		out.behavior = &autoscalingv2.HorizontalPodAutoscalerBehavior{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(behavior, out.behavior); err != nil {
			return nil, fmt.Errorf("the behavior of the ScaledObject %s can't be read: %w", key.Name, err)
		}
	}
	return out, nil
}

// report returns one with what a check found.
func (j *forecastJob) report(r forecast.Result) forecast.Report {
	return forecast.Report{
		Mode: j.mode, State: r.State, Reasons: append([]forecast.Reason{}, r.Reasons...),
		Method: r.Method, ErrorPercent: r.ErrorPercent, Limits: j.limits, Replay: r.Replay,
	}
}

// notNow saves why there is no forecast. The last check still counts when that was only
// for a while.
func (j *forecastJob) notNow(ctx context.Context, r forecast.Result, starts []agentlink.PodStart, lead *forecast.Lead) error {
	report := j.report(r)
	report.Lead = lead
	data := forecastData{}
	if j.last != nil {
		data = forecastData{ScaledObject: j.last.data.ScaledObject, Inputs: j.last.data.Inputs, InputsSince: j.last.data.InputsSince}
		data.Basis, data.Check, data.Missing, data.Starts = j.last.data.Basis, j.last.data.Check, j.last.data.Missing, j.last.data.Starts
		report.CheckedAt = j.last.report.CheckedAt
	}
	if starts != nil {
		data.Starts = starts
	}
	if j.seen.ScaledObject != "" {
		data.ScaledObject, data.Inputs, data.InputsSince = j.seen.ScaledObject, j.seen.Inputs, j.seen.InputsSince
	}
	return j.save(ctx, report, data, notCovered)
}

// unavailable is for metrics that can't be read. The last forecast stays.
func (j *forecastJob) unavailable(ctx context.Context, err error) error {
	if ctx.Err() != nil || j.run.interrupted.err() != nil {
		return err
	}
	message := asText(service.WithoutCredentials(err.Error()))
	j.fleet.Log.Info("The load of a workload can't be read, so it isn't forecast now", "cluster", j.workload.Cluster,
		"namespace", j.workload.Namespace, "name", j.workload.Name, "error", message)
	if j.last != nil && j.last.report.ForecastAt != nil {
		return nil
	}
	return j.notNow(ctx, forecast.Not(forecast.StateWaiting, forecast.MetricsUnavailable, "The cpu usage can't be read: %s", message), nil, nil)
}

// dayCheck says what to save for the day.
type dayCheck int

const (
	untested dayCheck = iota
	// notCovered counts for the day unless there is a test.
	notCovered
	tested
)

const (
	forecastKey = "cluster, namespace, kind, name, component, api_group"
	isForecast  = "cluster = $1 AND namespace = $2 AND kind = $3 AND name = $4 AND component = $5 AND api_group = $6"
)

func forecastArgs(w policies.Workload, more ...any) []any {
	return append([]any{w.Cluster, w.Namespace, w.Kind, w.Name, w.Component, w.Group}, more...)
}

func (j *forecastJob) save(ctx context.Context, report forecast.Report, data forecastData, day dayCheck) error {
	wasReady := j.last != nil && j.last.report.Mode == autoscalingv1alpha1.ForecastWrite &&
		j.last.report.State == forecast.StateReady
	served := j.serve(&report, &data)
	var servedJSON *string
	if served != nil {
		content, err := json.Marshal(served)
		if err != nil {
			return err
		}
		servedJSON = new(string(content))
	}
	reportJSON, err := json.Marshal(report)
	if err != nil {
		return err
	}
	dataJSON, err := json.Marshal(data)
	if err != nil {
		return err
	}
	checkJSON, err := json.Marshal(forecast.DayCheck{
		State: report.State, Reasons: report.Reasons, Method: report.Method, ErrorPercent: report.ErrorPercent, Replay: report.Replay, Limits: report.Limits,
	})
	if err != nil {
		return err
	}
	err = j.lease.InTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO forecasts ("+forecastKey+`, cluster_id, job_key, report, data, served) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (`+forecastKey+`) DO UPDATE SET cluster_id = excluded.cluster_id, job_key = excluded.job_key, report = excluded.report,
				data = excluded.data, served = excluded.served, updated_at = now()`,
			forecastArgs(j.workload, j.home.ID, j.lease.Key, string(reportJSON), string(dataJSON), servedJSON)...)
		if err != nil || day == untested {
			return err
		}
		conflict := "DO NOTHING"
		if day == tested {
			conflict = "DO UPDATE SET cluster_id = excluded.cluster_id, result = excluded.result"
		}
		_, err = tx.Exec(ctx, "INSERT INTO forecast_checks ("+forecastKey+`, cluster_id, day, result) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (`+forecastKey+", day) "+conflict, forecastArgs(j.workload, j.home.ID, j.now.UTC(), string(checkJSON))...)
		return err
	})
	if err == nil {
		j.last = &madeForecast{report, data, served}
	}
	if err == nil && j.mode == autoscalingv1alpha1.ForecastWrite && report.State == forecast.StateReady && !wasReady {
		// The trigger can go into Git now; don't wait for the next analysis.
		_ = j.fleet.analyzeNow(ctx, j.lease.Key, j.now)
	}
	return err
}

func (j *forecastJob) remove(ctx context.Context) error {
	return j.lease.InTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "DELETE FROM forecasts WHERE "+isForecast, forecastArgs(j.workload)...)
		return err
	})
}

func scanForecast(rows pgx.Rows, more ...any) (*madeForecast, error) {
	var report, data []byte
	if err := rows.Scan(append(more, &report, &data)...); err != nil {
		return nil, err
	}
	made := &madeForecast{}
	if err := json.Unmarshal(report, &made.report); err != nil {
		return nil, fmt.Errorf("a forecast can't be read: %w", err)
	}
	if err := json.Unmarshal(data, &made.data); err != nil {
		return nil, fmt.Errorf("a forecast can't be read: %w", err)
	}
	return made, nil
}

func (f *Fleet) forecastOf(ctx context.Context, w policies.Workload) (made *madeForecast, err error) {
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var served []byte
		if made, err = scanForecast(rows, &served); err == nil && served != nil {
			err = json.Unmarshal(served, &made.served)
		}
		return err
	}, "SELECT served, report, data FROM forecasts WHERE "+isForecast, forecastArgs(w)...)
	return made, err
}

// current returns the report with what depends on the time.
func (m *madeForecast) current(now time.Time) forecast.Report {
	r := m.report
	if r.ForecastAt == nil || m.data.Basis == nil || r.Lead == nil {
		return r
	}
	r.Pods = m.data.Basis.Target.PodsWithin(m.data.Next, *r.Lead, now)
	if now.Sub(*r.ForecastAt) > forecast.Horizon {
		r.State = forecast.StateWaiting
		r.Reasons = []forecast.Reason{{Code: forecast.MetricsUnavailable, Message: "The last forecast is more than a day old, because the cpu usage couldn't be read since then"}}
	}
	return r
}

// Forecasts returns what is known about the forecasts of these workloads. Those that
// have none turned on are left out.
func (f *Fleet) Forecasts(ctx context.Context, workloads []policies.Workload) (map[policies.Workload]forecast.Report, error) {
	columns := make([][]string, 6)
	for _, w := range workloads {
		for i, v := range forecastArgs(w) {
			columns[i] = append(columns[i], v.(string))
		}
	}
	out := map[policies.Workload]forecast.Report{}
	if len(workloads) == 0 {
		return out, nil
	}
	versions, err := f.kedaVersions(ctx, slices.Compact(slices.Sorted(slices.Values(columns[0]))))
	if err != nil {
		return nil, err
	}
	now := f.Now()
	// rec is the status of the Tailoring the forecast is for, as the last analysis left
	// it. so and ans are its ScaledObject and what its agent answers in the cluster of
	// the workload, which can be another one.
	scaledName := `COALESCE(NULLIF(f.served->>'scaledObject', ''), NULLIF(f.data->>'scaledObject', ''),
		NULLIF(rec.status::jsonb->'forecastTrigger'->>'scaledObject', ''))`
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var w policies.Workload
		var reportJSON, dataJSON, servedJSON, status, scaledContent, answerContent []byte
		var address string
		var scaledUpdatedAt *time.Time
		err := rows.Scan(&w.Cluster, &w.Namespace, &w.Kind, &w.Name, &w.Component, &w.Group,
			&reportJSON, &dataJSON, &servedJSON, &status, &address, &scaledContent, &scaledUpdatedAt, &answerContent)
		if err != nil {
			return err
		}
		made := &madeForecast{}
		if err := json.Unmarshal(reportJSON, &made.report); err != nil {
			return fmt.Errorf("a forecast can't be read: %w", err)
		}
		if err := json.Unmarshal(dataJSON, &made.data); err != nil {
			return fmt.Errorf("a forecast can't be read: %w", err)
		}
		if servedJSON != nil {
			if err := json.Unmarshal(servedJSON, &made.served); err != nil {
				return fmt.Errorf("a forecast can't be read: %w", err)
			}
		}
		facts, err := triggerFactsOf(w, status, scaledContent, answerContent, address, versions[w.Cluster], scaledUpdatedAt)
		if err != nil {
			return err
		}
		report := made.current(now)
		report.Trigger = made.trigger(w, report, facts, now)
		out[w] = report
		return nil
	}, `SELECT f.cluster, f.namespace, f.kind, f.name, f.component, f.api_group, f.report, f.data, f.served,
			rec.status,
			CASE WHEN wa.capabilities @> ARRAY[$7::text] THEN COALESCE(wa.forecast_address, '') ELSE '' END,
			so.content, so.updated_at, ans.content
		FROM forecasts f
		LEFT JOIN LATERAL (
			SELECT s.status FROM tailorings o
			JOIN clusters hc ON hc.id = o.cluster_id
			LEFT JOIN tailoring_status s ON s.cluster_id = o.cluster_id AND s.namespace = o.namespace
				AND s.name = o.name AND s.uid = o.content->'metadata'->>'uid'
			WHERE o.cluster_id = f.cluster_id
				AND COALESCE(NULLIF(o.content->'spec'->'target'->>'cluster', ''), hc.name) = f.cluster
				AND COALESCE(NULLIF(o.content->'spec'->'target'->>'namespace', ''), o.namespace) = f.namespace
				AND o.content->'spec'->'target'->>'kind' = f.kind
				AND o.content->'spec'->'target'->>'name' = f.name
				AND COALESCE(o.content->'spec'->'target'->>'component', '') = f.component
				AND CASE
					WHEN COALESCE(o.content->'spec'->'target'->>'apiVersion', '') = '' THEN 'apps'
					WHEN position('/' IN o.content->'spec'->'target'->>'apiVersion') > 0
						THEN split_part(o.content->'spec'->'target'->>'apiVersion', '/', 1)
					ELSE '' END = f.api_group
			ORDER BY (s.status::jsonb->'forecastTrigger' IS NOT NULL) DESC, s.updated_at DESC NULLS LAST,
				o.namespace, o.name
			LIMIT 1
		) rec ON true
		LEFT JOIN clusters wc ON wc.name = f.cluster
		LEFT JOIN agents wa ON wa.cluster_id = wc.id
		LEFT JOIN cluster_objects so ON so.cluster_id = wc.id AND so.api_group = 'keda.sh'
			AND so.kind = 'ScaledObject' AND so.namespace = f.namespace AND so.name = `+scaledName+`
		LEFT JOIN cluster_objects ans ON ans.cluster_id = wc.id
			AND ans.api_group = 'autoscaling.sartorproj.io' AND ans.kind = '`+agentlink.KindForecastAnswer+`'
			AND ans.namespace = f.namespace AND ans.name = `+scaledName+`
		WHERE (f.cluster, f.namespace, f.kind, f.name, f.component, f.api_group) IN
			(SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[]))`,
		columns[0], columns[1], columns[2], columns[3], columns[4], columns[5], agentlink.CapabilityForecast)
	return out, err
}

// ScalingForecast returns the last forecast of a workload, and the checks. The lists
// are empty when there is none.
func (f *Fleet) ScalingForecast(ctx context.Context, w policies.Workload) (*forecast.Series, error) {
	out := &forecast.Series{Measured: []forecast.MeasuredPoint{}, Forecast: []forecast.Point{}, Checks: []forecast.DayCheck{}}
	made, err := f.forecastOf(ctx, w)
	if err != nil || made == nil {
		return out, err
	}
	if made.report.ForecastAt != nil && made.data.Basis != nil && made.report.Lead != nil {
		target := made.data.Basis.Target
		out.CPUPerPod, out.MinReplicas, out.MaxReplicas = &target.CPUPerPod, &target.Min, &target.Max
		out.Measured = made.data.Measured.Measured(made.data.Measured.Start, target)
		for i := range out.Measured {
			if v := made.data.Before.At(out.Measured[i].Time); !math.IsNaN(v) {
				out.Measured[i].ForecastCPUCores = &v
			}
		}
		out.Forecast = target.Points(made.data.Next, *made.report.Lead)
	}
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var day time.Time
		var result []byte
		if err := rows.Scan(&day, &result); err != nil {
			return err
		}
		var check forecast.DayCheck
		if err := json.Unmarshal(result, &check); err != nil {
			return fmt.Errorf("the check of a forecast can't be read: %w", err)
		}
		check.Day = day.Format(time.DateOnly)
		out.Checks = append(out.Checks, check)
		return nil
	}, "SELECT day, result FROM forecast_checks WHERE "+isForecast+" ORDER BY day DESC", forecastArgs(w)...)
	return out, err
}

const (
	// readAtOnce is how much load one query asks for.
	readAtOnce = 7 * 24 * time.Hour
	// lateSamples is how much of the load is read again, because samples can be late.
	lateSamples = 2 * forecast.Step
	keepLoad    = 3 * forecast.Every
)

type loadKey struct {
	workload  policies.Workload
	container string
}

// loadCache keeps the load of the last forecasts in memory, so that the next ones only
// read what is new. Any server can go without it.
type loadCache struct {
	mu    sync.Mutex
	loads map[loadKey]cachedLoad
}

// cachedLoad has half the size of a forecast.Load, and there can be thousands.
type cachedLoad struct {
	start  time.Time
	values []float32
	used   time.Time
}

// read returns the load of the last while until now. Only for forecast.History it uses
// what it has, so that a check also sees what came later.
func (c *loadCache) read(
	ctx context.Context, src metrics.Source, w metrics.Workload, key loadKey, history time.Duration, now time.Time,
) (forecast.Load, error) {
	load := forecast.NewLoad(now.Truncate(forecast.Step).Add(-history), now)
	from := load.Start
	c.mu.Lock()
	cached, known := c.loads[key]
	c.mu.Unlock()
	if known && history == forecast.History {
		for i, v := range cached.values {
			load.Set(cached.start.Add(time.Duration(i)*forecast.Step), float64(v))
		}
		from = maxTime(from, cached.start.Add(time.Duration(len(cached.values))*forecast.Step-lateSamples))
	}
	if err := readLoad(ctx, src, w, key, from, load); err != nil {
		return forecast.Load{}, err
	}
	recent := load.Since(load.End().Add(-forecast.History))
	cached = cachedLoad{start: recent.Start, values: make([]float32, len(recent.Values)), used: now}
	for i, v := range recent.Values {
		cached.values[i] = float32(v)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loads == nil {
		c.loads = map[loadKey]cachedLoad{}
	}
	c.loads[key] = cached
	return load, nil
}

// readLoad reads load from a time on.
func readLoad(ctx context.Context, src metrics.Source, w metrics.Workload, key loadKey, from time.Time, load forecast.Load) error {
	reader, ok := src.(metrics.LoadReader)
	if !ok {
		return metrics.ErrNotSupported
	}
	for end := load.End(); from.Before(end); from = from.Add(readAtOnce) {
		points, err := reader.GetCPULoad(ctx, key.workload.Namespace, w, key.container, from, minTime(from.Add(readAtOnce), end))
		if err != nil {
			return err
		}
		for _, p := range points {
			// Its value is for the step that ends then.
			load.Set(time.Unix(p.Timestamp, 0).Add(-forecast.Step), p.Value)
		}
	}
	return nil
}

// historyGap says which part of the load was missing when there wasn't enough of it.
type historyGap string

const (
	// noLoad means that there was none at all.
	noLoad historyGap = "all"
	// shortLoad means that it started later than forecast.MinHistory ago.
	shortLoad historyGap = "start"
)

// gapIn returns which part of load has to appear before a new check is worth it. When
// only some of it is missing in between, that is the daily one.
func gapIn(load forecast.Load) historyGap {
	if load.Empty() {
		return noLoad
	}
	oldest := oldestNeeded(load.End())
	for at := oldest.Start; at.Before(oldest.End()); at = at.Add(forecast.Step) {
		if !math.IsNaN(load.At(at)) {
			return ""
		}
	}
	return shortLoad
}

// oldestNeeded is the hour that has some load when there is enough of it at a time.
func oldestNeeded(now time.Time) forecast.Load {
	end := now.Truncate(forecast.Step).Add(forecast.Step - forecast.MinHistory)
	return forecast.NewLoad(end.Add(-forecast.Every), end)
}

// filled reports whether what was missing is there now. It reads an hour of the load
// instead of three weeks, which matters with thousands of new workloads.
func (g historyGap) filled(ctx context.Context, src metrics.Source, w metrics.Workload, key loadKey, now time.Time) (bool, error) {
	load := oldestNeeded(now)
	switch g {
	case "":
		return false, nil
	case noLoad:
		load = forecast.NewLoad(now.Truncate(forecast.Step).Add(-forecast.Every), now)
	}
	err := readLoad(ctx, src, w, key, load.Start, load)
	return !load.Empty(), err
}

// forget removes what wasn't used for a while.
func (c *loadCache) forget(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, l := range c.loads {
		if now.Sub(l.used) > keepLoad {
			delete(c.loads, key)
		}
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
