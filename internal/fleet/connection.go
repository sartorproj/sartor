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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// sourceCheckPrefix is before the names of the checks of the Atelier's metrics backend,
// which are next to those of integrations.
const sourceCheckPrefix = "metrics:"

// sourceCheckOf has another name for each backend, so that the result for the last one
// doesn't count for a new one.
func sourceCheckOf(atelier *autoscalingv1alpha1.Atelier) (string, error) {
	settings, err := json.Marshal([]any{atelier.Spec.Prometheus, atelier.Spec.MetricsSource})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(settings)
	return sourceCheckPrefix + hex.EncodeToString(sum[:8]), nil
}

// sourceCheck is what is known about the Atelier's metrics backend.
type sourceCheck struct {
	at      *time.Time // nil before the first check
	problem string
}

func (f *Fleet) sourceCheck(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (c sourceCheck, err error) {
	name, err := sourceCheckOf(atelier)
	if err != nil {
		return c, err
	}
	return c, f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&c.at, &c.problem) },
		"SELECT checked_at, message FROM integration_checks WHERE integration = $1", name)
}

// checkSource checks the Atelier's metrics backend when it is time to. Several servers can
// do that at once, which does no harm.
func (f *Fleet) checkSource(ctx context.Context) error {
	atelier, err := f.Own.Atelier(ctx)
	if errors.Is(err, store.ErrNoAtelier) {
		return nil
	}
	if err != nil {
		return err
	}
	last, err := f.sourceCheck(ctx, atelier)
	if err != nil {
		return err
	}
	wait := clusters.CheckCentral
	if last.problem != "" {
		wait = clusters.CheckCentralAgain
	}
	if last.at != nil && time.Since(*last.at) < wait {
		return nil
	}
	limited, cancel := context.WithTimeout(ctx, checkEvery/2)
	defer cancel()
	_, err = f.CheckSource(limited, atelier)
	return err
}

// CheckSource asks the Atelier's metrics backend now, and keeps the result. problem is
// empty if it answers, and has no credentials.
func (f *Fleet) CheckSource(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (problem string, err error) {
	name, err := sourceCheckOf(atelier)
	if err != nil {
		return "", err
	}
	asking, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	src, failure := factory.New(asking, f.Kubernetes, atelier, f.Namespace, factory.Options{})
	if failure == nil {
		failure = src.CheckConnection(asking)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	code := ""
	if failure != nil {
		code, problem = "failed", service.WithoutCredentials(asText(failure.Error()))
	}
	return problem, f.DB.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM integration_checks WHERE starts_with(integration, $1) AND integration <> $2", sourceCheckPrefix, name); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO integration_checks (integration, checked_at, error_code, message) VALUES ($1, now(), $2, $3)
			ON CONFLICT (integration) DO UPDATE SET checked_at = now(), error_code = $2, message = $3`, name, code, problem)
		return err
	})
}

// sourceTimeout leaves time to answer a request that asks for a check.
const sourceTimeout = 10 * time.Second

// MetricsSource tells whether the metrics can be read, without the clusters that aren't in
// scope. No controller has to run for that, so it isn't what the status of the Atelier says.
func (f *Fleet) MetricsSource(ctx context.Context, atelier *autoscalingv1alpha1.Atelier, scope access.Scope) (service.MetricsSourceSummary, error) {
	out := service.MetricsBackendOf(atelier)
	byServer, err := f.readsSource(ctx)
	if errors.Is(err, database.ErrUnavailable) {
		return out, nil // nobody knows
	}
	if err != nil {
		return out, err
	}
	known, err := f.Clusters.List(ctx, scope)
	if errors.Is(err, database.ErrUnavailable) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	for _, c := range known {
		if c.RegisteredAt != nil {
			out.Clusters = append(out.Clusters, metricsIn(c, out.Type, scope.Includes(c.Name, ""), time.Now()))
		}
	}
	if !byServer {
		out.CheckedBy = service.CheckedByAgents
		out.Connected, out.CheckedAt, out.Message = together(out.Clusters)
		return out, nil
	}
	out.CheckedBy = service.CheckedByServer
	check, err := f.sourceCheck(ctx, atelier)
	if errors.Is(err, database.ErrUnavailable) {
		return out, nil
	}
	if err == nil && check.at != nil {
		connected, at := check.problem == "", check.at.UTC()
		out.Connected, out.CheckedAt, out.Message = &connected, &at, check.problem
	}
	return out, err
}

// readsSource tells whether anything is read from the Atelier's metrics backend. When all
// metrics come from agents, it doesn't have to be there.
func (f *Fleet) readsSource(ctx context.Context) (bool, error) {
	view, err := f.View(ctx)
	if err != nil {
		return false, err
	}
	if len(view.Places) == 0 || slices.ContainsFunc(view.Places, func(p clusters.Place) bool { return p.Source == clusters.MetricsCentral }) {
		return true, nil
	}
	if _, agent := view.Place(f.Cluster); agent || view.OwnHere {
		return false, nil
	}
	// A controller can still analyze this cluster.
	own, err := f.Own.Tailorings(ctx, store.Filter{})
	return len(own) > 0, err
}

// metricsIn tells whether the usage of the workloads in a cluster can be read. central is
// the type of the Atelier's backend. Errors can name what is in other namespaces, so they
// are only for those who see whole clusters.
func metricsIn(c clusters.Cluster, central string, whole bool, now time.Time) service.ClusterMetrics {
	source := clusters.MetricsOf(c.Metrics.Source, c.Capabilities)
	out := service.ClusterMetrics{Cluster: c.Name, Source: string(source), Type: central}
	if source == clusters.MetricsAgent {
		switch {
		case slices.Contains(c.Capabilities, agentlink.CapabilityClickHouse):
			out.Type = string(autoscalingv1alpha1.MetricsSourceClickHouse)
		case slices.Contains(c.Capabilities, agentlink.CapabilityPromQL):
			out.Type = string(autoscalingv1alpha1.MetricsSourcePrometheus)
		default:
			out.Type = ""
		}
		if s := c.State(now); s != clusters.StateConnected && s != clusters.StateDisconnected {
			out.Message = "The agent of the cluster isn't connected"
			return out
		}
	}
	if c.Metrics.CheckedAt == nil {
		return out
	}
	connected, at := c.Metrics.Error == "", c.Metrics.CheckedAt.UTC()
	out.Connected, out.CheckedAt = &connected, &at
	switch {
	case connected:
	case whole:
		out.Message = service.WithoutCredentials(c.Metrics.Error)
	default:
		out.Message = "Ask somebody who can see the whole cluster"
	}
	return out
}

// together is what the agents say, as one: whether all can read the metrics, and nil if
// that isn't known of all and none has failed.
func together(all []service.ClusterMetrics) (connected *bool, oldest *time.Time, message string) {
	var failed []string
	unknown := len(all) == 0
	for _, c := range all {
		switch {
		case c.Connected == nil:
			unknown = true
			continue
		case !*c.Connected:
			failed = append(failed, c.Cluster)
		}
		if oldest == nil || c.CheckedAt.Before(*oldest) {
			oldest = c.CheckedAt
		}
	}
	if len(failed) > 0 {
		return new(bool), oldest, "The metrics can't be read in: " + strings.Join(failed, ", ")
	}
	if unknown {
		return nil, nil, ""
	}
	yes := true
	return &yes, oldest, ""
}
