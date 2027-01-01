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

package troubleshoot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/singleflight"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/kargo/promotions"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/visible"
	"github.com/sartorproj/sartor/internal/workload"
)

const (
	evidenceKind = alerts.EvidenceJob

	workers     = 20
	perCluster  = 2
	collectTime = 60 * time.Second

	// before is how far back changes count, and after how much later: warnings and the
	// end of a rollout follow.
	before = 2 * time.Hour
	after  = 15 * time.Minute
	// around is how much of the usage is shown on both sides of the start.
	around = time.Hour
	// maxAge is how long ago an alert can have begun for its usage to be asked for.
	maxAge = 7 * 24 * time.Hour
	// countedAfter is how long after a restart the metrics have surely counted it.
	countedAfter = 6 * time.Minute
	// deployed is how far back changes of Sartor count. Their effect can come late.
	deployed = 24 * time.Hour

	// readChanges is how many changes are read, and readAtMost how much of what is rarer.
	readChanges      = 1000
	readAtMost       = 100
	maxChanges       = 50
	maxSartorChanges = 5
	maxPromotions    = 10
	step             = time.Minute
)

// Pool returns the jobs that collect evidence, one for each alert.
func (t *Troubleshooter) Pool() jobs.Pool {
	return jobs.Pool{
		Kind:    jobs.Kind{Name: evidenceKind, Every: 30 * time.Second, Timeout: collectTime, Run: t.collect},
		Workers: workers, PerCluster: perCluster, Clusters: t.reachable,
	}
}

// reachable returns the clusters with waiting jobs whose alerts this server can look into.
// Only the one that an agent is connected to can ask it for metrics.
func (t *Troubleshooter) reachable(ctx context.Context) ([]int64, error) {
	var ids []int64
	err := t.DB.Query(ctx, func(rows pgx.Rows) error {
		var id int64
		err := rows.Scan(&id)
		ids = append(ids, id)
		return err
	}, "SELECT DISTINCT cluster_id FROM jobs WHERE kind = $1 AND run_at <= now() AND cluster_id IS NOT NULL", evidenceKind)
	if err != nil || len(ids) == 0 || t.Clusters == nil || t.Connected == nil {
		return ids, err
	}
	places, err := t.Clusters.Places(ctx)
	if err != nil {
		return nil, err
	}
	here := t.Connected()
	for _, p := range places {
		if p.Connected && p.CanQuery && p.Source != clusters.MetricsCentral && !slices.Contains(here, p.Name) {
			ids = slices.DeleteFunc(ids, func(id int64) bool { return id == p.ID })
		}
	}
	return ids, nil
}

// collect looks into one alert. Each part is saved as soon as it is there, whatever
// happens to the others.
func (t *Troubleshooter) collect(ctx context.Context, lease *jobs.Lease) error {
	var a *subject
	var first time.Time
	err := t.DB.InTx(ctx, func(tx pgx.Tx) (err error) {
		if a, err = subjectOf(ctx, tx, lease.Key); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "SELECT wait_until FROM alert_watches WHERE alert_id = $1", a.id).Scan(&first)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_, err := t.DB.Exec(ctx, "DELETE FROM jobs WHERE kind = $1 AND key = $2", evidenceKind, lease.Key)
		return err
	}
	if err != nil {
		return err
	}
	if a.name == "" {
		return nil // The router removes the job.
	}
	first = first.Add(-t.timing.patience)

	e := &Evidence{}
	kinds := e.parts()
	ways := map[string]func(context.Context, *subject, *Evidence) error{
		kindChanges: t.changes, kindUsage: t.usage, kindSizing: t.sizing, kindSartor: t.sartorChanges, kindPromotions: t.promotions,
	}
	results := make(chan error, len(ways))
	for kind, way := range ways {
		go func() {
			results <- t.one(ctx, a, kind, kinds[kind], func(ctx context.Context) error { return way(ctx, a, e) })
		}()
	}
	for range ways {
		err = errors.Join(err, <-results)
	}
	if err != nil {
		return err
	}
	// Now the message is due.
	if _, err := t.DB.Exec(ctx, "UPDATE alert_watches SET due_at = now() WHERE alert_id = $1", a.id); err != nil {
		return err
	}
	next, more := t.next(a.now, first, a.started)
	if more {
		lease.RunAgainIn(next)
		return nil
	}
	_, err = t.DB.Exec(ctx, "DELETE FROM jobs WHERE kind = $1 AND key = $2 AND version = $3", evidenceKind, a.id, a.version())
	return err
}

// next returns when to collect again: some minutes after the first time, and once the
// hour after the start is over.
func (t *Troubleshooter) next(now, first, started time.Time) (time.Duration, bool) {
	at := make([]time.Time, 0, len(t.timing.again)+1)
	for _, d := range t.timing.again {
		at = append(at, first.Add(d))
	}
	at = append(at, started.Add(around+2*time.Minute))
	slices.SortFunc(at, time.Time.Compare)
	for _, x := range at {
		if d := x.Sub(now); d > 0 {
			return d, true
		}
	}
	return 0, false
}

// nulRE finds an escaped NUL, but not a backslash before u0000, which is escaped itself.
var nulRE = regexp.MustCompile(`(\\\\)|\\u0000`)

// withoutNUL leaves out of JSON what PostgreSQL can't store.
func withoutNUL(data []byte) string { return string(nulRE.ReplaceAll(data, []byte("$1"))) }

// one collects and saves one kind. It only fails when the database does.
func (t *Troubleshooter) one(ctx context.Context, a *subject, kind string, to kept, way func(context.Context) error) error {
	err := func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v", p)
			}
		}()
		ctx, cancel := context.WithTimeout(ctx, t.timing.query)
		defer cancel()
		return way(ctx)
	}()
	p := to.part()
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, database.ErrUnavailable) {
			return cmp.Or(ctx.Err(), err)
		}
		t.Log.Error(err, "Could not collect evidence", "alert", a.id, "kind", kind)
		p.Status, p.Message = Unavailable, "Sartor couldn't read it"
	}
	p.Message = strings.ToValidUTF8(strings.ReplaceAll(redact.Text(p.Message), "\x00", ""), "")
	data, err := json.Marshal(to)
	if err != nil {
		return err
	}
	return t.DB.InTx(ctx, func(tx pgx.Tx) error {
		// What is about an earlier workload or start is of no use any more, and maybe not for
		// those who see the alert now.
		if is, err := placeOf(ctx, tx, a.id, "FOR SHARE"); err != nil || is != a.version() {
			return err
		}
		var same bool
		err := tx.QueryRow(ctx, "SELECT generation = $2 AND place = $3 FROM alert_watches WHERE alert_id = $1 FOR UPDATE", a.id, a.generation, a.place).Scan(&same)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !same {
			return nil
		}
		if err != nil {
			return err
		}
		// A source that is away now doesn't take back what it said before.
		_, err = tx.Exec(ctx, `INSERT INTO alert_evidence AS e (alert_id, kind, generation, status, message, data) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (alert_id, kind) DO UPDATE SET generation = $3, status = $4, message = $5, data = $6, collected_at = now()
			WHERE e.generation <> $3 OR $4 <> $7 OR e.status NOT IN ($8, $9)`,
			a.id, kind, a.generation, string(p.Status), p.Message, withoutNUL(data), string(Unavailable), string(Ready), string(Partial))
		return err
	})
}

// changes are those of the workload, and of ConfigMaps that it uses together with others.
func (t *Troubleshooter) changes(ctx context.Context, a *subject, e *Evidence) error {
	c := &e.Changes
	since, until := a.started.Add(-before), a.started.Add(after)
	if a.now.Before(until) {
		until = a.now
	}
	q := clusterchanges.Query{
		Scope: visible.Exactly([]string{a.cluster}), Clusters: []string{a.cluster}, Namespace: a.namespace, Kind: a.kind, Name: a.name, Group: &a.group,
		Since: since, Before: until, Limit: readChanges + 1,
	}
	list, err := clusterchanges.List(ctx, t.DB, q)
	if err != nil {
		return err
	}
	var left []string
	if len(list) > readChanges {
		list = list[:readChanges]
		left = append(left, fmt.Sprintf("There are more than %d changes, and only the last ones were looked at", readChanges))
	}
	q.Kind, q.Name, q.Group = "", "", nil
	if c.Gaps, err = clusterchanges.Gaps(ctx, t.DB, q, "", a.now); err != nil {
		return err
	}
	q.Types = []clusterchanges.Kind{clusterchanges.Config}
	shared, err := clusterchanges.List(ctx, t.DB, q)
	if err != nil {
		return err
	}
	if len(shared) > readChanges {
		shared = shared[:readChanges]
		left = append(left, fmt.Sprintf("More than %d ConfigMaps in the namespace changed, and only the last ones were looked at", readChanges))
	}
	unsure := 0
	for i := range shared {
		if shared[i].Workload.Kind != "" {
			continue
		}
		switch used, others := usedBy(shared[i].Message, a.kind+" "+a.name); {
		case used:
			list = append(list, shared[i])
		case others:
			unsure++
		}
	}
	if unsure > 0 {
		left = append(left, plural(unsure, "change")+" of ConfigMaps that many workloads use, so it isn't known whether this one does")
	}
	slices.SortStableFunc(list, func(x, y clusterchanges.Change) int {
		return cmp.Compare(x.At.Sub(a.started).Abs(), y.At.Sub(a.started).Abs())
	})
	c.Items = important(list, maxChanges)
	c.Status, c.Message = covered(c.Gaps, len(c.Items) > 0)
	if more := len(list) - len(c.Items); more > 0 {
		left = append(left, "Left out: "+plural(more, "change")+" that matter less or are further from the "+a.edge())
	}
	if c.Message != "" {
		left = append([]string{c.Message}, left...)
	}
	if c.Message = strings.Join(left, ". "); c.Status == Ready && c.Message != "" {
		c.Status = Partial
	}
	return nil
}

// important returns at most limit changes. Many warnings don't push out what changed, or
// when pods began to fail.
func important(list []clusterchanges.Change, limit int) []clusterchanges.Change {
	extra := len(list) - limit
	first := -1
	for i, c := range list {
		if c.Kind == clusterchanges.KubernetesEvent && failures[c.Reason] != "" && (first < 0 || c.At.Before(list[first].At)) {
			first = i
		}
	}
	for i := len(list) - 1; i >= 0 && extra > 0; i-- {
		if list[i].Kind == clusterchanges.KubernetesEvent && i != first {
			list, extra = slices.Delete(slices.Clone(list), i, i+1), extra-1
		}
	}
	return list[:min(len(list), limit)]
}

// usedBy reads the message of a changed ConfigMap, "Used by Deployment a, Deployment b and
// 2 others", and tells whether there are such others.
func usedBy(message, name string) (used, others bool) {
	names, ok := strings.CutPrefix(message, "Used by ")
	names, _, others = strings.Cut(names, " and ")
	return ok && slices.Contains(strings.Split(names, ", "), name), ok && others
}

// covered says how much of the time was recorded.
func covered(gaps []clusterchanges.Gap, some bool) (Status, string) {
	if len(gaps) == 0 {
		return Ready, ""
	}
	// Not all of them have room. Those that go on matter most.
	gaps = slices.Clone(gaps)
	slices.SortStableFunc(gaps, func(a, b clusterchanges.Gap) int {
		switch {
		case (a.To == nil) == (b.To == nil):
			return 0
		case a.To == nil:
			return -1
		}
		return 1
	})
	texts := make([]string, 0, len(gaps))
	for _, g := range gaps {
		// Nothing at all was recorded.
		if g.From == nil && g.To == nil && len(g.Kinds) == 0 && !some {
			switch g.Reason {
			case clusterchanges.Off, clusterchanges.NoAgent:
				return Off, gapText(g)
			case clusterchanges.AgentTooOld:
				return AgentTooOld, gapText(g)
			case "forbidden":
				return NotAllowed, gapText(g)
			}
			return NotRecorded, gapText(g)
		}
		if text := gapText(g); !slices.Contains(texts, text) {
			texts = append(texts, text)
		}
	}
	const shown = 3
	if more := len(texts) - shown; more > 0 {
		texts = append(texts[:shown], plural(more, "more gap"))
	}
	return Partial, strings.Join(texts, ". ")
}

var gapReasons = map[clusterchanges.Reason]string{
	clusterchanges.Off:         "recording is off in the agent",
	clusterchanges.NoAgent:     "the cluster has no agent",
	clusterchanges.AgentTooOld: "the agent of the cluster is too old to record changes",
	clusterchanges.AgentAway:   "the agent of the cluster wasn't connected",
	clusterchanges.BufferFull:  "the agent couldn't keep all of them while it was away",
	clusterchanges.Expired:     "they were deleted, because they were too old or too many",
	"forbidden":                "the agent lacks the permission",
	"watchFailed":              "the agent got none from Kubernetes",
	"refused":                  "the database couldn't store them",
}

var kindNames = map[clusterchanges.Kind]string{
	clusterchanges.Rollout: "rollouts", clusterchanges.Spec: "settings", clusterchanges.Config: "ConfigMaps",
	clusterchanges.KubernetesEvent: "warnings of Kubernetes", clusterchanges.OOMPatch: "raised memory limits", clusterchanges.Node: "nodes",
}

func gapText(g clusterchanges.Gap) string {
	what := "Changes"
	if len(g.Kinds) > 0 {
		names := make([]string, 0, len(g.Kinds))
		for _, k := range g.Kinds {
			names = append(names, cmp.Or(kindNames[k], string(k)))
		}
		what = "Changes of " + strings.Join(names, ", ")
	}
	const clock = "15:04"
	var when string
	switch {
	case g.From != nil && g.To != nil:
		when = " from " + g.From.UTC().Format(clock) + " to " + g.To.UTC().Format(clock) + " UTC"
	case g.From != nil:
		when = " since " + g.From.UTC().Format(clock) + " UTC"
	case g.To != nil:
		when = " until " + g.To.UTC().Format(clock) + " UTC"
	}
	reason := gapReasons[g.Reason]
	if g.Reason == clusterchanges.Off && g.To != nil {
		reason = "recording was off in the agent"
	}
	return what + when + " can be missing: " + cmp.Or(reason, "the agent didn't record them")
}

// listed are the Tailorings of all clusters. Many alerts come at once, and each needs them
// several times.
type listed struct {
	group singleflight.Group
	mu    sync.Mutex
	at    time.Time
	items []autoscalingv1alpha1.Tailoring
}

// tailorings returns those of all clusters as they were some seconds ago at most. Nobody
// may change them.
func (t *Troubleshooter) tailorings(ctx context.Context) ([]autoscalingv1alpha1.Tailoring, error) {
	l := &t.listed
	kept := func() ([]autoscalingv1alpha1.Tailoring, bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.items, time.Since(l.at) < t.timing.keep
	}
	if items, ok := kept(); ok {
		return items, nil
	}
	done := l.group.DoChan("", func() (any, error) {
		// Another listing may have ended since the look above.
		if items, ok := kept(); ok {
			return items, nil
		}
		// Others wait for it too, so it doesn't end with the first who asked.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.timing.query)
		defer cancel()
		items, err := t.Tailorings(ctx)
		if err == nil {
			l.mu.Lock()
			l.at, l.items = time.Now(), items
			l.mu.Unlock()
		}
		return items, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-done:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.([]autoscalingv1alpha1.Tailoring), nil
	}
}

// tailoringsOf returns those of a workload, which has one for each component.
func (t *Troubleshooter) tailoringsOf(ctx context.Context, a *subject) ([]*autoscalingv1alpha1.Tailoring, error) {
	all, err := t.tailorings(ctx)
	if err != nil {
		return nil, err
	}
	var out []*autoscalingv1alpha1.Tailoring
	for i := range all {
		w := history.In(cmp.Or(store.ClusterOf(&all[i]), t.Cluster), all[i].TargetIdentity())
		w.Component = ""
		if w == a.workload() {
			out = append(out, &all[i])
		}
	}
	return out, nil
}

func (t *Troubleshooter) usage(ctx context.Context, a *subject, e *Evidence) error {
	u := &e.Usage
	u.From, u.Until = a.started.Add(-around), a.started.Add(around)
	if a.now.Before(u.Until) {
		u.Until = a.now
	}
	if a.now.Sub(a.started) > maxAge {
		u.Status, u.Message = NotSupported, "The "+a.edge()+" of the alert is too long ago to ask for its usage"
		return nil
	}
	found, err := t.tailoringsOf(ctx, a)
	if err != nil {
		return err
	}
	var of *autoscalingv1alpha1.Tailoring
	w := metrics.Workload{Kind: a.kind, Name: a.name}
	switch simple := a.group == "apps" && slices.Contains([]string{"Deployment", "StatefulSet", "DaemonSet"}, a.kind); {
	case len(found) > 0 && found[0].Status.LastAnalysis != nil:
		of = found[0]
		w = workload.MetricsOf(of)
	case !simple:
		u.Status, u.Message = NotSupported, "Sartor only knows the pods of a "+a.kind+" after it was analyzed"
		return nil
	case len(found) > 0:
		of = found[0]
	}
	src, label, err := t.Metrics(ctx, a.cluster, of)
	if err != nil {
		return u.failed(ctx, err)
	}
	if src == nil {
		u.Status, u.Message = Off, "This server isn't set up to read the metrics of the cluster"
		return nil
	}
	w.Cluster = label

	containers := map[string]*ContainerUsage{}
	container := func(name string) *ContainerUsage {
		if containers[name] == nil {
			containers[name] = &ContainerUsage{Container: name}
		}
		return containers[name]
	}
	// A source only answers about the time until now.
	window := a.now.Sub(u.From)
	usage, err := src.GetContainerHistory(ctx, a.namespace, w, window, step)
	if err != nil {
		return u.failed(ctx, err)
	}
	for name, h := range usage {
		c := container(name)
		c.CPU, c.Memory = within(h.CPU, u.From, u.Until), within(h.Memory, u.From, u.Until)
	}
	var missing []string
	if len(usage) == 0 {
		missing = append(missing, "The metrics have no usage of the workload in this time")
	}
	signals, ok := src.(metrics.SafetySignalReader)
	switch {
	case !ok:
		missing = append(missing, "The metrics don't tell restarts, OOM kills and throttling")
	default:
		all, err := signals.GetSafetySignals(ctx, a.namespace, w, window)
		if err != nil {
			t.Log.Info("Could not read the restarts for an alert", "alert", a.id, "reason", redact.Text(err.Error()))
			missing = append(missing, "Restarts, OOM kills and throttling couldn't be read")
			break
		}
		early := false
		for name, s := range all {
			c := container(name)
			c.Throttled, c.Restarts, c.OOMKills, c.OOMKillsAtLeast, c.LastOOMKill = s.ThrottledPercent, s.Restarts, s.OOMKills, s.OOMKillsAtLeast, s.LastOOMKill
			if a.now.Sub(a.started) < countedAfter {
				c.Restarts, early = notZero(c.Restarts, early)
				c.OOMKills, early = notZero(c.OOMKills, early)
			}
		}
		if unknown := untold(all); len(unknown) > 0 {
			missing = append(missing, "The metrics don't tell this of every container: "+strings.Join(unknown, ", "))
		}
		if early {
			missing = append(missing, "Restarts and OOM kills since "+a.point()+" aren't counted yet")
		}
	}
	kills, err := t.killedBefore(ctx, a)
	if err != nil {
		return err
	}
	for _, c := range containers {
		if at := kills[c.Container]; at != nil && c.LastOOMKill != nil && !at.Equal(*c.LastOOMKill) {
			c.KilledBefore = at
		}
		u.Containers = append(u.Containers, *c)
	}
	slices.SortFunc(u.Containers, func(x, y ContainerUsage) int { return strings.Compare(x.Container, y.Container) })
	if u.Status = Ready; len(missing) > 0 {
		u.Status, u.Message = Partial, strings.Join(missing, ". ")
	}
	return nil
}

// untold names what the metrics don't say about all containers.
func untold(all map[string]metrics.SafetySignals) (names []string) {
	restarts, kills, throttling := len(all) == 0, len(all) == 0, len(all) == 0
	for _, s := range all {
		restarts, kills, throttling = restarts || s.Restarts == nil, kills || s.OOMKills == nil, throttling || s.ThrottledPercent == nil
	}
	if restarts {
		names = append(names, "restarts")
	}
	if kills {
		names = append(names, "OOM kills")
	}
	if throttling {
		names = append(names, "throttling")
	}
	return names
}

// killedBefore returns the OOM kills around the start that were known when the usage was
// collected before.
func (t *Troubleshooter) killedBefore(ctx context.Context, a *subject) (map[string]*time.Time, error) {
	var last Usage
	err := t.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&last) },
		"SELECT data FROM alert_evidence WHERE alert_id = $1 AND kind = $2 AND generation = $3 AND data IS NOT NULL", a.id, kindUsage, a.generation)
	out := map[string]*time.Time{}
	for _, c := range last.Containers {
		for _, at := range []*time.Time{c.KilledBefore, c.LastOOMKill} {
			if at != nil && out[c.Container] == nil && a.causesRounded(*at) {
				out[c.Container] = at
			}
		}
	}
	return out, err
}

// notZero forgets that there was none.
func notZero(n *int32, forgot bool) (*int32, bool) {
	if n != nil && *n == 0 {
		return nil, true
	}
	return n, forgot
}

// failed says why there is no usage.
func (u *Usage) failed(ctx context.Context, err error) error {
	var wrong *fleet.SourceError
	switch {
	case errors.Is(err, database.ErrUnavailable):
		return err
	case errors.As(err, &wrong):
		u.Status, u.Message = Off, wrong.Error()
	case errors.Is(err, agents.ErrNotConnected):
		u.Status, u.Message = Unavailable, "The agent of the cluster isn't connected, so its metrics can't be read"
	case errors.Is(err, agents.ErrNoCapability):
		u.Status, u.Message = NotSupported, "The agent of the cluster has no metrics"
	case errors.Is(err, metrics.ErrNotSupported):
		u.Status, u.Message = NotSupported, "The metrics can't tell the usage of this workload"
	case ctx.Err() != nil:
		u.Status, u.Message = Unavailable, "The metrics didn't answer in time"
	default:
		u.Status, u.Message = Unavailable, "The metrics didn't answer"
	}
	return nil
}

func within(points []metrics.TimeSeriesPoint, from, until time.Time) []Point {
	var out []Point
	for _, p := range points {
		at := time.Unix(p.Timestamp, 0).UTC()
		if at.Before(from) || at.After(until) {
			continue
		}
		// A minute without a sample isn't a minute without usage.
		if n := len(out); n > 0 && at.Sub(out[n-1].At) > 3*step/2 {
			out = append(out, Point{At: out[n-1].At.Add(step)})
		}
		out = append(out, Point{At: at, Value: &p.Value})
	}
	return out
}

func (t *Troubleshooter) sizing(ctx context.Context, a *subject, e *Evidence) error {
	s := &e.Sizing
	found, err := t.tailoringsOf(ctx, a)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		s.Status, s.Message = Off, "Sartor doesn't analyze this workload"
		return nil
	}
	s.Status = Ready
	for _, f := range found {
		if f.Status.LastAnalysis == nil {
			s.Status, s.Message = Partial, "A part of the workload wasn't analyzed yet"
			continue
		}
		for _, c := range f.Status.LastAnalysis.Containers {
			x := ContainerSizing{Container: c.Name, Current: c.Current, Recommended: c.Recommended}
			for i := range f.Status.LastAnalysis.Signals {
				if s := &f.Status.LastAnalysis.Signals[i]; s.Name == c.Name {
					x.Signals = s
				}
			}
			s.Containers = append(s.Containers, x)
		}
	}
	if len(s.Containers) == 0 {
		s.Status, s.Message = NotRecorded, "Sartor hasn't analyzed this workload yet"
	}
	return nil
}

// sartorChanges are those that are open, or that pods got shortly before.
func (t *Troubleshooter) sartorChanges(ctx context.Context, a *subject, e *Evidence) error {
	s := &e.Sartor
	s.Status = Ready
	all, err := history.NewReader(t.DB).Changes(ctx, history.ChangeQuery{
		Filter: history.Filter{Scope: access.Exactly([]string{a.cluster}), Namespace: a.namespace, Kind: a.kind, Name: a.name, Group: &a.group},
		Before: &a.now, Limit: readAtMost,
	})
	if err != nil {
		return err
	}
	if n := len(all); n == readAtMost && all[n-1].Record.CreatedAt.After(a.started.Add(-deployed)) {
		s.Status, s.Message = Partial, fmt.Sprintf("Only the last %d changes of Sartor were looked at", n)
	}
	now, missing, err := t.appliedNow(ctx, a)
	if err != nil {
		return err
	}
	if missing != "" {
		if s.Message != "" {
			missing = s.Message + ". " + missing
		}
		s.Status, s.Message = Partial, missing
	}
	steps := s.applied(a, all, now)
	all = slices.DeleteFunc(all, func(c history.Change) bool {
		if c.Withdrawn != nil {
			return true
		}
		if c.Record.Applied != nil && !c.Proposed {
			return len(steps[c.ID]) == 0 && c.Record.State != provider.StateOpen
		}
		at := liveAt(&c)
		return at.IsZero() && !c.Proposed && c.Record.State != "open" ||
			!at.IsZero() && (at.After(a.started.Add(after)) || at.Before(a.started.Add(-deployed)))
	})
	at := func(c *history.Change) time.Time {
		if list := steps[c.ID]; len(list) > 0 {
			return list[0].At
		}
		return liveAt(c)
	}
	slices.SortStableFunc(all, func(x, y history.Change) int {
		return cmp.Or(at(&y).Compare(at(&x)), y.Record.CreatedAt.Compare(x.Record.CreatedAt.Time))
	})
	s.Items = all[:min(len(all), maxSartorChanges)]
	for i := range s.Items {
		s.Applied = append(s.Applied, steps[s.Items[i].ID]...)
	}
	if more := len(all) - len(s.Items); more > 0 && s.Status == Ready {
		s.Status, s.Message = Partial, "Left out: "+plural(more, "more change")+" of Sartor"
	}
	return nil
}

// applied returns the steps of the changes without Git by their ids, and sets since when which of
// them don't apply any more. now is what the agent says about the last one, or nil.
func (s *SartorChanges) applied(a *subject, all []history.Change, now *autoscalingv1alpha1.AppliedWorkload) map[string][]clusterchanges.Change {
	steps, known := map[string][]clusterchanges.Change{}, false
	add := func(id string, c *history.Change, last *autoscalingv1alpha1.AppliedWorkload) []clusterchanges.Change {
		if at := endOf(c, last); !at.IsZero() {
			if s.Ended == nil {
				s.Ended = map[string]time.Time{}
			}
			s.Ended[id] = at
		}
		return stepsOf(a, c, last)
	}
	for i := range all {
		c := &all[i]
		if c.Record.Applied == nil || c.Proposed || c.Withdrawn != nil {
			continue
		}
		last := now
		if now == nil || now.Change != c.ID {
			last = nil
		}
		known = known || last != nil
		steps[c.ID] = add(c.ID, c, last)
	}
	if now != nil && !known {
		s.Applied = add("", nil, now)
	}
	if now != nil && !now.Active && now.ActiveAt != nil {
		// New pods get nothing from the changes before either.
		for id, list := range steps {
			if _, ok := s.Ended[id]; !ok && id != now.Change && len(list) > 0 && !list[0].At.After(now.Since.Time) {
				if s.Ended == nil {
					s.Ended = map[string]time.Time{}
				}
				s.Ended[id] = now.Since.Time
			}
		}
	}
	return steps
}

// liveAt is when the pods got a change, or when it was merged if that isn't known.
func liveAt(c *history.Change) time.Time {
	switch r := c.Record; {
	case r.RolledOutAt != nil:
		return r.RolledOutAt.Time
	case r.MergedAt != nil:
		return r.MergedAt.Time
	}
	return time.Time{}
}

func (t *Troubleshooter) promotions(ctx context.Context, a *subject, e *Evidence) error {
	p := &e.Promotions
	collected, err := t.collectsKargo(ctx)
	if err != nil {
		return err
	}
	stages, err := promotions.Stages(ctx, t.DB)
	if err != nil {
		return err
	}
	if len(stages) == 0 {
		if p.Status, p.Message = Off, "No agent sends the promotions of Kargo"; collected {
			p.Status, p.Message = Ready, ""
		}
		return nil
	}
	tailorings, err := t.tailorings(ctx)
	if err != nil {
		return err
	}
	atelier, err := t.Atelier(ctx)
	if err != nil {
		return err
	}
	deployed, err := promotions.Workloads(ctx, t.DB, t.TargetKinds, tailorings)
	if err != nil {
		return err
	}
	matcher, all := promotions.NewMatcher(deployed, atelier), visible.Everything()
	this := func(w history.Workload) bool { w.Component = ""; return w == a.workload() }
	since, until := a.started.Add(-24*time.Hour), a.started.Add(after)
	list, err := promotions.List(ctx, t.DB, promotions.Query{
		Keep:  func(p *promotions.Promotion) bool { return matcher.Show(p.Key, &p.Changes, all, this) },
		Since: &since, Before: &until, Limit: readAtMost,
	})
	if err != nil {
		return err
	}
	if len(list) == 0 && len(matcher.Select(stages, all, this)) == 0 {
		p.Status, p.Message = Partial, "Sartor doesn't know of a stage of Kargo that changes this workload"
		return nil
	}
	p.Status = Ready
	if n := len(list); n == readAtMost && list[n-1].CreatedAt.After(a.started.Add(-before)) {
		p.Status, p.Message = Partial, fmt.Sprintf("Only the last %d promotions were looked at", n)
	}
	for i := range list {
		x := &list[i]
		last := x.CreatedAt
		for _, at := range []*time.Time{x.StartedAt, x.FinishedAt} {
			if at != nil && at.After(last) {
				last = *at
			}
		}
		if x.FinishedAt != nil && last.Before(a.started.Add(-before)) {
			continue
		}
		if len(p.Items) == maxPromotions {
			p.Status, p.Message = Partial, "There are more promotions, which are older"
			break
		}
		p.Items = append(p.Items, *x)
	}
	return nil
}

// collectsKargo tells whether an agent could send promotions.
func (t *Troubleshooter) collectsKargo(ctx context.Context) (yes bool, err error) {
	err = t.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&yes) },
		`SELECT EXISTS (SELECT FROM agents WHERE $1 = ANY(capabilities) AND collectors @> jsonb_build_array(jsonb_build_object('capability', $1::text, 'state', $2::text)))`,
		agentlink.CapabilityKargo, string(clusters.CollectorActive))
	return yes, err
}
