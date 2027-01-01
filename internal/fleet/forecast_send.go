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
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/forecast"
)

const (
	sendForecastsEvery = 10 * time.Second
	// maxForecastsSize is that of one message. Agents refuse much larger ones.
	maxForecastsSize = 512 << 10
	// sendForecastsTimeout is for one message.
	sendForecastsTimeout = 30 * time.Second
)

// servedForecast is what KEDA gets for a ScaledObject.
type servedForecast struct {
	ScaledObject string `json:"scaledObject"`
	// Inputs are those of agentlink.ScalingInputs that it is for.
	Inputs string `json:"inputs,omitempty"`
	// Withheld is why KEDA gets nothing now, or empty.
	Withheld   forecast.AnswerReason `json:"withheld,omitempty"`
	Start      time.Time             `json:"start,omitzero"`
	Runs       []podRun              `json:"runs,omitempty"`
	ValidUntil time.Time             `json:"validUntil,omitzero"`
}

// podRun is how many steps in a row need the same number of pods.
type podRun struct {
	Steps int32 `json:"steps"`
	Pods  int32 `json:"pods"`
}

// serve returns what KEDA gets with this report, or nil for nothing.
func (j *forecastJob) serve(report *forecast.Report, data *forecastData) *servedForecast {
	if report.Mode != autoscalingv1alpha1.ForecastWrite || data.ScaledObject == "" {
		return nil
	}
	withheld := func(why forecast.AnswerReason) *servedForecast {
		return &servedForecast{ScaledObject: data.ScaledObject, Withheld: why}
	}
	switch report.State {
	case forecast.StatePaused, forecast.StateNotGoodEnough:
		return withheld(forecast.AnswerNotAccurate)
	case forecast.StateNotCovered:
		return withheld(forecast.AnswerOff)
	case forecast.StateReady:
		if report.ForecastAt == nil || report.Lead == nil || data.Basis == nil {
			break
		}
		out := &servedForecast{
			ScaledObject: data.ScaledObject, Inputs: data.Basis.Inputs, Start: data.Next.Start.UTC(),
			ValidUntil: report.ForecastAt.Add(j.maxAge).UTC(),
		}
		for _, p := range data.Basis.Target.Points(data.Next, *report.Lead) {
			if n := len(out.Runs); n > 0 && out.Runs[n-1].Pods == p.PodsAhead {
				out.Runs[n-1].Steps++
			} else {
				out.Runs = append(out.Runs, podRun{1, p.PodsAhead})
			}
		}
		return out
	}
	// Something is only missing for a while. The last one counts until it expires.
	if j.last != nil && j.last.served != nil && j.last.served.ScaledObject == data.ScaledObject {
		return j.last.served
	}
	return nil
}

func (s *servedForecast) message(namespace string) *agentv1.Forecast {
	m := &agentv1.Forecast{Namespace: namespace, ScaledObject: s.ScaledObject, Inputs: s.Inputs}
	switch s.Withheld {
	case "":
	case forecast.AnswerNotAccurate:
		m.Withheld = agentv1.ForecastWithheld_FORECAST_WITHHELD_NOT_ACCURATE
		return m
	default:
		m.Withheld = agentv1.ForecastWithheld_FORECAST_WITHHELD_OFF
		return m
	}
	m.Start, m.Step, m.ValidUntil = timestamppb.New(s.Start), durationpb.New(forecast.Step), timestamppb.New(s.ValidUntil)
	for _, r := range s.Runs {
		m.Runs = append(m.Runs, &agentv1.PodRun{Steps: r.Steps, Pods: r.Pods})
	}
	return m
}

// sentForecasts are what the agents that are connected to this server have.
type sentForecasts struct {
	mu       sync.Mutex
	sessions map[string]*sentTo
}

type sentTo struct {
	session int64
	// complete is true once the agent has everything.
	complete bool
	rows     map[string]sentRow
}

// sentRow is a row of the table by its key.
type sentRow struct {
	updated                 time.Time
	namespace, scaledObject string
}

// sendForecasts gives the agents that are connected here what they don't have yet.
func (f *Fleet) sendForecasts(ctx context.Context) error {
	connected := f.Agents.Connected(agentlink.CapabilityForecast)
	f.sent.mu.Lock()
	if f.sent.sessions == nil {
		f.sent.sessions = map[string]*sentTo{}
	}
	for cluster := range f.sent.sessions {
		if !slices.Contains(connected, cluster) {
			delete(f.sent.sessions, cluster)
		}
	}
	f.sent.mu.Unlock()

	var running sync.WaitGroup
	for _, cluster := range connected {
		running.Go(func() {
			if err := f.sendForecastsTo(ctx, cluster); err != nil && ctx.Err() == nil {
				f.Log.Error(err, "Could not send forecasts to an agent, trying again", "cluster", cluster)
			}
		})
	}
	running.Wait()
	return nil
}

func (f *Fleet) sendForecastsTo(ctx context.Context, cluster string) error {
	session, err := f.Agents.Session(cluster, agentlink.CapabilityForecast)
	if err != nil {
		return nil // It went away.
	}
	f.sent.mu.Lock()
	to := f.sent.sessions[cluster]
	if to == nil || to.session != session {
		to = &sentTo{session: session, rows: map[string]sentRow{}}
		f.sent.sessions[cluster] = to
	}
	f.sent.mu.Unlock()

	const key = "concat_ws('/', namespace, kind, name, component, api_group)"
	now, changed := map[string]bool{}, []string{}
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var k string
		var updated time.Time
		if err := rows.Scan(&k, &updated); err != nil {
			return err
		}
		if now[k] = true; !to.rows[k].updated.Equal(updated) {
			changed = append(changed, k)
		}
		return nil
	}, "SELECT "+key+", updated_at FROM forecasts WHERE cluster = $1 AND served IS NOT NULL", cluster)
	if err != nil {
		return err
	}

	b := &forecastBatch{fleet: f, cluster: cluster, to: to, message: &agentv1.Forecasts{}, rows: map[string]sentRow{}}
	for k, row := range to.rows {
		if now[k] {
			continue
		}
		// Another workload can have the same ScaledObject now. The agent gets its forecast
		// again, because it can have the one of the workload that is gone.
		again := false
		for other, r := range to.rows {
			if now[other] && r.namespace == row.namespace && r.scaledObject == row.scaledObject {
				again = true
				if !slices.Contains(changed, other) {
					changed = append(changed, other)
				}
			}
		}
		if again {
			b.rows[k] = sentRow{}
		} else {
			off := &agentv1.Forecast{
				Namespace: row.namespace, ScaledObject: row.scaledObject, Withheld: agentv1.ForecastWithheld_FORECAST_WITHHELD_OFF,
			}
			if err := b.add(ctx, k, sentRow{}, off); err != nil {
				return err
			}
		}
	}
	for part := range slices.Chunk(changed, 200) {
		type loaded struct {
			key    string
			row    sentRow
			served servedForecast
		}
		var list []loaded
		err := f.DB.Query(ctx, func(rows pgx.Rows) error {
			var l loaded
			var content []byte
			if err := rows.Scan(&l.key, &l.row.namespace, &l.row.updated, &content); err != nil {
				return err
			}
			if err := json.Unmarshal(content, &l.served); err != nil {
				return fmt.Errorf("a forecast can't be read: %w", err)
			}
			l.row.scaledObject = l.served.ScaledObject
			list = append(list, l)
			return nil
		}, "SELECT "+key+", namespace, updated_at, served FROM forecasts WHERE cluster = $1 AND served IS NOT NULL AND "+key+" = ANY($2)", cluster, part)
		if err != nil {
			return err
		}
		for _, l := range list {
			if err := b.add(ctx, l.key, l.row, l.served.message(l.row.namespace)); err != nil {
				return err
			}
		}
	}
	if len(b.rows) == 0 && to.complete {
		return nil
	}
	b.message.Complete = true
	return b.send(ctx)
}

// forecastBatch collects forecasts until they fill a message.
type forecastBatch struct {
	fleet   *Fleet
	cluster string
	to      *sentTo
	message *agentv1.Forecasts
	rows    map[string]sentRow
	size    int
}

// add sends what was collected first when there is no space left. An empty row is for one
// that is gone.
func (b *forecastBatch) add(ctx context.Context, key string, row sentRow, m *agentv1.Forecast) error {
	size := proto.Size(m) + 8
	if b.size+size > maxForecastsSize && len(b.rows) > 0 {
		if err := b.send(ctx); err != nil {
			return err
		}
	}
	b.message.Forecasts, b.size, b.rows[key] = append(b.message.Forecasts, m), b.size+size, row
	return nil
}

func (b *forecastBatch) send(ctx context.Context) error {
	limited, cancel := context.WithTimeout(ctx, sendForecastsTimeout)
	defer cancel()
	if err := b.fleet.Agents.SendForecasts(limited, b.cluster, b.to.session, b.message); err != nil {
		return err
	}
	for key, row := range b.rows {
		if row.scaledObject == "" {
			delete(b.to.rows, key)
		} else {
			b.to.rows[key] = row
		}
	}
	b.to.complete = b.to.complete || b.message.GetComplete()
	b.message, b.rows, b.size = &agentv1.Forecasts{}, map[string]sentRow{}, 0
	return nil
}

// scalingInputs returns the ScaledObject as the agent has sent it, and agentlink.ScalingInputs,
// or none while the workload isn't known.
func (a *analysis) scalingInputs(ctx context.Context, namespace, scaledObject string) (scaled agentlink.Scaled, inputs string, err error) {
	object, err := a.content(ctx, agentlink.Key{Group: "keda.sh", Kind: "ScaledObject", Namespace: namespace, Name: scaledObject})
	if err != nil || object == nil {
		return scaled, "", err
	}
	if scaled, err = agentlink.ScaledOf(namespace, object); err != nil {
		return scaled, "", err
	}
	workload, err := a.content(ctx, scaled.Workload)
	if err != nil || workload == nil {
		return scaled, "", err
	}
	inputs, err = agentlink.ScalingInputs(object, workload)
	return scaled, inputs, err
}

// content returns an object as the agent has sent it, or nil.
func (a *analysis) content(ctx context.Context, k agentlink.Key) (content []byte, err error) {
	err = a.fleet.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&content) },
		"SELECT content FROM cluster_objects WHERE cluster_id = $1 AND api_group = $2 AND kind = $3 AND namespace = $4 AND name = $5",
		a.place.ID, k.Group, k.Kind, k.Namespace, k.Name)
	return content, err
}

// analyzeNow makes the next analysis due. One that runs at the moment can undo that, so
// callers look again.
func (f *Fleet) analyzeNow(ctx context.Context, key string, now time.Time) error {
	cluster, name, err := parseKey(key)
	if err != nil {
		return err
	}
	return f.DB.InTx(ctx, func(tx pgx.Tx) error {
		free, err := tx.Exec(ctx, `UPDATE jobs SET run_at = now() WHERE kind = $1 AND key = $2 AND (leased_until IS NULL OR leased_until <= now())`,
			analysisKind, key)
		if err != nil || free.RowsAffected() == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE tailoring_status SET status = (status::jsonb || jsonb_build_object('nextAnalysisTime', $4::text))::json
			WHERE cluster_id = $1 AND namespace = $2 AND name = $3 AND status->'lastAnalysis' IS NOT NULL`,
			cluster, name.Namespace, name.Name, now.UTC().Format(time.RFC3339))
		return err
	})
}
