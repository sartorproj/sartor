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

package clusters

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/podvalues"
)

// MetricsSource says where the usage of the workloads in a cluster is read from.
type MetricsSource string

// The metrics sources.
const (
	// MetricsAuto is the agent if it can reach a metrics backend, and else the
	// central one.
	MetricsAuto MetricsSource = "auto"
	// MetricsAgent asks the backend of the cluster through its agent.
	MetricsAgent MetricsSource = "agent"
	// MetricsCentral asks the backend of the Atelier.
	MetricsCentral MetricsSource = "central"
)

// Valid tells whether it is one of the constants.
func (m MetricsSource) Valid() bool {
	return slices.Contains([]MetricsSource{MetricsAuto, MetricsAgent, MetricsCentral}, m)
}

// Metrics says how to read the usage of a cluster.
type Metrics struct {
	Source MetricsSource
	// Label is the value of the cluster label in the central metrics; empty for
	// the name of the cluster.
	Label string
	// CheckedAt is when the backend was last asked, and Error what went wrong.
	CheckedAt *time.Time
	Error     string
}

// MetricsOf returns the source that is used, never MetricsAuto.
func MetricsOf(source MetricsSource, capabilities []string) MetricsSource {
	if source != MetricsAuto {
		return source
	}
	if canQuery(capabilities) {
		return MetricsAgent
	}
	return MetricsCentral
}

func canQuery(capabilities []string) bool {
	return slices.Contains(capabilities, agentlink.CapabilityPromQL) || slices.Contains(capabilities, agentlink.CapabilityClickHouse)
}

// Resize says which pods of a cluster can get other values than their workload has.
type Resize string

const (
	// ResizeUnknown is for an agent that hasn't found out, or is too old to say so.
	ResizeUnknown Resize = ""
	// ResizeNone is for an API without pods/resize.
	ResizeNone Resize = "none"
	// ResizeRunningPods is for one that can only change running pods. New ones come with what the
	// workload has, until the agent changes them too.
	ResizeRunningPods Resize = "runningPods"
	// ResizeAllPods is for one where new pods can get other values right away.
	ResizeAllPods Resize = "allPods"
)

// ResizeOf returns what an agent says about its cluster.
func ResizeOf(capabilities []string) Resize {
	switch {
	case slices.Contains(capabilities, agentlink.CapabilityNoResize):
		return ResizeNone
	case !slices.Contains(capabilities, agentlink.CapabilityResize):
		return ResizeUnknown
	case slices.Contains(capabilities, agentlink.CapabilityNewPods):
		return ResizeAllPods
	}
	return ResizeRunningPods
}

// Place is what an analysis has to know about a cluster with an agent.
type Place struct {
	ID   int64
	Name string
	// Label is the value of the cluster label in the central metrics.
	Label string
	// Source is MetricsAgent or MetricsCentral.
	Source MetricsSource
	// CanQuery tells whether the agent can ask a metrics backend.
	CanQuery bool
	// ClickHouse is true when that backend is a ClickHouse, and not a Prometheus.
	ClickHouse bool
	// Complete is true when everything there is in the cluster was sent once, and
	// Connected when the agent keeps it up to date now.
	Complete, Connected bool
	// Controller is true while a controller in the cluster analyzes its Tailorings.
	Controller bool
	// Leftover is true when the agent sends everything that a controller has left,
	// and LeftoverUnread when it usually does, but can't at the moment.
	Leftover, LeftoverUnread bool
	// HadController is true when a controller was in the cluster before.
	HadController bool
	// CanMark tells whether the agent keeps marks, see Store.NewMark.
	CanMark bool
	// CanApply tells whether the agent can change the pods of the cluster.
	CanApply bool
	// CanDrain tells whether the agent can empty nodes.
	CanDrain bool
	// Resize is what the API of the cluster lets the agent do with pods.
	Resize Resize
	// ApplyLimits are what the agent allows for a change, or nil if it hasn't said.
	ApplyLimits *podvalues.Limits
	// UID is that of the namespace kube-system, and Kubernetes the version of the cluster.
	UID, Kubernetes string
	// ForecastAddress is where KEDA reads forecasts from the agent, or empty when the
	// agent can't answer it.
	ForecastAddress string
}

// Places returns the clusters whose agents have registered.
func (s *Store) Places(ctx context.Context) (list []Place, err error) {
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var p Place
		var capabilities []string
		err := rows.Scan(&p.ID, &p.Name, &p.Label, &p.Source, &capabilities, &p.Complete, &p.Connected, &p.Controller,
			&p.Leftover, &p.LeftoverUnread, &p.HadController, &p.ForecastAddress,
			&p.UID, &p.Kubernetes, &p.ApplyLimits)
		if !slices.Contains(capabilities, agentlink.CapabilityForecast) {
			p.ForecastAddress = ""
		}
		p.CanMark, p.CanApply = slices.Contains(capabilities, agentlink.CapabilityMark), slices.Contains(capabilities, agentlink.CapabilityApply)
		p.CanDrain = slices.Contains(capabilities, agentlink.CapabilityDrain)
		p.Resize = ResizeOf(capabilities)
		p.CanQuery, p.ClickHouse = canQuery(capabilities), slices.Contains(capabilities, agentlink.CapabilityClickHouse)
		p.Source = MetricsOf(p.Source, capabilities)
		list = append(list, p)
		return err
	}, `SELECT c.id, c.name, COALESCE(NULLIF(a.metrics_label, ''), c.name), a.metrics_source, a.capabilities, a.snapshot_at IS NOT NULL,
			a.closed_at IS NULL AND COALESCE(a.last_seen_at > now() - $1::interval, false),
			EXISTS (SELECT FROM agent_problems p WHERE p.cluster_id = a.cluster_id AND p.code = $2),
			a.collectors @? $3::jsonpath, a.collectors @? $4::jsonpath, a.had_controller, a.forecast_address,
			COALESCE(a.cluster_uid, ''), a.kubernetes_version, a.apply_limits
		FROM agents a JOIN clusters c ON c.id = a.cluster_id WHERE a.registered_at IS NOT NULL ORDER BY c.id`, seenWithin, ProblemControllerRunning,
		leftover(`@.state == "active" && !exists(@.omitted)`), leftover(`@.state == "failed"`))
	return list, err
}

// leftover finds the collector of what controllers have left, if it is like that.
func leftover(like string) string {
	return fmt.Sprintf(`$[*] ? (@.kind == %q && %s)`, agentlink.KindTailoringStatus, like)
}

// SetMetrics changes where the usage of a cluster is read from. A nil value stays
// as it is.
func (s *Store) SetMetrics(ctx context.Context, name string, source *MetricsSource, label *string, by actor.Actor) error {
	if source != nil && !source.Valid() {
		return errors.New("the metrics source must be auto, agent or central")
	}
	return s.db.InTx(ctx, func(tx pgx.Tx) error { return setMetrics(ctx, tx, name, source, label, by) })
}

func setMetrics(ctx context.Context, tx pgx.Tx, name string, source *MetricsSource, label *string, by actor.Actor) error {
	var id int64
	var newSource, newLabel string
	err := tx.QueryRow(ctx, `UPDATE agents SET metrics_source = COALESCE($2, metrics_source), metrics_label = COALESCE($3, metrics_label),
			metrics_checked_at = NULL, metrics_error = ''
		FROM clusters c WHERE c.id = cluster_id AND c.name = $1 RETURNING cluster_id, metrics_source, metrics_label`, name, source, label).
		Scan(&id, &newSource, &newLabel)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnknown
	}
	if err != nil {
		return err
	}
	// What was found out about the last source doesn't count for this one.
	if err := setState(ctx, tx, id, ProblemMetrics, ""); err != nil {
		return err
	}
	return audit.Record(ctx, tx, event(audit.ClusterUpdate, name, by, map[string]any{
		"metricsSource": newSource, "metricsLabel": newLabel,
	}))
}

// The times between two checks of central metrics.
const (
	CheckCentral      = 10 * time.Minute
	CheckCentralAgain = time.Minute
)

// ClaimMetricsCheck tells whether the central metrics of a cluster have to be
// checked, and keeps other servers from doing it too. Before the first result they can all
// do it, so that nobody takes the claim for a result.
func (s *Store) ClaimMetricsCheck(ctx context.Context, cluster int64) (bool, error) {
	claimed, err := s.db.Exec(ctx, `UPDATE agents SET metrics_checked_at = CASE WHEN metrics_checked_at IS NOT NULL THEN now() END
		WHERE cluster_id = $1 AND (metrics_checked_at IS NULL
		OR metrics_checked_at <= now() - CASE WHEN metrics_error = '' THEN $2::interval ELSE $3::interval END)`, cluster, CheckCentral, CheckCentralAgain)
	return claimed > 0, err
}

// SetMetricsCheck records whether the usage of a cluster can be read. problem is
// empty if it can.
func (s *Store) SetMetricsCheck(ctx context.Context, cluster int64, problem string) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE agents SET metrics_checked_at = now(), metrics_error = $2 WHERE cluster_id = $1", cluster, problem)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if problem != "" {
			problem = "The usage of the workloads can't be read, so there are no new recommendations: " + problem
		}
		return setState(ctx, tx, cluster, ProblemMetrics, problem)
	})
}
