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
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	sizing "github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/workload"
)

const (
	forecastKind = "forecast"

	// A check calculates for more than half a second, so there are few at a time.
	forecastWorkers    = 2
	forecastPerCluster = 1
	forecastTimeout    = 5 * time.Minute
	forecastSyncEvery  = 15 * time.Second

	// checkForecastEvery is a bit less than a day, so that every day has a check.
	checkForecastEvery = 24*time.Hour - forecast.Every/2
	// forecastAgain is when to try again after something is missing, and lookAgain when
	// to look whether a workload without a forecast has one turned on. An edit of a
	// Tailoring, a policy or an override is noticed at once.
	forecastAgain = 5 * time.Minute
	lookAgain     = 6 * time.Hour

	keepChecks = 90 * 24 * time.Hour
	// maxStarts is how many starts of pods are kept.
	maxStarts = 200
)

// forecastBasis is what a check depends on besides the load. The next one doesn't wait
// for a day when it changes.
type forecastBasis struct {
	Limits    forecast.Limits `json:"limits"`
	Target    forecast.Target `json:"target"`
	Container string          `json:"container,omitempty"`
	// Inputs are the agentlink.ScalingInputs that the usage per pod at the target is for.
	Inputs string `json:"inputs,omitempty"`
}

func (b forecastBasis) equal(o forecastBasis) bool {
	x, errX := json.Marshal(b)
	y, errY := json.Marshal(o)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

// forecastData is what a forecast keeps besides its report.
type forecastData struct {
	Basis *forecastBasis `json:"basis,omitempty"`
	// ScaledObject scales the workload.
	ScaledObject string `json:"scaledObject,omitempty"`
	// Inputs are the agentlink.ScalingInputs now, and InputsSince when they were seen
	// first after others. Only an analysis after that knows the usage per pod with them.
	Inputs      string     `json:"inputs,omitempty"`
	InputsSince *time.Time `json:"inputsSince,omitempty"`
	// Check is the last one that tested the load.
	Check *forecast.Result `json:"check,omitempty"`
	// Missing is what Check waits for, and is looked for at every run.
	Missing historyGap `json:"missing,omitempty"`
	// Measured is the load of the last day, Next the forecast after it, and Before what
	// was forecast early enough for the time of Measured.
	Measured forecast.Load        `json:"measured"`
	Next     forecast.Load        `json:"next"`
	Before   forecast.Load        `json:"before"`
	Starts   []agentlink.PodStart `json:"starts,omitempty"`
}

// madeForecast is a row of the table.
type madeForecast struct {
	report forecast.Report
	data   forecastData
	served *servedForecast
}

func (f *Fleet) forecasts() jobs.Pool {
	return jobs.Pool{
		Kind:    jobs.Kind{Name: forecastKind, Every: forecast.Every, Timeout: forecastTimeout, Run: f.runForecast},
		Workers: forecastWorkers, PerCluster: forecastPerCluster, Clusters: f.ready,
	}
}

// syncForecasts makes sure that there is a job for each Tailoring whose workload can have
// a forecast. Only the job knows whether a policy applies to it.
func (f *Fleet) syncForecasts(ctx context.Context) error {
	err := f.syncKind(ctx, forecastKind, `
		SELECT o.cluster_id || '/' || o.namespace || '/' || o.name AS key, COALESCE(p.id, o.cluster_id) AS cluster_id,
			encode(o.hash, 'hex') || ' ' || s.revisions || ' ' || COALESCE(w.revisions, '') || ' ' || COALESCE(a.changed, '') AS version,
			now() AS run_at
		FROM tailorings o LEFT JOIN places p ON p.name = o.content->'spec'->'target'->>'cluster'
			CROSS JOIN (SELECT COALESCE(md5(string_agg(revision::text, ',' ORDER BY revision)), '') AS revisions,
				COALESCE(bool_or(enabled AND settings->'autoscaling'->>'forecast' IN ('show', 'write')), false) AS show FROM policies) s
			LEFT JOIN (SELECT name, string_agg(revision::text, ',' ORDER BY revision) AS revisions,
				bool_or(settings->'autoscaling'->>'forecast' IN ('show', 'write')) AS show FROM workload_overrides GROUP BY name) w
				ON w.name = o.content->'spec'->'target'->>'name'
			LEFT JOIN (SELECT cluster_id, namespace, content->>'kind' AS kind, content->>'name' AS name, string_agg(content->>'changed', ',' ORDER BY name) AS changed
				FROM cluster_objects WHERE api_group = 'autoscaling.sartorproj.io' AND kind = '`+agentlink.KindForecastAnswer+`' GROUP BY 1, 2, 3, 4) a
				ON a.cluster_id = COALESCE(p.id, o.cluster_id) AND a.namespace = COALESCE(NULLIF(o.content->'spec'->'target'->>'namespace', ''), o.namespace)
					AND a.kind = o.content->'spec'->'target'->>'kind' AND a.name = o.content->'spec'->'target'->>'name'
		WHERE (s.show OR w.show OR o.content->'spec'->'autoscaling'->>'forecast' IN ('show', 'write'))
			AND NOT EXISTS (SELECT FROM agent_problems c WHERE c.cluster_id = o.cluster_id AND c.code = $2)`)
	if err != nil {
		return err
	}
	_, err = f.DB.Exec(ctx, "DELETE FROM forecasts f WHERE NOT EXISTS (SELECT FROM jobs j WHERE j.kind = $1 AND j.key = f.job_key)", forecastKind)
	if err != nil {
		return err
	}
	_, err = f.DB.Exec(ctx, "DELETE FROM forecast_checks WHERE day < $1", f.Now().Add(-keepChecks).UTC())
	f.loads.forget(f.Now())
	return err
}

// runForecast forecasts the load of one workload, and once a day tests that on past load.
func (f *Fleet) runForecast(ctx context.Context, lease *jobs.Lease) error {
	home, key, err := f.homeOf(ctx, lease)
	if err != nil || home == nil {
		return err
	}
	run, t, err := f.prepare(ctx, home, key, nil)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	job := &forecastJob{fleet: f, lease: lease, run: run, tailoring: t, home: home, workload: workloadOf(t, home.Name), now: f.Now()}
	next, err := job.do(ctx)
	if interrupted := cmp.Or(run.interrupted.err(), ctx.Err()); interrupted != nil {
		return interrupted
	}
	lease.RunAgainIn(next)
	return err
}

type forecastJob struct {
	fleet     *Fleet
	lease     *jobs.Lease
	run       *analysis
	tailoring *autoscalingv1alpha1.Tailoring
	home      *clusters.Place
	workload  policies.Workload
	now       time.Time

	last   *madeForecast
	mode   autoscalingv1alpha1.ForecastMode
	limits forecast.Limits
	maxAge time.Duration
	// seen is what the job found out about the ScaledObject.
	seen   forecastData
	object agentlink.Scaled
}

// do returns when to do it again.
func (j *forecastJob) do(ctx context.Context) (time.Duration, error) {
	atelier, err := engine.GetAtelier(ctx, j.run.results)
	if err != nil {
		return 0, err
	}
	// The other Tailoring has a job of its own.
	if by, err := j.fleet.supersededBy(ctx, j.home.Name, j.tailoring); err != nil || by != "" {
		return forecastAgain, err
	}
	var target *workload.Target
	var object metav1.Object
	if j.run.objects() != nil {
		target, err = workload.Reader{Reader: j.run.engine.Cluster, TargetKinds: j.fleet.TargetKinds}.Resolve(ctx, j.tailoring.TargetIdentity())
		if err != nil {
			return forecastAgain, ignoreMissing(err)
		}
		if object, err = j.run.target(ctx, j.tailoring); err != nil {
			return forecastAgain, ignoreMissing(err)
		}
	}
	in, _, err := j.fleet.policyInput(ctx, j.run.results, j.run.objects(), j.home.Name, j.tailoring, atelier, object)
	if err != nil {
		return 0, err
	}
	resolved := policies.Resolve(in)
	if j.mode = resolved.Forecast(); j.mode == autoscalingv1alpha1.ForecastOff {
		return lookAgain, j.remove(ctx)
	}
	maxError, maxExtra, maxAge := resolved.ForecastLimits()
	j.maxAge = forecast.Horizon
	if maxAge != nil {
		j.maxAge = time.Duration(*maxAge) * time.Hour
	}
	j.limits = forecast.Limits{
		MaxErrorPercent:         ptr.Deref(maxError, forecast.DefaultLimits.MaxErrorPercent),
		MaxExtraPodHoursPercent: ptr.Deref(maxExtra, forecast.DefaultLimits.MaxExtraPodHoursPercent),
	}
	if j.last, err = j.fleet.forecastOf(ctx, j.workload); err != nil {
		return 0, err
	}
	if j.last == nil {
		if err := j.save(ctx, j.report(forecast.Result{State: forecast.StateChecking}), forecastData{}, untested); err != nil {
			return 0, err
		}
	}
	if err := j.changeMode(ctx); err != nil {
		return 0, err
	}
	if target != nil && j.tailoring.Status.LastAnalysis == nil {
		return forecastAgain, nil
	}
	scaled, not, err := j.scaled(ctx)
	if err != nil {
		return 0, err
	}
	if not != nil {
		next := forecast.Every
		if not.State == forecast.StateWaiting {
			next = forecastAgain
		}
		return next, j.notNow(ctx, *not, nil, nil)
	}
	src, err := j.run.source(ctx, atelier)
	if err != nil {
		return forecastAgain, j.unavailable(ctx, err)
	}
	target.Metrics.Cluster = j.run.label
	return j.forecast(ctx, src, target.Metrics, *scaled)
}

// forecast tests the forecast when that is due, and makes the next one.
func (j *forecastJob) forecast(ctx context.Context, src metrics.Source, w metrics.Workload, basis forecastBasis) (time.Duration, error) {
	data := forecastData{Basis: &basis, ScaledObject: j.seen.ScaledObject, Inputs: j.seen.Inputs, InputsSince: j.seen.InputsSince}
	var checkedAt *time.Time
	due := true
	if j.last != nil {
		data.Check, data.Missing, data.Starts = j.last.data.Check, j.last.data.Missing, j.last.data.Starts
		same := j.last.data.Basis != nil && basis.equal(*j.last.data.Basis) && data.Check != nil
		due = !same || j.last.report.CheckedAt == nil || j.now.Sub(*j.last.report.CheckedAt) >= checkForecastEvery
		if at := j.last.report.ForecastAt; !due && at != nil {
			// Something else was edited.
			if wait := at.Add(forecast.Every).Sub(j.now); wait > forecast.Every/6 {
				return wait, nil
			}
		}
		if !due {
			checkedAt = j.last.report.CheckedAt
		}
	}
	if err := j.addStarts(ctx, &data); err != nil {
		return 0, err
	}
	starts := make([]forecast.Start, 0, len(data.Starts))
	for _, s := range data.Starts {
		starts = append(starts, forecast.Start{Took: time.Duration(s.Seconds) * time.Second, Waited: s.WaitedForNode})
	}
	lead, ok := forecast.LeadOf(starts)
	if !ok {
		return forecast.Every, j.notNow(ctx, forecast.Not(forecast.StateNotCovered, forecast.StartsTooSlowly,
			"New pods take %d minutes to be ready. A forecast helps up to an hour", lead.Minutes), data.Starts, &lead)
	}

	key := loadKey{j.workload, basis.Container}
	var load forecast.Load
	var err error
	if !due && data.Missing != "" {
		if due, err = data.Missing.filled(ctx, src, w, key, j.now); err == nil && !due {
			report := j.report(*data.Check)
			report.CheckedAt, report.Lead = checkedAt, &lead
			return forecast.Every, j.save(ctx, report, data, untested)
		}
	}
	if err == nil {
		history := forecast.History
		if due {
			history = forecast.CheckHistory
		}
		load, err = j.fleet.loads.read(ctx, src, w, key, history, j.now)
	}
	switch {
	case errors.Is(err, metrics.ErrNotSupported):
		return forecast.Every, j.notNow(ctx, forecast.Not(forecast.StateNotCovered, forecast.AgentTooOld,
			"The agent can't read the load of all pods together. Update the agent"), data.Starts, &lead)
	case err != nil:
		return forecastAgain, j.unavailable(ctx, err)
	}

	day := untested
	if due {
		day = tested
		summary := service.SummaryOf(j.tailoring)
		in := forecast.Input{Load: load, Target: basis.Target, Lead: lead, Limits: j.limits, OOMKills: summary.OOMKills, Before: data.Check}
		if p := summary.MaxCPUThrottledPercent; p != nil {
			in.ThrottledPercent = new(float64(*p))
		}
		result, err := forecast.Check(ctx, in)
		if err != nil {
			return 0, err
		}
		data.Check, data.Missing, checkedAt = &result, "", &j.now
		if waitingForHistory(data.Check) {
			data.Missing = gapIn(load)
		}
	}
	report := j.report(*data.Check)
	report.CheckedAt, report.Lead = checkedAt, &lead
	if m := data.Check.Method; m != nil {
		if data.Next, err = forecast.Next(ctx, *m, load, lead); err != nil {
			return 0, err
		}
		data.Measured = load.Since(load.End().Add(-forecast.Horizon))
		if last := j.last; last != nil && last.report.Lead != nil {
			data.Before = forecast.CarryOver(last.data.Before, last.data.Next, *last.report.Lead, load.End(), lead)
		}
		report.ForecastAt = &j.now
	}
	return forecast.Every, j.save(ctx, report, data, day)
}

func waitingForHistory(r *forecast.Result) bool {
	if r == nil {
		return false
	}
	for _, reason := range r.Reasons {
		if reason.Code == forecast.NotEnoughHistory {
			return true
		}
	}
	return false
}

// scaled returns how KEDA scales the workload, or why there can't be a forecast. The
// usage per pod comes from the last analysis, which checked it with the autoscaler.
func (j *forecastJob) scaled(ctx context.Context) (*forecastBasis, *forecast.Result, error) {
	not := func(code forecast.Code, format string, args ...any) (*forecastBasis, *forecast.Result, error) {
		return nil, new(forecast.Not(forecast.StateNotCovered, code, format, args...)), nil
	}
	if j.run.objects() == nil {
		return not(forecast.NoAgent, "The cluster of the workload has no agent")
	}
	var plain, keda []string
	for _, a := range j.tailoring.Status.Autoscalers {
		switch {
		case a.Kind == autoscalingv1alpha1.AutoscalerKindScaledObject:
			keda = append(keda, a.Name)
		case a.Kind == autoscalingv1alpha1.AutoscalerKindHPA && a.ManagedBy == "":
			plain = append(plain, a.Name)
		}
	}
	switch {
	case len(plain)+len(keda) == 0:
		return not(forecast.NoKeda, "No ScaledObject scales the workload")
	case len(plain)+len(keda) > 1:
		return not(forecast.SeveralAutoscalers, "Several autoscalers scale the workload")
	case len(keda) == 0:
		return not(forecast.PlainHPA, "The HorizontalPodAutoscaler %s scales the workload. Only a ScaledObject of KEDA can use a forecast", plain[0])
	}
	object, err := j.run.scaledObject(ctx, client.ObjectKey{Namespace: j.workload.Namespace, Name: keda[0]})
	if err != nil {
		return nil, nil, err
	}
	switch {
	case object == nil:
		return not(forecast.NoKeda, "The ScaledObject %s is gone", keda[0])
	case object.paused:
		return not(forecast.Paused, "The ScaledObject %s is paused", keda[0])
	case object.min < 1 || object.idle:
		return not(forecast.ScalesToZero, "The ScaledObject %s can scale to zero. Set minReplicaCount to at least 1 and remove idleReplicaCount", keda[0])
	case object.formula:
		return not(forecast.HasFormula, "The ScaledObject %s has a formula in scalingModifiers", keda[0])
	case object.min >= object.max:
		return not(forecast.FixedReplicas, "The ScaledObject %s has the same minimum and maximum", keda[0])
	}
	if ok, err := j.compareInputs(ctx, keda[0]); err != nil {
		return nil, nil, err
	} else if !ok {
		return nil, new(forecast.Not(forecast.StateWaiting, forecast.RequestNotConfirmed,
			"The cpu requests or the cpu target have changed. The next analysis has to confirm the usage per pod at the target")), nil
	}
	basis := &forecastBasis{Limits: j.limits, Target: forecast.Target{Min: object.min, Max: object.max, Behavior: object.behavior}}
	return j.withTarget(ctx, basis, keda[0])
}

// changeMode applies another mode to what was forecast last, so that it doesn't depend on
// the metrics how soon KEDA gets it, or gets nothing any more.
func (j *forecastJob) changeMode(ctx context.Context) error {
	if j.last == nil || j.last.report.Mode == j.mode {
		return nil
	}
	report := j.last.report
	report.Mode = j.mode
	if err := j.save(ctx, report, j.last.data, untested); err != nil {
		return err
	}
	if j.mode == autoscalingv1alpha1.ForecastWrite || j.tailoring.Status.ForecastTrigger != nil {
		// The wish changed with the mode; the next analysis takes it out or puts it in.
		_ = j.fleet.analyzeNow(ctx, j.lease.Key, j.now)
	}
	return nil
}

// confirmFor is how long analyses are made due for new requests or another target. A
// rollout that takes longer waits for the normal ones.
const confirmFor = time.Hour

// compareInputs reports whether the last analysis knows the usage per pod with the
// requests and targets there are now. Otherwise it makes the next one due.
func (j *forecastJob) compareInputs(ctx context.Context, scaledObject string) (bool, error) {
	scaled, inputs, err := j.run.scalingInputs(ctx, j.workload.Namespace, scaledObject)
	if err != nil {
		return false, err
	}
	j.object = scaled
	j.seen = forecastData{ScaledObject: scaledObject, Inputs: inputs}
	switch last := j.last; {
	case last != nil && last.data.ScaledObject == scaledObject && last.data.Inputs != "" && (last.data.Inputs == inputs || inputs == ""):
		j.seen.InputsSince = last.data.InputsSince
	case inputs != "":
		// The first time counts too: nobody knows whether the last analysis was with these.
		j.seen.InputsSince = &j.now
	}
	since, analyzed := j.seen.InputsSince, j.tailoring.Status.LastAnalysis
	if since == nil || analyzed != nil && !analyzed.Timestamp.Time.Before(since.Truncate(time.Second)) {
		return true, nil
	}
	return false, j.confirmSoon(ctx)
}

func (j *forecastJob) confirmSoon(ctx context.Context) error {
	if since := j.seen.InputsSince; since == nil || j.now.Sub(*since) > confirmFor {
		return nil
	}
	return j.fleet.analyzeNow(ctx, j.lease.Key, j.now)
}

// withTarget adds the cpu target. With several, the one for all containers counts.
func (j *forecastJob) withTarget(ctx context.Context, basis *forecastBasis, name string) (*forecastBasis, *forecast.Result, error) {
	var t *autoscalingv1alpha1.ConversionTarget
	if s := j.tailoring.Status.Scaling; s != nil && s.Conversion != nil {
		for i := range s.Conversion.Targets {
			if o := &s.Conversion.Targets[i]; o.Resource == scaling.ResourceCPU && (t == nil || o.Container < t.Container) {
				t = o
			}
		}
	}
	if t == nil {
		return nil, new(forecast.Not(forecast.StateNotCovered, forecast.NoCPUTrigger, "The ScaledObject %s has no cpu trigger", name)), nil
	}
	basis.Container, basis.Inputs = t.Container, j.seen.Inputs
	perPod := t.Before.AverageValue
	if t.After != nil && t.After.AverageValue != nil {
		perPod = t.After.AverageValue
	}
	switch {
	case perPod != nil && perPod.Sign() > 0:
		basis.Target.CPUPerPod = perPod.AsApproximateFloat64()
		if t.RequestBase != nil {
			basis.Target.CPURequest = t.RequestBase.AsApproximateFloat64()
		} else {
			basis.Target.CPURequest = j.request(t.Container)
		}
		return basis, nil, nil
	case t.State == autoscalingv1alpha1.TargetWaiting:
		// The request is only unknown until the pods are replaced.
		if last := j.last; (t.Reason == sizing.ReasonRolloutInProgress || t.Reason == sizing.ReasonNoRunningPods) &&
			last != nil && last.data.Basis != nil && last.data.Basis.Container == t.Container && last.data.Basis.Inputs == basis.Inputs {
			basis.Target.CPUPerPod, basis.Target.CPURequest = last.data.Basis.Target.CPUPerPod, last.data.Basis.Target.CPURequest
			return basis, nil, nil
		}
		if err := j.confirmSoon(ctx); err != nil {
			return nil, nil, err
		}
		return nil, new(forecast.Not(forecast.StateWaiting, forecast.RequestNotConfirmed, "%s", t.Message)), nil
	}
	return nil, new(forecast.Not(forecast.StateNotCovered, forecast.RequestNotConfirmed,
		"The usage per pod at the target isn't known: %s", t.Message)), nil
}

// request returns the cpu request of the pods, or 0 when it isn't known.
func (j *forecastJob) request(container string) (cores float64) {
	for _, c := range j.tailoring.Status.LastAnalysis.Containers {
		r := c.Current.Requests
		if r != nil && r.CPU != nil && c.Role != autoscalingv1alpha1.ContainerRoleInit && (container == "" || container == c.Name) {
			cores += r.CPU.AsApproximateFloat64()
		}
	}
	return cores
}

// scaledObject is what matters of one here.
type scaledObject struct {
	min, max              int32
	idle, formula, paused bool
	behavior              *autoscalingv2.HorizontalPodAutoscalerBehavior
}

// addStarts adds the starts of pods that the agent has measured since the last forecast.
func (j *forecastJob) addStarts(ctx context.Context, data *forecastData) error {
	k := agentlink.PodStartsKey(j.workload.Namespace, j.workload.Kind, j.workload.Name)
	err := j.fleet.DB.Query(ctx, func(rows pgx.Rows) error {
		var content []byte
		if err := rows.Scan(&content); err != nil {
			return err
		}
		var sent agentlink.PodStarts
		if err := json.Unmarshal(content, &sent); err != nil {
			return fmt.Errorf("the starts of the pods can't be read: %w", err)
		}
		data.Starts = mergeStarts(data.Starts, sent.Starts)
		return nil
	}, "SELECT content FROM cluster_objects WHERE cluster_id = $1 AND api_group = $2 AND kind = $3 AND namespace = $4 AND name = $5",
		j.run.place.ID, k.Group, k.Kind, k.Namespace, k.Name)
	data.Starts = slices.DeleteFunc(data.Starts, func(s agentlink.PodStart) bool { return s.At.Before(j.now.Add(-forecast.StartsKept)) })
	data.Starts = data.Starts[max(0, len(data.Starts)-maxStarts):]
	return err
}

// mergeStarts returns kept with what is new in sent, sorted by time. The agent sends each
// start several times, but pods that were added together can also have equal ones.
func mergeStarts(kept, sent []agentlink.PodStart) []agentlink.PodStart {
	type start struct{ at, seconds int64 }
	of := func(s agentlink.PodStart) start { return start{s.At.UnixNano(), s.Seconds} }
	known := map[start]int{}
	for _, s := range kept {
		known[of(s)]++
	}
	out := slices.Clone(kept)
	for _, s := range sent {
		if known[of(s)]--; known[of(s)] < 0 {
			out = append(out, s)
		}
	}
	slices.SortStableFunc(out, func(a, b agentlink.PodStart) int { return a.At.Compare(b.At) })
	return out
}
