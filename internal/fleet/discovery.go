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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/scan"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// Scan is service.Service.ScanWith.
type Scan func(context.Context, *autoscalingv1alpha1.Atelier, client.Reader, metrics.Source, scan.Options) (*scan.Report, error)

const (
	scanKind = "discover"

	// scanWorkers is how many clusters a server scans at once.
	scanWorkers = 2
)

func (f *Fleet) scans() jobs.Pool {
	return jobs.Pool{
		Kind:    jobs.Kind{Name: scanKind, Every: f.Discovery.Interval, Timeout: f.Discovery.Timeout(), Run: f.runScan},
		Workers: scanWorkers, PerCluster: 1, Clusters: f.ready,
	}
}

// syncScans makes sure that there is one scan for each cluster with an agent. The
// one the server runs in is scanned without the agent.
func (f *Fleet) syncScans(ctx context.Context) error {
	_, err := f.DB.Exec(ctx, `WITH wanted AS (
			SELECT c.id FROM agents a JOIN clusters c ON c.id = a.cluster_id WHERE a.registered_at IS NOT NULL AND c.name <> $2
		), gone AS (
			DELETE FROM jobs WHERE id IN (SELECT id FROM jobs j
				WHERE j.kind = $1 AND NOT EXISTS (SELECT FROM wanted w WHERE w.id = j.cluster_id) FOR UPDATE SKIP LOCKED)
		)
		INSERT INTO jobs (kind, key, cluster_id) SELECT $1, w.id::text, w.id FROM wanted w
		WHERE NOT EXISTS (SELECT FROM jobs j WHERE j.kind = $1 AND j.key = w.id::text)
		ON CONFLICT (kind, key) DO NOTHING`, scanKind, f.Cluster)
	return err
}

// runScan scans one cluster. When it fails, the report of the one before stays.
func (f *Fleet) runScan(ctx context.Context, lease *jobs.Lease) error {
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(places, func(p clusters.Place) bool { return strconv.FormatInt(p.ID, 10) == lease.Key })
	if i < 0 {
		return nil // It was removed.
	}
	run := &analysis{fleet: f, place: places[i]}
	start := time.Now()
	limited, cancel := context.WithTimeout(ctx, f.Discovery.Timeout()-min(f.saving, f.Discovery.Timeout()/2))
	defer cancel()
	report, err := f.scan(limited, run)
	// Neither says anything about the cluster.
	if interrupted := cmp.Or(run.interrupted.err(), ctx.Err()); interrupted != nil {
		return interrupted
	}
	log := f.Log.WithValues("cluster", run.place.Name)
	if err != nil {
		retry := service.DiscoveryRetry
		if errors.Is(err, store.ErrNoAtelier) || meta.IsNoMatchError(err) { // Its CRD can be missing too.
			retry = service.AtelierRetry
		}
		// Every retry would say the same about a missing Atelier.
		if retry != service.AtelierRetry || !f.atelierMissing.Swap(true) {
			log.Error(err, "scan failed")
		}
		lease.RunAgainIn(min(retry, f.Discovery.Interval))
		return lease.InTx(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO discovery_reports (cluster_id, error, failed_at) VALUES ($1, $2, now())
				ON CONFLICT (cluster_id) DO UPDATE SET error = excluded.error, failed_at = excluded.failed_at`,
				run.place.ID, asText(service.WithoutCredentials(err.Error())))
			return err
		})
	}
	f.atelierMissing.Store(false)
	log.Info("scan finished", "duration", time.Since(start).Round(time.Second), "workloads", report.Totals.Workloads,
		"analyzed", report.Totals.Analyzed, "partial", report.Partial)
	content, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO discovery_reports (cluster_id, report, generated_at) VALUES ($1, $2, now())
			ON CONFLICT (cluster_id) DO UPDATE SET report = excluded.report, generated_at = excluded.generated_at, error = '', failed_at = NULL`,
			run.place.ID, string(content))
		return err
	})
}

func (f *Fleet) scan(ctx context.Context, run *analysis) (*scan.Report, error) {
	objects, err := run.open(ctx, run.place.ID)
	if err != nil {
		return nil, err
	}
	atelier, err := f.Own.Atelier(ctx)
	if err != nil {
		return nil, err
	}
	src, label, err := run.metricsOf(ctx, atelier, false)
	if err != nil {
		return nil, err
	}
	opts := scan.Options{
		Cluster: run.place.Name, MetricsCluster: label, MetricsSource: "Atelier " + atelier.Name, Namespaces: f.Discovery.Namespaces,
		Concurrency: service.DiscoveryConcurrency, TargetKinds: f.TargetKinds, Now: f.Now,
	}
	if run.place.Source == clusters.MetricsAgent {
		opts.MetricsSource = "agent"
		// The GPUs in the central metrics are in the report on the own cluster.
		opts.GPU = &scan.GPUOptions{}
	}
	return f.Scan(ctx, atelier, objects, src, opts)
}

// discoveries keeps the reports, because decoding them takes long.
type discoveries struct {
	mu   sync.Mutex
	last map[string]discovered
}

type discovered struct {
	generatedAt time.Time
	service.Discovery
}

// Discoveries returns what the scans of the clusters in scope with an agent found, as last
// known while the database is away. Nobody may change the reports. It is
// service.ErrDiscoveryOff when nothing is scanned.
func (f *Fleet) Discoveries(ctx context.Context, scope access.Scope) (map[string]service.Discovery, error) {
	if f.Discovery == nil {
		return nil, service.ErrDiscoveryOff
	}
	d := &f.discoveries
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := f.refreshDiscoveries(ctx, d); err != nil && (d.last == nil || !errors.Is(err, database.ErrUnavailable)) {
		return nil, err
	}
	out := make(map[string]service.Discovery, len(d.last))
	for name, found := range d.last {
		if scope.Some(name) {
			out[name] = found.Discovery
		}
	}
	return out, nil
}

func (f *Fleet) refreshDiscoveries(ctx context.Context, d *discoveries) error {
	current := map[string]discovered{}
	var changed []string
	err := f.DB.Query(ctx, func(rows pgx.Rows) error {
		var name string
		var found discovered
		var generatedAt, failedAt *time.Time
		if err := rows.Scan(&name, &generatedAt, &found.Error, &failedAt); err != nil {
			return err
		}
		if failedAt != nil {
			found.FailedAt = *failedAt
		}
		if generatedAt != nil {
			found.generatedAt = *generatedAt
			if last, ok := d.last[name]; ok && last.generatedAt.Equal(*generatedAt) {
				found.Report = last.Report
			} else {
				changed = append(changed, name)
			}
		}
		current[name] = found
		return nil
	}, "SELECT c.name, d.generated_at, d.error, d.failed_at FROM discovery_reports d JOIN clusters c ON c.id = d.cluster_id WHERE c.name <> $1", f.Cluster)
	if err != nil {
		return err
	}
	for _, name := range changed {
		found := current[name]
		err := f.DB.Query(ctx, func(rows pgx.Rows) error {
			var content []byte
			if err := rows.Scan(&content, &found.generatedAt); err != nil {
				return err
			}
			found.Report = &scan.Report{}
			return json.Unmarshal(content, found.Report)
		}, "SELECT d.report, d.generated_at FROM discovery_reports d JOIN clusters c ON c.id = d.cluster_id WHERE c.name = $1", name)
		if err != nil {
			return err
		}
		current[name] = found
	}
	d.last = current
	return nil
}
