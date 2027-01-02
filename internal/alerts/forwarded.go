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

package alerts

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/integration"
)

// own tells whether a signal is an alert that a Sartor sent to the service, so that it isn't news.
// It would be there twice, and could go around in circles.
func own(s integration.Signal) bool {
	return s.Type == integration.AlertSignal && integration.WasForwarded(s.Key)
}

func withoutOwn(signals []integration.Signal) []integration.Signal {
	return slices.DeleteFunc(slices.Clone(signals), own)
}

const endedPrivatePrefix = "private-end/"

func endedPrivateID(fingerprint string) string {
	hash := sha256.Sum256([]byte(fingerprint))
	return endedPrivatePrefix + hex.EncodeToString(hash[:])
}

// withoutHidden leaves out alerts that the service doesn't show to everybody. They can be from
// Sartor, and nobody can tell. So while alerts are sent there, no new ones of that kind are taken.
// Once that is turned off, only the ends of unknown ones are left out, because some of those that
// were sent can still be open there. A dropped end is remembered in alert_deliveries by a hash of
// its fingerprint so that a begin arriving out of order cannot open an alert that fires forever.
// Times can't tell such a begin from a new one, because incident.io only says when it sent this
// attempt. It sends a begin only for a new alert, which has another id, so that none is lost.
// It is part of the update, so that one that another server just saved is known.
func (u *update) withoutHidden(ctx context.Context, list []placed) ([]placed, error) {
	var out []placed
	for _, s := range list {
		if s.Type == integration.AlertSignal && s.Restricted {
			endID := endedPrivateID(s.Fingerprint)
			foreign := false
			if err := u.tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM alert_signals s JOIN alerts a ON a.id = s.alert_id
					WHERE a.receiver = $1 AND s.fingerprint = $2)
				OR NOT $3
					AND NOT ($4 AND EXISTS (SELECT FROM alert_forwards WHERE receiver = $1))
					AND NOT EXISTS (SELECT FROM alert_deliveries WHERE receiver = $1 AND delivery_id = $5)`,
				u.receiver, s.Fingerprint, len(u.sendersTo(u.receiver)) > 0, s.State != integration.Firing, endID).Scan(&foreign); err != nil {
				return nil, err
			}
			if !foreign {
				if s.State != integration.Firing {
					if _, err := u.tx.Exec(ctx, `INSERT INTO alert_deliveries (receiver, delivery_id, received_at) VALUES ($1, $2, $3)
						ON CONFLICT (receiver, delivery_id) DO UPDATE SET received_at = $3`, u.receiver, endID, u.now); err != nil {
						return nil, err
					}
				}
				continue
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// sendersTo returns what sends alerts to the service that a receiver gets its own from.
func (a *Alerts) sendersTo(receiver string) (ids []string) {
	for id, f := range integration.Each[integration.Forwarder](a.Integrations) {
		if f.Rules().Receiver == receiver {
			ids = append(ids, id)
		}
	}
	return ids
}

// link notes which alert an incident was opened for, if Sartor sent that alert to the service.
func (u *update) link(ctx context.Context, s integration.Signal) error {
	if s.Type != integration.IncidentSignal || s.Restricted {
		return nil
	}
	id := integration.ForwardedID(s.Key)
	for _, r := range s.Alerts {
		id = cmp.Or(id, integration.ForwardedID(r.Key))
	}
	if id == "" {
		return nil
	}
	_, err := u.tx.Exec(ctx, `UPDATE incidents i SET alert_id = a.id FROM alerts a
		WHERE i.receiver = $1 AND i.external_id = $2 AND NOT i.restricted AND a.id = $3 AND i.alert_id IS DISTINCT FROM a.id`, u.receiver, s.Fingerprint, id)
	return err
}

const (
	// youngFor is how long after its begin an incident is asked for its alerts again and again,
	// because the service can add them a while after it opened it.
	youngFor = 5 * time.Minute
	// tracePause is how long nobody asks after the service had no answer. A link is worth less than
	// everything else that the service is asked for.
	tracePause = 2 * time.Minute
	traceBatch = 20

	// unlinked are the incidents that can be about an alert that Sartor sent. Those from before it
	// sent any can't. The clock of the service can be a little behind.
	unlinked = `incidents WHERE receiver = $1 AND NOT restricted AND alert_id IS NULL
		AND started_at > (SELECT min(since) FROM forward_destinations WHERE integration = ANY($3)) - interval '5 minutes'
		AND (alerts_asked_at IS NULL OR alerts_asked_at < started_at + $2::interval)`
)

// tracer returns what can say which alerts an incident has, or nil if there is no need for that.
func (q *asker) tracer() integration.Tracer {
	t, ok := q.service.(integration.Tracer)
	if !ok || len(q.alerts.sendersTo(q.receiver)) == 0 {
		return nil
	}
	return t
}

// addUnlinked remembers to ask which alerts some incidents have, and first those that just began. It
// takes the others by chance, so that one without an answer doesn't keep them from it. q can be nil.
func (q *asker) addUnlinked(ctx context.Context) {
	if q == nil || q.tracer() == nil {
		return
	}
	err := q.alerts.DB.Query(ctx, func(rows pgx.Rows) error {
		n := question{kind: integration.IncidentSignal, alerts: true}
		err := rows.Scan(&n.fingerprint)
		if err == nil {
			q.add(n)
		}
		return err
	}, "SELECT external_id FROM "+unlinked+" ORDER BY started_at > now() - $2::interval DESC, random() LIMIT $4", q.receiver, youngFor, q.alerts.sendersTo(q.receiver), traceBatch)
	if err != nil && ctx.Err() == nil {
		q.log(err)
	}
}

// trace finds out which alert an incident was opened for. It is only for a link, so it tries once:
// addUnlinked finds the incident again.
func (q *asker) trace(ctx context.Context, incident string) {
	t := q.tracer()
	if t == nil || q.held() > 0 || time.Now().Before(q.untraced) {
		return
	}
	asking, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	err := q.traceOnce(asking, t, incident)
	if err == nil || ctx.Err() != nil {
		return
	}
	pause := tracePause
	var limited *integration.RateLimited
	if errors.As(err, &limited) {
		// Everything else has its turn before the next one of these.
		held := min(max(limited.After, q.backoff), maxAskWait)
		q.hold(held)
		pause += held
	}
	q.untraced = time.Now().Add(pause)
	q.log(fmt.Errorf("unable to find the alerts of an incident: %w", err))
}

func (q *asker) traceOnce(ctx context.Context, t integration.Tracer, incident string) error {
	wanted := false
	err := q.alerts.DB.Query(ctx, func(pgx.Rows) error { wanted = true; return nil }, "SELECT FROM "+unlinked+" AND external_id = $4", q.receiver, youngFor, q.alerts.sendersTo(q.receiver), incident)
	if err != nil || !wanted {
		return err
	}
	key, err := t.SentTo(ctx, incident)
	// Only an incident that the service says is gone is a final answer.
	if err != nil && !errors.Is(err, integration.ErrGone) {
		return err
	}
	return q.alerts.DB.InTx(ctx, func(tx pgx.Tx) error {
		u, err := q.alerts.begin(ctx, tx, q.receiver)
		if err != nil {
			return err
		}
		if err := u.link(ctx, integration.Signal{Type: integration.IncidentSignal, Fingerprint: incident, Key: key}); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE incidents SET alerts_asked_at = now() WHERE receiver = $1 AND external_id = $2", q.receiver, incident)
		return err
	})
}
