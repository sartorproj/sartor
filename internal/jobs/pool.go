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

package jobs

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// defaultPoolPoll is how often a pool without work looks for some.
const defaultPoolPoll = 2 * time.Second

// Pool does the jobs of a kind of which there is one for each of many things,
// several at a time. Whoever creates them sets their cluster_id and version. A
// job whose version changes while it runs is due again right after.
type Pool struct {
	Kind Kind
	// Workers is how many jobs this server does at a time, and PerCluster how many
	// of them can be for the same cluster, so that a slow one leaves room for others.
	Workers, PerCluster int
	// Clusters returns the clusters whose jobs this server can do now.
	Clusters func(context.Context) ([]int64, error)
	// Poll is how often it looks for work; defaultPoolPoll when 0.
	Poll time.Duration
}

// RunPool does the jobs of the pool until ctx ends, and waits for those that run.
func (r *Runner) RunPool(ctx context.Context, p Pool) {
	if p.Poll <= 0 {
		p.Poll = defaultPoolPoll
	}
	var (
		workers sync.WaitGroup
		mu      sync.Mutex
		running = map[int64]int{}
		slots   = make(chan struct{}, p.Workers)
		ended   = make(chan struct{}, 1)
		failing = false
	)
	defer workers.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case slots <- struct{}{}:
		}
		mu.Lock()
		busy := map[int64]bool{}
		for cluster, n := range running {
			busy[cluster] = n >= p.PerCluster
		}
		mu.Unlock()
		lease, err := r.takeFrom(ctx, p, busy)
		if err != nil && ctx.Err() == nil && !failing {
			r.log.Error(err, "Could not look for jobs, trying again", "kind", p.Kind.Name)
		}
		failing = err != nil
		if lease == nil {
			<-slots
			select {
			case <-ctx.Done():
				return
			case <-ended: // Its cluster can have more.
			case <-time.After(p.Poll/2 + rand.N(p.Poll)):
			}
			continue
		}
		mu.Lock()
		running[lease.Cluster]++
		mu.Unlock()
		workers.Go(func() {
			if err := r.do(ctx, p.Kind, lease); err != nil {
				r.log.Error(err, "Could not finish a job, so it is repeated later", "kind", p.Kind.Name, "key", lease.Key)
			}
			mu.Lock()
			if running[lease.Cluster]--; running[lease.Cluster] == 0 {
				delete(running, lease.Cluster)
			}
			mu.Unlock()
			<-slots
			select {
			case ended <- struct{}{}:
			default:
			}
		})
	}
}

// takeFrom takes the job that is due the longest and whose cluster isn't busy.
func (r *Runner) takeFrom(ctx context.Context, p Pool, busy map[int64]bool) (*Lease, error) {
	clusters, err := p.Clusters(ctx)
	if err != nil {
		return nil, err
	}
	clusters = slices.DeleteFunc(slices.Clone(clusters), func(id int64) bool { return busy[id] })
	if len(clusters) == 0 {
		return nil, nil
	}
	var lease *Lease
	err = r.db.Query(taking(ctx), func(rows pgx.Rows) error {
		lease = &Lease{db: r.db}
		return rows.Scan(&lease.id, &lease.attempt, &lease.failures, &lease.version, &lease.Key, &lease.Cluster)
	}, `UPDATE jobs SET attempt = attempt + 1, leased_until = now() + $3
		WHERE id = (
			SELECT id FROM jobs
			WHERE kind = $1 AND cluster_id = ANY ($2) AND run_at <= now() AND (leased_until IS NULL OR leased_until <= now())
			ORDER BY run_at LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		RETURNING id, attempt, failures, version, key, cluster_id`, p.Kind.Name, clusters, p.Kind.Timeout)
	return lease, err
}
