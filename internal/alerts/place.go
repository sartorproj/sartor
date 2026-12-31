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
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
)

// placeAtOnce is how many alerts are matched again in one transaction, for which
// deliveries wait.
const placeAtOnce = 100

// The key of an alert has two halves: its group, and what it is about. So the second one
// can change when that becomes known.
const halfKey = sha256.Size / 2

func placeKey(p place) string {
	cluster := int64(0)
	if p.cluster != nil {
		cluster = *p.cluster
	}
	hash := sha256.Sum256(fmt.Appendf(nil, "%d %q %q %q %q", cluster, p.workload.Namespace, p.workload.Group, p.workload.Kind, p.workload.Name))
	return string(hash[:halfKey])
}

// better tells whether p says more than what is known. It is never the other way around,
// so that nothing goes back and forth when an agent is away.
func (p place) better(noCluster, noWorkload bool) bool {
	return noWorkload && p.workload.Name != "" || noCluster && p.cluster != nil
}

// relocate writes down what alerts are about, now that it is known: the cluster was added
// since, or its agent sent the workloads. better has the signals by the id of their
// alert, which keeps its id and goes on. Only if its signals are about several workloads,
// or some are still about nothing known, others get alerts of their own.
//
// It returns the alerts of these signals. One that is nil has to be looked for.
func (u *update) relocate(ctx context.Context, better map[string][]placed) (map[string]*alert, error) {
	result := map[string]*alert{}
	if len(better) == 0 {
		return result, nil
	}
	ids := slices.Sorted(maps.Keys(better))
	groups := map[string]map[string][]placed{}
	var keys [][]byte
	stays := map[string]bool{}
	for _, id := range ids {
		groups[id] = map[string][]placed{}
		for _, s := range better[id] {
			key := u.alerts[id].key[:halfKey] + placeKey(s.place)
			groups[id][key] = append(groups[id][key], s)
			keys = append(keys, []byte(key))
		}
	}
	if err := u.loadKeys(ctx, keys); err != nil {
		return nil, err
	}
	rows, err := u.tx.Query(ctx, "SELECT alert_id, fingerprint FROM alert_signals WHERE alert_id = ANY($1) AND state = 'firing'", ids)
	if err != nil {
		return nil, err
	}
	var id, fingerprint string
	_, err = pgx.ForEachRow(rows, []any{&id, &fingerprint}, func() error {
		if !slices.ContainsFunc(better[id], func(s placed) bool { return s.Fingerprint == fingerprint }) {
			stays[id] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// The alert is about what most of its signals are about.
	order := map[string][]string{}
	var renamed []string
	for _, id := range ids {
		order[id] = slices.SortedFunc(maps.Keys(groups[id]), func(x, y string) int {
			if d := len(groups[id][y]) - len(groups[id][x]); d != 0 {
				return d
			}
			return bytes.Compare([]byte(x), []byte(y))
		})
		if !stays[id] {
			renamed = append(renamed, id)
		}
	}

	// First all that change, and then what goes to others: that depends on their keys. The
	// ids are random, so nothing may depend on their order.
	changes := &pgx.Batch{}
	for len(renamed) > 0 {
		// One may leave the key that another one needs.
		next := max(0, slices.IndexFunc(renamed, func(id string) bool {
			other := u.open[order[id][0]]
			return other == nil || other == u.alerts[id]
		}))
		id := renamed[next]
		renamed = slices.Delete(renamed, next, next+1)
		a, about := u.alerts[id], order[id][0]
		key := about
		if other := u.open[key]; other != nil && other != a {
			if a.ended != nil {
				for _, s := range better[id] {
					result[s.Fingerprint] = nil
				}
				order[id] = nil
				continue
			}
			// Both fire, so neither may end. This one only gets no more signals.
			own := sha256.Sum256([]byte(id))
			key = key[:halfKey] + string(own[:halfKey])
		}
		u.rename(a, key)
		p := groups[id][about][0].place
		changes.Queue(`UPDATE alerts SET group_key = $2, cluster_id = $3, namespace = $4, api_group = $5, kind = $6, name = $7, unmatched = $8 WHERE id = $1`,
			id, []byte(key), p.cluster, p.workload.Namespace, p.workload.Group, p.workload.Kind, p.workload.Name, p.unmatched)
		u.touched[id] = true
		for _, s := range groups[id][about] {
			result[s.Fingerprint] = a
		}
		order[id] = order[id][1:]
	}
	for _, id := range ids {
		a := u.alerts[id]
		for _, key := range order[id] {
			target, err := u.alertFor(ctx, key, groups[id][key][0], changes)
			if err != nil {
				return nil, err
			}
			if target == nil {
				target = a // There are too many alerts for another one.
			}
			for _, s := range groups[id][key] {
				result[s.Fingerprint] = target
				if target == a {
					continue
				}
				changes.Queue(`DELETE FROM alert_signals WHERE alert_id = $1 AND fingerprint = $2
					AND EXISTS (SELECT FROM alert_signals WHERE alert_id = $3 AND fingerprint = $2 AND state = 'firing')`, target.id, s.Fingerprint, id)
				changes.Queue("UPDATE alert_signals SET alert_id = $1 WHERE alert_id = $3 AND fingerprint = $2 AND state = 'firing'", target.id, s.Fingerprint, id)
				u.touched[target.id], u.touched[id] = true, true
			}
		}
	}
	return result, u.tx.SendBatch(ctx, changes).Close()
}

func (u *update) rename(a *alert, key string) {
	for _, list := range []map[string]*alert{u.open, u.recent} {
		if list[a.key] == a {
			delete(list, a.key)
		}
	}
	a.key = key
	if a.ended == nil {
		u.open[key] = a
	} else {
		u.recent[key] = a
	}
}

// PlaceJob matches the alerts that fire without a workload again, soon after there is
// something new to know. The service may not send them again for hours.
func (a *Alerts) PlaceJob() jobs.Kind {
	return jobs.Kind{Name: "alert-places", Every: time.Minute, Timeout: 5 * time.Minute, Run: func(ctx context.Context, lease *jobs.Lease) error {
		return a.placeAgain(ctx, lease.InTx)
	}}
}

type inTx func(context.Context, func(pgx.Tx) error) error

func (a *Alerts) placeAgain(ctx context.Context, do inTx) error {
	known, err := a.knowledge(ctx)
	if err != nil || known == a.placedWith {
		return err
	}
	for receiver := range a.doors {
		locator := a.locatorOf(receiver)
		if locator == nil {
			continue
		}
		m := a.matcherFor(receiver)
		for after := ""; ; {
			ids, signals, err := a.unplaced(ctx, receiver, after)
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			after = ids[len(ids)-1]
			// This takes a while, so it is done before others have to wait.
			for i, s := range signals {
				cluster, sure := clusterOf(locator, s.Labels)
				if !sure {
					continue
				}
				s.Cluster = cluster
				if signals[i].place, err = m.match(ctx, s.Signal); err != nil {
					return err
				}
			}
			err = do(ctx, func(tx pgx.Tx) error {
				u, err := a.begin(ctx, tx, receiver)
				if err != nil {
					return err
				}
				return u.placeAgain(ctx, ids, signals)
			})
			if err != nil {
				return err
			}
		}
	}
	a.placedWith = known
	return nil
}

// locatorOf returns nil for receivers that don't find the cluster in labels.
func (a *Alerts) locatorOf(receiver string) Locator {
	if door := a.doors[receiver]; door != nil {
		if l, ok := door.receiver.(Locator); ok {
			return l
		}
	}
	return nil
}

// places tells whether a label names the cluster.
func places(l Locator, name string) bool {
	const probe = "not a cluster"
	return l != nil && l.ClusterOf(map[string]string{name: probe}) == probe
}

// clusterOf returns the cluster by the labels that were kept. It isn't sure if some may
// have been left out and none of the others names it: the setting with the label can have
// been another one when the signal came.
func clusterOf(l Locator, labels map[string]string) (cluster string, sure bool) {
	sure = len(labels) < maxLabels
	for name := range labels {
		if sure {
			break
		}
		sure = places(l, name)
	}
	return l.ClusterOf(labels), sure
}

// knowledge changes when alerts can be matched that couldn't be before: with the
// clusters, what their agents sent, the workloads with a history in those without an
// agent, and the settings of this server.
func (a *Alerts) knowledge(ctx context.Context) (string, error) {
	hash := sha256.New()
	for _, receiver := range slices.Sorted(maps.Keys(a.doors)) {
		if p, ok := a.doors[receiver].receiver.(Placer); ok {
			cluster, _ := p.DefaultCluster()
			_, _ = fmt.Fprintf(hash, "%q %q\n", receiver, cluster)
		}
	}
	err := a.DB.Query(ctx, func(rows pgx.Rows) error {
		var id int64
		var sent *time.Time
		var workloads, last int64
		if err := rows.Scan(&id, &sent, &workloads, &last); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(hash, id, sent != nil, sent, workloads, last)
		return nil
	}, `SELECT c.id, a.snapshot_at, count(w.id), coalesce(max(w.id), 0)
		FROM clusters c LEFT JOIN agents a ON a.cluster_id = c.id LEFT JOIN workloads w ON w.cluster_id = c.id AND a.cluster_id IS NULL
		GROUP BY c.id, a.snapshot_at ORDER BY c.id`)
	return string(hash.Sum(nil)), err
}

// unplaced returns the next alerts that fire without a workload, and their signals.
func (a *Alerts) unplaced(ctx context.Context, receiver, after string) (ids []string, signals []placed, err error) {
	err = a.DB.Query(ctx, func(rows pgx.Rows) error {
		var id string
		s := placed{Signal: integration.Signal{Type: integration.AlertSignal, State: integration.Firing}}
		if err := rows.Scan(&id, &s.Fingerprint, &s.Labels, &s.Severity, &s.Title, &s.StartsAt); err != nil {
			return err
		}
		if len(ids) == 0 || ids[len(ids)-1] != id {
			ids = append(ids, id)
		}
		signals = append(signals, s)
		return nil
	}, `SELECT a.id, s.fingerprint, s.labels, s.severity, s.title, s.starts_at FROM (
			SELECT id FROM alerts WHERE receiver = $1 AND ended_at IS NULL AND name = '' AND id > $2 AND unmatched NOT IN ($3, $4)
			ORDER BY id LIMIT $5
		) a JOIN alert_signals s ON s.alert_id = a.id AND s.state = 'firing' ORDER BY a.id, s.fingerprint`,
		receiver, after, unmatchedRestricted, unmatchedWatchdog, placeAtOnce)
	return ids, signals, err
}

// placeAgain changes what can be said about these alerts. The signals were read before,
// so what arrived in between isn't touched.
func (u *update) placeAgain(ctx context.Context, ids []string, signals []placed) error {
	places := map[string]placed{}
	for _, s := range signals {
		places[s.Fingerprint] = s
	}
	rows, err := u.tx.Query(ctx, `SELECT a.id, a.group_key, a.cluster_id IS NULL, a.unmatched, s.fingerprint
		FROM alerts a JOIN alert_signals s ON s.alert_id = a.id AND s.state = 'firing'
		WHERE a.id = ANY($1) AND a.ended_at IS NULL AND a.name = '' ORDER BY a.id, s.fingerprint`, ids)
	if err != nil {
		return err
	}
	better, reasons := map[string][]placed{}, map[string]string{}
	var id, unmatched, fingerprint string
	var key []byte
	var noCluster bool
	_, err = pgx.ForEachRow(rows, []any{&id, &key, &noCluster, &unmatched, &fingerprint}, func() error {
		u.known(id, string(key), nil)
		s, ok := places[fingerprint]
		switch {
		case !ok:
		case s.better(noCluster, true):
			better[id] = append(better[id], s)
		case noCluster == (s.cluster == nil) && s.unmatched != "" && reasons[id] == "":
			reasons[id] = s.unmatched
		}
		return nil
	})
	if err != nil {
		return err
	}
	if _, err := u.relocate(ctx, better); err != nil {
		return err
	}
	// These still are about something that isn't known, but maybe for another reason.
	for id, reason := range reasons {
		if _, err := u.tx.Exec(ctx, "UPDATE alerts SET unmatched = $2 WHERE id = $1 AND unmatched <> $2", id, reason); err != nil {
			return err
		}
	}
	return u.finish(ctx)
}
