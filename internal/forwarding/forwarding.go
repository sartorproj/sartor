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

// Package forwarding sends alerts from Alertmanager on to services that decide who hears of them,
// with what Sartor found out about them.
//
// Each service has a job, so that one that is away doesn't keep the others waiting, and only one
// server at a time sends to it. Everything that has to be known after a restart is in the
// database. A request can still come twice, and then the service knows by its key that it is the
// same.
package forwarding

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/troubleshoot"
)

// source is the only receiver whose alerts are sent on. What other services sent already is
// theirs to route.
const source = "alertmanager"

// Options are what a Queue needs.
type Options struct {
	DB           *database.DB
	Integrations *integration.Set
	// Summary returns what is known about an alert, or nil if it was deleted.
	Summary func(ctx context.Context, alert string) (*troubleshoot.Summary, error)
	// Logs returns lines of the logs of an alert, and false as long as they can still come. It can
	// be nil.
	Logs func(ctx context.Context, alert string, lines int) (alertlogs.Excerpt, bool, error)
	Log  logr.Logger
}

// Queue has the alerts that are sent on.
type Queue struct {
	Options
	timing timing
}

// timing is only changed in tests.
type timing struct {
	// patience is how long an alert waits for what is being found out about it, and look how often
	// it is seen whether that is there.
	patience, look time.Duration
	// run is how long one run starts new requests, and request how long each can take. Both
	// together have to be shorter than lease.
	run, request, lease time.Duration
	// updates are the times from the moment an alert was sent until it is seen whether there is
	// more to say.
	updates []time.Duration
	// old is how long an alert can have fired before its service was set up to be sent.
	old time.Duration
	// giveUp is how long a request is tried again.
	giveUp time.Duration
	// gone is how long a service can be without settings until it counts as new.
	gone time.Duration
	// backoff is the first time between two attempts for an alert, and pause the one between two
	// for the service when it is away.
	backoff, pause time.Duration
}

const (
	maxBackoff = 10 * time.Minute
	maxPause   = 2 * time.Minute
	// limitedFor is how long nothing is sent when a service wants fewer requests without saying
	// for how long. PagerDuty asks for some minutes.
	limitedFor = 2 * time.Minute

	saveTime = 5 * time.Second
	maxError = 500
	keepDone = 30 * 24 * time.Hour
)

// New returns a queue.
func New(o Options) *Queue {
	return &Queue{Options: o, timing: timing{
		patience: 30 * time.Second, look: 3 * time.Second,
		run: 20 * time.Second, request: 15 * time.Second, lease: 2 * time.Minute,
		updates: []time.Duration{time.Minute, 3 * time.Minute, 12 * time.Minute},
		old:     5 * time.Minute, giveUp: 24 * time.Hour, gone: 10 * time.Minute, backoff: 10 * time.Second, pause: 5 * time.Second,
	}}
}

// Jobs returns one for each service that is set up, and the one that removes what is old. Each
// needs a Runner of its own.
func (q *Queue) Jobs() []jobs.Kind {
	kinds := []jobs.Kind{{Name: "clean-forwards", Every: q.timing.gone, Timeout: q.timing.lease, Run: q.clean}}
	for id, f := range integration.Each[integration.Forwarder](q.Integrations) {
		d := &destination{Queue: q, id: id, service: f, how: f.Rules()}
		kinds = append(kinds, jobs.Kind{
			Name: "forward-alerts-" + id, Every: time.Second, Poll: 2 * time.Second, Timeout: q.timing.lease, Run: d.run,
		})
	}
	return kinds
}

// clean also works when no service is set up any more.
func (q *Queue) clean(ctx context.Context, lease *jobs.Lease) error {
	here := []string{}
	for id := range integration.Each[integration.Forwarder](q.Integrations) {
		here = append(here, id)
	}
	return lease.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM forward_destinations WHERE integration <> ALL ($1) AND seen_at < now() - $2::interval", here, q.timing.gone); err != nil {
			return err
		}
		// An alert that fires keeps its rows, so that it isn't sent again. Those that a service can
		// still have as firing stay until somebody can tell it otherwise, if that is ever so.
		_, err := tx.Exec(ctx, `DELETE FROM alert_forwards f WHERE NOT EXISTS (SELECT FROM alerts WHERE id = f.alert_id AND ended_at IS NULL)
			AND (state IN ('filtered', 'skipped') OR state IN ('done', 'failed') AND finished_at < now() - $1::interval
				OR wanted_at < now() - 4 * $1::interval AND NOT EXISTS (SELECT FROM forward_destinations WHERE integration = f.integration))`, keepDone)
		return err
	})
}

// Status is how sending alerts to a service goes.
type Status struct {
	// Waiting is how many are to be sent, and Failed how many weren't accepted in the last day.
	Waiting, Failed int
	LastSentAt      *time.Time
	// LastError is the last problem, also if it is over.
	LastError                string
	LastErrorAt, PausedUntil *time.Time
}

// Statuses returns what is known about each service.
func Statuses(ctx context.Context, db *database.DB) (map[string]Status, error) {
	all := map[string]Status{}
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var id string
		var s Status
		err := rows.Scan(&id, &s.LastSentAt, &s.LastError, &s.LastErrorAt, &s.PausedUntil, &s.Waiting, &s.Failed)
		all[id] = s
		return err
	}, `SELECT d.integration, d.last_sent_at, d.last_error, d.last_error_at, CASE WHEN d.paused_until > now() THEN d.paused_until END,
			(SELECT count(*) FROM alert_forwards f WHERE integration = d.integration AND state = 'waiting' AND (resolving OR `+firesSQL+`)),
			(SELECT count(*) FROM alert_forwards WHERE integration = d.integration AND state = 'failed' AND finished_at > now() - interval '1 day')
		FROM forward_destinations d`)
	return all, err
}
