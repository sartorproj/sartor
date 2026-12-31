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
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// minLate is for a short interval, where a few analyses that take long make others late.
const minLate = 2 * time.Minute

// Late says that analyses are repeated later than they should be.
type Late struct {
	// By is how late the oldest one is that is due.
	By, Interval time.Duration
	// Due is how many are due, without first analyses.
	Due int
}

func (l *Late) String() string {
	return fmt.Sprintf("Analyses are late: one has been due for %s, and each should be repeated every %s. Until they have caught up, recommendations are older than they should be. "+
		"After the servers or an agent were away, that ends by itself. If it lasts, the servers can't keep up: set a longer --analysis-interval or run more replicas",
		l.By.Round(time.Second), l.Interval)
}

// Late returns nil while the analyses of the clusters whose agents are connected are
// repeated in time, or almost.
func (f *Fleet) Late(ctx context.Context) (*Late, error) {
	online, err := f.connected(ctx)
	if err != nil {
		return nil, err
	}
	l := &Late{Interval: f.interval()}
	err = f.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&l.By, &l.Due) },
		`SELECT COALESCE(now() - min(run_at), interval '0'), count(*) FROM jobs WHERE kind = $1 AND attempt > 0 AND run_at <= now() AND run_at > '-infinity'
			AND (leased_until IS NULL OR leased_until <= now()) AND cluster_id = ANY ($2)`, analysisKind, online)
	if err != nil || l.By <= max(l.Interval/10, minLate) {
		return nil, err
	}
	return l, nil
}

// checkLate logs when that begins and ends.
func (f *Fleet) checkLate(ctx context.Context) error {
	late, err := f.Late(ctx)
	if err != nil {
		return err
	}
	switch {
	case late != nil && !f.late:
		f.Log.Info(late.String(), "due", late.Due, "late", late.By.Round(time.Second).String())
	case late == nil && f.late:
		f.Log.Info("The analyses are repeated in time again")
	}
	f.late = late != nil
	return nil
}
