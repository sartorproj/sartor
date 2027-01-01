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

	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// placeAtOnce is how many alerts are matched again in one transaction, for which
// deliveries wait.
const placeAtOnce = 100

// The key of an alert has two halves: its group, and what it is about. So the second one
// can change when that becomes known.
const halfKey = sha256.Size / 2

// clusterID returns 0 if the cluster isn't known.
func (p place) clusterID() int64 {
	if p.cluster == nil {
		return 0
	}
	return *p.cluster
}

func placeKey(p place) string {
	hash := sha256.Sum256(fmt.Appendf(nil, "%d %q %q %q %q", p.clusterID(), p.workload.Namespace, p.workload.Group, p.workload.Kind, p.workload.Name))
	return string(hash[:halfKey])
}

// about is what an alert is about: its cluster, or 0, and its workload.
type about struct {
	cluster  int64
	workload targetkind.Ref
}

// better tells whether an alert should be about what this signal of it is about. It never
// is because less is known, so that nothing goes back and forth when an agent is away. While
// the signal fires, it can also turn out to be about something else: settings are
// corrected, and some services change the labels of an alert. If it names a cluster that
// isn't known, it isn't about the one of its alert either.
func (p placed) better(than about, fires bool) bool {
	known := p.workload.Name != ""
	if p.cluster != nil && than.cluster == 0 || known && than.workload.Name == "" && p.cluster != nil && *p.cluster == than.cluster {
		return true
	}
	if !fires {
		return false
	}
	if p.cluster == nil {
		return than.cluster != 0 && p.Cluster != ""
	}
	namespace := subjectOf(p.Labels).namespace
	return *p.cluster != than.cluster || than.workload.Name != "" &&
		(known && p.workload != than.workload || !known && namespace != "" && namespace != than.workload.Namespace)
}

// silent tells whether a signal doesn't say any more that it is about the same as its alert,
// or about something else. It stays there, but its text can be about anything now, and who
// may see the alert may not see that.
func (p placed) silent(is about) bool {
	return !p.Restricted && is.cluster != 0 && (p.Cluster == "" || is.workload.Name != "" && subjectOf(p.Labels).namespace == "")
}

// relocate writes down what alerts are about, now that it is known: the cluster was added
// since, its agent sent the workloads, or it was another one. better has the signals by the
// id of their alert, which keeps its id and goes on. Only if its signals are about several
// workloads, or some are still about nothing known, others get alerts of their own.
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
	if err := u.countOpen(ctx); err != nil {
		return nil, err
	}
	stays, err := u.staying(ctx, ids, better)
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
	var others []string // those about another workload now, with logs, evidence and a fix of the one before
	var split []string  // the ids in the order in which they get other alerts
	room := maxOpen - u.opened
	lookFor := func(id string) {
		for _, s := range better[id] {
			result[s.Fingerprint] = nil
		}
		order[id] = nil
	}
	for len(renamed) > 0 {
		// One may leave the key that another one needs.
		next := max(0, slices.IndexFunc(renamed, func(id string) bool {
			other := u.open[order[id][0]]
			return other == nil || other == u.alerts[id]
		}))
		id := renamed[next]
		renamed = slices.Delete(renamed, next, next+1)
		a, first := u.alerts[id], order[id][0]
		key := first
		if other := u.open[key]; other != nil && other != a {
			if a.ended != nil {
				lookFor(id)
				continue
			}
			// Both fire, so neither may end. This one only gets no more signals.
			own := sha256.Sum256([]byte(id))
			key = key[:halfKey] + string(own[:halfKey])
		}
		// Without room for what is about something else, or for this one to fire again, it
		// can't say what it is about: that would be wrong for a part of it.
		needs := u.needs(a, order[id][1:])
		if needs > room {
			if a.ended != nil {
				lookFor(id)
			}
			continue
		}
		room -= needs
		split = append(split, id)
		u.rename(a, key)
		p := groups[id][first][0].place
		if was := u.about[id].cluster; a.ended == nil && p.clusterID() != was {
			u.moved[id] = true
			if was != 0 {
				if err := u.left(ctx, id); err != nil {
					return nil, err
				}
			}
		}
		changes.Queue(`UPDATE alerts SET group_key = $2, cluster_id = $3, namespace = $4, api_group = $5, kind = $6, name = $7, unmatched = $8 WHERE id = $1`,
			id, []byte(key), p.cluster, p.workload.Namespace, p.workload.Group, p.workload.Kind, p.workload.Name, p.unmatched)
		if (about{p.clusterID(), p.workload}) != u.about[id] {
			others = append(others, id)
		}
		u.touched[id] = true
		for _, s := range groups[id][first] {
			result[s.Fingerprint] = a
		}
		order[id] = order[id][1:]
	}
	for _, id := range ids {
		if !slices.Contains(split, id) {
			split = append(split, id)
		}
	}
	forgetEvidence(changes, others)
	// What is in Git or waits for an approval belongs to the workload from before, and stays.
	changes.Queue("DELETE FROM alert_fixes WHERE alert_id = ANY($1)", others)
	if err := u.divide(ctx, split, order, groups, result, changes); err != nil {
		return nil, err
	}
	if err := u.forgetFixJobs(ctx, others); err != nil {
		return nil, err
	}
	all := &pgx.Batch{}
	alertlogs.Forget(all, others, func() { all.QueuedQueries = append(all.QueuedQueries, changes.QueuedQueries...) })
	return result, u.tx.SendBatch(ctx, all).Close()
}

// FixJob is the kind of the jobs that work out the fixes of alerts, one for each.
const FixJob = "propose-fix"

// forgetFixJobs stops working out fixes for alerts that are about something else from now on. It has
// to come before the change of the alerts: those who save what became of a fix lock its job and then
// the fix, and nobody locks one of these jobs after an alert. The jobs are locked by their keys, as
// by those who add them.
func (u *update) forgetFixJobs(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := u.tx.Exec(ctx, `WITH j AS (SELECT id FROM jobs WHERE kind = $1 AND key = ANY($2) ORDER BY key COLLATE "C" FOR UPDATE)
		DELETE FROM jobs WHERE id IN (SELECT id FROM j)`, FixJob, ids)
	return err
}

// EvidenceJob is the kind of the jobs that collect evidence for alerts, by the id of the alert.
const EvidenceJob = "collect-evidence"

// forgetEvidence removes what was found out about alerts that are about something else from
// now on. It is for those who may see what they were about before. It has to come after the
// change of the alerts, which those who save evidence or write messages wait for. The router
// looks at them next, also if they are about the same as before by then.
//
// The router and those who save also lock the alert, its watch and its job in this order.
// Another one would be a deadlock.
func forgetEvidence(changes *pgx.Batch, ids []string) {
	if len(ids) == 0 {
		return
	}
	changes.Queue(`WITH w AS (SELECT alert_id FROM alert_watches WHERE alert_id = ANY($1) ORDER BY alert_id FOR UPDATE)
		UPDATE alert_watches SET place = '', due_at = now() FROM w WHERE alert_watches.alert_id = w.alert_id`, ids)
	changes.Queue("DELETE FROM alert_evidence WHERE alert_id = ANY($1)", ids)
	changes.Queue("DELETE FROM jobs WHERE kind = $1 AND key = ANY($2)", EvidenceJob, ids)
}

// staying returns the alerts with signals that fire and that nothing better is known of.
func (u *update) staying(ctx context.Context, ids []string, better map[string][]placed) (map[string]bool, error) {
	rows, err := u.tx.Query(ctx, "SELECT alert_id, fingerprint FROM alert_signals WHERE alert_id = ANY($1) AND state = 'firing'", ids)
	if err != nil {
		return nil, err
	}
	stays := map[string]bool{}
	var id, fingerprint string
	_, err = pgx.ForEachRow(rows, []any{&id, &fingerprint}, func() error {
		if !slices.ContainsFunc(better[id], func(s placed) bool { return s.Fingerprint == fingerprint }) {
			stays[id] = true
		}
		return nil
	})
	return stays, err
}

// divide moves the signals that are about something else than their alert to others.
func (u *update) divide(ctx context.Context, ids []string, order map[string][]string, groups map[string]map[string][]placed, result map[string]*alert, changes *pgx.Batch) error {
	for _, id := range ids {
		a := u.alerts[id]
		for _, key := range order[id] {
			target, err := u.alertFor(ctx, key, groups[id][key][0], changes)
			if err != nil {
				return err
			}
			// There can be too many alerts for another one. Then a signal only stays in this one
			// if that doesn't say what it is about.
			if is := u.about[id]; target == nil && is.workload.Name == "" && (is.cluster == 0 || is.cluster == groups[id][key][0].clusterID()) {
				target = a
			}
			for _, s := range groups[id][key] {
				result[s.Fingerprint] = target
				if target == nil || target == a {
					continue
				}
				changes.Queue(`DELETE FROM alert_signals WHERE alert_id = $1 AND fingerprint = $2
					AND EXISTS (SELECT FROM alert_signals WHERE alert_id = $3 AND fingerprint = $2 AND state = 'firing')`, target.id, s.Fingerprint, id)
				changes.Queue("UPDATE alert_signals SET alert_id = $1 WHERE alert_id = $3 AND fingerprint = $2 AND state = 'firing'", target.id, s.Fingerprint, id)
				u.touched[target.id], u.touched[id] = true, true
			}
		}
	}
	return nil
}

// needs is how many more alerts fire when this one does and others have the rest.
func (u *update) needs(a *alert, others []string) (n int) {
	if a.ended != nil {
		n++
	}
	for _, key := range others {
		if u.open[key] == nil {
			n++
		}
	}
	return n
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
// something new to know, and all of them once after the start, when the settings can be
// other ones. The service may not send them again for hours.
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
			ids, signals, err := a.unplaced(ctx, receiver, after, a.placedWith == "")
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			after = ids[len(ids)-1]
			// This takes a while, so it is done before others have to wait.
			for i := range signals {
				s := &signals[i]
				cluster, sure := clusterOf(locator, s.Labels)
				if !sure {
					continue
				}
				s.Cluster = cluster
				if s.place, err = m.match(ctx, s.Signal); err != nil {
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

// unplaced returns the next alerts that fire without a workload, or all that fire, and their
// signals.
func (a *Alerts) unplaced(ctx context.Context, receiver, after string, all bool) (ids []string, signals []placed, err error) {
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
			SELECT id FROM alerts WHERE receiver = $1 AND ended_at IS NULL AND ($6 OR name = '') AND id > $2 AND unmatched NOT IN ($3, $4)
			ORDER BY id LIMIT $5
		) a JOIN alert_signals s ON s.alert_id = a.id AND s.state = 'firing' ORDER BY a.id, s.fingerprint`,
		receiver, after, unmatchedRestricted, unmatchedWatchdog, placeAtOnce, all)
	return ids, signals, err
}

// placeAgain changes what can be said about these alerts. The signals were read before,
// so what arrived in between isn't touched.
func (u *update) placeAgain(ctx context.Context, ids []string, signals []placed) error {
	places := map[string]placed{}
	for _, s := range signals {
		places[s.Fingerprint] = s
	}
	rows, err := u.tx.Query(ctx, `SELECT a.id, a.group_key, coalesce(a.cluster_id, 0), a.namespace, a.api_group, a.kind, a.name, a.unmatched, s.fingerprint
		FROM alerts a JOIN alert_signals s ON s.alert_id = a.id AND s.state = 'firing'
		WHERE a.id = ANY($1) AND a.ended_at IS NULL ORDER BY a.id, s.fingerprint`, ids)
	if err != nil {
		return err
	}
	better, reasons := map[string][]placed{}, map[string]string{}
	var id, unmatched, fingerprint string
	var key []byte
	var is about
	_, err = pgx.ForEachRow(rows, []any{&id, &key, &is.cluster, &is.workload.Namespace, &is.workload.Group, &is.workload.Kind, &is.workload.Name, &unmatched, &fingerprint}, func() error {
		u.known(id, string(key), nil)
		u.about[id] = is
		s, ok := places[fingerprint]
		switch {
		case !ok:
		case s.better(is, true):
			better[id] = append(better[id], s)
		case is.workload.Name == "" && (is.cluster == 0) == (s.cluster == nil) && s.unmatched != "" && reasons[id] == "":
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
