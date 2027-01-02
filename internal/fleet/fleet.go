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
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/drains"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/kargo/promotions"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/snapshot"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/workload"
)

// Agents are the agents that are connected to this server.
type Agents interface {
	// Connected returns the clusters whose agents have a capability.
	Connected(capability string) []string
	Transport(cluster string, background bool) http.RoundTripper
	ClickHouse(cluster string, background bool) clickhouse.Runner
	SendStatus(ctx context.Context, cluster string, result *agentv1.TailoringStatus) error
	// Secure is for clusters with agentlink.CapabilityMark, before a write to Git.
	Secure(ctx context.Context, cluster string) error
	// The others are for clusters with agentlink.CapabilityApply. They return an *agents.RefusedError
	// when the agent says no.
	ApplyChange(ctx context.Context, cluster string, m *agentv1.ApplyChange) error
	UndoChange(ctx context.Context, cluster string, m *agentv1.UndoChange) error
	SetBrake(ctx context.Context, cluster string, m *agentv1.SetBrake) error
	// These are for clusters with agentlink.CapabilityDrain, and the last two answer like those before.
	DrainPlan(ctx context.Context, cluster string, q *agentv1.DrainPlanQuery) (*consolidation.DrainAnswer, error)
	StartDrain(ctx context.Context, cluster string, m *agentv1.StartDrain) error
	StopDrain(ctx context.Context, cluster string, m *agentv1.StopDrain) error
	// Session tells one connection of an agent from the next, and SendForecasts fails
	// when that is another one now.
	Session(cluster, capability string) (int64, error)
	SendForecasts(ctx context.Context, cluster string, session int64, forecasts *agentv1.Forecasts) error
}

// Options configure a Fleet.
type Options struct {
	DB       *database.DB
	Clusters *clusters.Store
	Agents   Agents
	// Kubernetes reads the credentials of the metrics backend from Namespace, in
	// the cluster the server runs in. Own has the Atelier of that cluster, which
	// counts for all, and its Tailorings while a controller analyzes them.
	Kubernetes client.Reader
	Namespace  string
	Own        store.Store
	// Cluster is the name of that cluster.
	Cluster string
	// TargetKinds are the kinds a Tailoring can target besides those of Kubernetes.
	TargetKinds *targetkind.Registry
	// Discovery says when to look for workloads without a Tailoring, or is nil for
	// never. Scan does that.
	Discovery *service.DiscoveryOptions
	Scan      Scan
	// NodePrices says what nodes are priced with, given an Atelier or nil. Without it
	// those are list prices.
	NodePrices func(context.Context, *autoscalingv1alpha1.Atelier) consolidation.Prices
	// Interval is the time between two analyses of a Tailoring.
	Interval time.Duration
	// WriteToGit opens pull requests, with NewGitProvider, which defaults to
	// engine.DefaultGitProviderFactory. PRCheckInterval is the time between two checks
	// of an open one, or 0 for engine.PRCheckInterval.
	WriteToGit      bool
	NewGitProvider  engine.GitProviderFactory
	PRCheckInterval time.Duration
	// People can approve changes, and are nil without a database.
	People approval.People
	Log    logr.Logger

	// Now and Jitter are those of the engine.
	Now    func() time.Time
	Jitter func(*autoscalingv1alpha1.Tailoring) float64
}

// Fleet analyzes the Tailorings of the clusters with an agent. Every server has
// one, and they share the work.
type Fleet struct {
	Options
	started time.Time
	// timeout and saving are analysisTimeout and savingTime, except in tests.
	timeout, saving time.Duration

	policies *policies.Store
	// Drains has the nodes that agents empty.
	Drains *drains.Store

	list list
	// places are the clusters as they were last read.
	places atomic.Pointer[[]clusters.Place]

	discoveries    discoveries
	consolidations consolidations
	// atelierMissing is whether the last scan had no Atelier, which is logged once.
	atelierMissing atomic.Bool
	// gitNotes are what this server has said about Git a moment ago.
	gitNotes gitNotes
	loads    loadCache
	sent     sentForecasts
	// late is whether the last checkLate found something.
	late bool
	// renewed is what renewRequests knows.
	renewed renewed
}

const (
	analysisKind = "analyze"

	// workers is how many analyses a server runs at once, and perCluster how many
	// of them can be for one cluster.
	workers    = 8
	perCluster = 4

	// analysisTimeout is how long one can take, and savingTime how much of that is
	// left for its result.
	analysisTimeout = 10 * time.Minute
	savingTime      = time.Minute

	syncEvery  = 5 * time.Second
	sendEvery  = 2 * time.Second
	checkEvery = time.Minute
)

// New returns a Fleet. Nothing happens before Run.
func New(o Options) *Fleet {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Fleet{Options: o, policies: policies.NewStore(o.DB), Drains: &drains.Store{DB: o.DB, People: o.People}, started: o.Now(), timeout: analysisTimeout, saving: savingTime}
}

// Run analyzes until ctx ends.
func (f *Fleet) Run(ctx context.Context) {
	var running sync.WaitGroup
	defer running.Wait()
	running.Go(func() { f.repeat(ctx, "find the Tailorings of the clusters", syncEvery, f.syncJobs) })
	running.Go(func() { jobs.NewRunner(f.DB, f.Log).Run(ctx, f.selection()) })
	running.Go(func() { f.repeat(ctx, "let Tailorings take over from deleted ones", syncEvery, f.handOver) })
	running.Go(func() { f.repeat(ctx, "send results to the clusters", sendEvery, f.sendResults) })
	running.Go(func() { f.repeat(ctx, "follow what the agents apply", sendEvery, newFollower(f).follow) })
	inLanes := func(what string, every time.Duration, fn func(context.Context, *lanes) error) {
		l := newLanes(f.Log)
		f.repeat(ctx, what, every, func(ctx context.Context) error { return fn(ctx, l) })
		l.running.Wait()
	}
	running.Go(func() { inLanes("find the agents to tell what to undo, pause or stop", sendEvery, f.sendOrders) })
	running.Go(func() { inLanes("find the clusters with nodes to empty", drainEvery, f.drainNodes) })
	running.Go(func() { f.repeat(ctx, "end the plans for nodes that are over", checkEvery, f.Drains.Sweep) })
	running.Go(func() { f.repeat(ctx, "check the metrics of the clusters", checkEvery, f.checkMetrics) })
	running.Go(func() { f.repeat(ctx, "check the metrics backend", checkEvery, f.checkSource) })
	running.Go(func() { f.repeat(ctx, "check the connection to Git", checkEvery, f.checkGit) })
	running.Go(func() { f.repeat(ctx, "find out whether analyses are late", checkEvery, f.checkLate) })
	running.Go(func() { jobs.NewRunner(f.DB, f.Log).RunPool(ctx, f.pool()) })
	running.Go(func() { f.repeat(ctx, "find the clusters with new nodes", syncEvery, f.syncConsolidations) })
	running.Go(func() { jobs.NewRunner(f.DB, f.Log).RunPool(ctx, f.checks()) })
	running.Go(func() { jobs.NewRunner(f.DB, f.Log).RunPool(ctx, f.pullRequests()) })
	running.Go(func() {
		f.repeat(ctx, "end the requests for approvals that are over", syncEvery, func(ctx context.Context) error { return approval.Sweep(ctx, f.DB) })
	})
	if f.WriteToGit {
		running.Go(func() { inLanes("find the clusters with approved changes", syncEvery, f.applyApproved) })
		running.Go(func() { inLanes("find what was applied automatically and isn't in Git", syncEvery, f.keepInGit) })
		running.Go(func() { f.repeat(ctx, "find requests for approvals with former policies", syncEvery, f.renewRequests) })
	}
	running.Go(func() { f.repeat(ctx, "find the workloads to forecast", forecastSyncEvery, f.syncForecasts) })
	running.Go(func() { jobs.NewRunner(f.DB, f.Log).RunPool(ctx, f.forecasts()) })
	running.Go(func() { f.repeat(ctx, "send forecasts to the clusters", sendForecastsEvery, f.sendForecasts) })
	if f.Discovery != nil {
		running.Go(func() { f.repeat(ctx, "find the clusters to scan", syncEvery, f.syncScans) })
		running.Go(func() { jobs.NewRunner(f.DB, f.Log).RunPool(ctx, f.scans()) })
	}
}

// repeat runs fn until ctx ends. Only the first failure in a row is logged.
func (f *Fleet) repeat(ctx context.Context, what string, every time.Duration, fn func(context.Context) error) {
	failing := false
	for {
		err := fn(ctx)
		if err != nil && ctx.Err() == nil && !failing {
			f.Log.Error(err, "Could not "+what+", trying again")
		}
		failing = err != nil
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (f *Fleet) pool() jobs.Pool {
	return jobs.Pool{
		Kind:    jobs.Kind{Name: analysisKind, Every: f.interval(), Timeout: f.timeout, Run: f.runJob},
		Workers: workers, PerCluster: perCluster, Clusters: f.ready,
	}
}

func (f *Fleet) interval() time.Duration { return cmp.Or(f.Interval, engine.DefaultAnalysisInterval) }

// syncJobs makes sure that there is one job for each Tailoring, and one for each pull
// request that has to be checked. Those to analyze a Tailoring leave out what
// a controller in its cluster analyzes. They are for the cluster whose agent they
// need: that of the workload, or without an agent there, that of the Tailoring.
// A job is due when its Tailoring was edited or a controller has written its status,
// and then finds out whether that calls for an analysis. That goes before all others,
// because a policy can select so many workloads that somebody would wait for hours.
func (f *Fleet) syncJobs(ctx context.Context) error {
	_, err := f.DB.Exec(ctx, `UPDATE agents a SET had_controller = true WHERE NOT had_controller AND (
		EXISTS (SELECT FROM cluster_objects l WHERE l.cluster_id = a.cluster_id AND l.api_group = 'autoscaling.sartorproj.io' AND l.kind = $1)
		OR EXISTS (SELECT FROM agent_problems p WHERE p.cluster_id = a.cluster_id AND p.code = $2))`,
		agentlink.KindTailoringStatus, clusters.ProblemControllerRunning)
	if err != nil {
		return err
	}
	// Somebody can have asked for a write between two analyses. When that server was killed,
	// what it wrote shouldn't have to wait for the next one.
	_, err = f.DB.Exec(ctx, "UPDATE jobs SET run_at = now() WHERE kind = $1 AND leased_until <= now() AND run_at > now()", analysisKind)
	if err != nil {
		return err
	}
	err = f.syncKind(ctx, analysisKind, `
		SELECT o.cluster_id || '/' || o.namespace || '/' || o.name AS key, COALESCE(p.id, o.cluster_id) AS cluster_id,
			encode(o.hash, 'hex') || COALESCE(' ' || encode(l.hash, 'hex'), '') AS version,
			CASE WHEN starts_with(o.content->'metadata'->>'uid', '`+store.PolicyUID+`') THEN now() ELSE '-infinity' END AS run_at
		FROM tailorings o LEFT JOIN places p ON p.name = o.content->'spec'->'target'->>'cluster'
			LEFT JOIN cluster_objects l ON l.cluster_id = o.cluster_id AND l.api_group = 'autoscaling.sartorproj.io'
				AND l.kind = '`+agentlink.KindTailoringStatus+`' AND l.namespace = o.namespace AND l.name = o.name
		WHERE NOT EXISTS (SELECT FROM agent_problems c WHERE c.cluster_id = o.cluster_id AND c.code = $2)`)
	if err != nil {
		return err
	}
	if err := f.newFirst(ctx); err != nil {
		return err
	}
	// A paused Tailoring has nothing to do with Git.
	err = f.syncKind(ctx, trackingKind, `
		SELECT o.cluster_id || '/' || o.namespace || '/' || o.name AS key, o.cluster_id,
			COALESCE(s.pull_request, '') || CASE WHEN `+uncompared+` THEN ' compare' ELSE '' END AS version, now() AS run_at `+tailoringsFrom+`
			AND (s.pull_request <> '' OR `+uncompared+`) AND NOT COALESCE((o.content->'spec'->>'paused')::boolean, false)
			AND NOT EXISTS (SELECT FROM agent_problems c WHERE c.cluster_id = o.cluster_id AND c.code = $2)`)
	if err != nil {
		return err
	}
	if err := f.endRestored(ctx); err != nil {
		return err
	}
	// A Tailoring can be missing for a while, for example without a permission of
	// the agent, and then needs its result again.
	_, err = f.DB.Exec(ctx, `DELETE FROM tailoring_status s WHERE s.updated_at < now() - $1::interval AND NOT EXISTS (
		SELECT FROM tailorings o WHERE o.cluster_id = s.cluster_id AND o.namespace = s.namespace AND o.name = s.name)`, max(keepResults, 2*f.interval()))
	return err
}

// newFirst puts the Tailorings without a result that are due before all others. Their first
// analysis can have to wait a moment or fail, and then many repeated ones can be late.
func (f *Fleet) newFirst(ctx context.Context) error {
	// What the server uses without a Tailoring has a colon in its name.
	_, err := f.DB.Exec(ctx, `WITH due AS MATERIALIZED (
			SELECT id, split_part(key, '/', 1)::bigint AS home, split_part(key, '/', 2) AS namespace, split_part(key, '/', 3) AS name FROM jobs
			WHERE kind = $1 AND run_at <= now() AND run_at > '-infinity' AND (leased_until IS NULL OR leased_until <= now()) AND strpos(key, ':') = 0
		), fresh AS MATERIALIZED (
			SELECT id FROM due d WHERE NOT COALESCE((SELECT s.status->'lastAnalysis' IS NOT NULL FROM tailoring_status s
				WHERE s.cluster_id = d.home AND s.namespace = d.namespace AND s.name = d.name AND s.uid = (
					SELECT o.content->'metadata'->>'uid' FROM cluster_objects o WHERE o.cluster_id = d.home AND o.api_group = $2 AND o.kind = 'Tailoring'
						AND o.namespace = d.namespace AND o.name = d.name)), false)
		)
		UPDATE jobs SET run_at = '-infinity' WHERE id IN (SELECT id FROM fresh) AND run_at <= now() AND (leased_until IS NULL OR leased_until <= now())`,
		analysisKind, tailoringResource.Group)
	return err
}

// syncKind makes sure that there is a job of this kind for each row of the query wanted,
// and no others.
func (f *Fleet) syncKind(ctx context.Context, kind, wanted string) error {
	_, err := f.DB.Exec(ctx, `WITH places AS (
			SELECT c.id, c.name FROM agents a JOIN clusters c ON c.id = a.cluster_id WHERE a.registered_at IS NOT NULL
		), wanted AS (`+wanted+`), gone AS (
			DELETE FROM jobs WHERE id IN (SELECT id FROM jobs j
				WHERE j.kind = $1 AND NOT EXISTS (SELECT FROM wanted w WHERE w.key = j.key) FOR UPDATE SKIP LOCKED)
			RETURNING id
		), `+history.WithdrawGone+`
		INSERT INTO jobs (kind, key, cluster_id, version, run_at)
		SELECT $1, w.key, w.cluster_id, w.version, w.run_at FROM wanted w
		WHERE NOT EXISTS (SELECT FROM jobs j WHERE j.kind = $1 AND j.key = w.key AND j.cluster_id = w.cluster_id AND j.version = w.version)
		ORDER BY w.key
		ON CONFLICT (kind, key) DO UPDATE SET cluster_id = excluded.cluster_id, version = excluded.version, run_at = excluded.run_at
			WHERE jobs.cluster_id IS DISTINCT FROM excluded.cluster_id OR jobs.version <> excluded.version`,
		kind, clusters.ProblemControllerRunning, history.ReasonGone)
	return err
}

// keepResults is how long the result for a missing Tailoring is kept.
const keepResults = 30 * 24 * time.Hour

// ready returns the clusters whose Tailorings this server can analyze now: what
// is in them is known and up to date, their metrics can be read from here, and their
// agents can be prepared for a write to Git.
func (f *Fleet) ready(ctx context.Context) ([]int64, error) {
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return nil, err
	}
	here := f.Queryable()
	marking, applying := f.Agents.Connected(agentlink.CapabilityMark), f.Agents.Connected(agentlink.CapabilityApply)
	var ids []int64
	for _, p := range places {
		if f.WriteToGit && (p.CanMark && !slices.Contains(marking, p.Name) || p.CanApply && !slices.Contains(applying, p.Name)) {
			continue
		}
		// An agent that can't answer queries would never be ready, so the analysis
		// says that.
		if p.Complete && p.Connected && (p.Source == clusters.MetricsCentral || !p.CanQuery || slices.Contains(here, p.Name)) {
			ids = append(ids, p.ID)
		}
	}
	return ids, nil
}

// interruption is what kept an analysis from reading something, although nothing is
// wrong with the workload or its metrics: the agent or the database went away.
type interruption struct{ cause atomic.Pointer[error] }

func (i *interruption) note(ctx context.Context, err error) error {
	// An error can also mean that there is no time left, which the status has to say.
	if ctx.Err() != nil {
		return err
	}
	if errors.Is(err, agents.ErrNotConnected) || errors.Is(err, agents.ErrNoCapability) || errors.Is(err, database.ErrUnavailable) {
		i.cause.CompareAndSwap(nil, &err)
	}
	return err
}

func (i *interruption) err() error {
	if cause := i.cause.Load(); cause != nil {
		return fmt.Errorf("the analysis was interrupted: %w", *cause)
	}
	return nil
}

// objects are those of a cluster.
type objects struct {
	*snapshot.Reader
	interrupted *interruption
}

func (o objects) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return o.interrupted.note(ctx, o.Reader.Get(ctx, key, obj, opts...))
}

func (o objects) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return o.interrupted.note(ctx, o.Reader.List(ctx, list, opts...))
}

func (o objects) Memory(ctx context.Context, gk schema.GroupKind, key client.ObjectKey) (workload.Memory, error) {
	m, err := o.Reader.Memory(ctx, gk, key)
	return m, o.interrupted.note(ctx, err)
}

// watchedLog notices when the agent or the database went away before a write to Git.
type watchedLog struct {
	*gitLog
	interrupted *interruption
}

func (w watchedLog) Begin(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, req *writeback.Request, correction bool,
) (engine.Begun, error) {
	begun, err := w.gitLog.Begin(ctx, t, req, correction)
	return begun, w.interrupted.note(ctx, err)
}

// runJob analyzes one Tailoring if that is due.
func (f *Fleet) runJob(ctx context.Context, lease *jobs.Lease) error {
	home, key, err := f.homeOf(ctx, lease)
	if err != nil || home == nil {
		return err
	}
	if home.LeftoverUnread {
		lease.RunAgainIn(checkEvery)
		return nil
	}
	// syncJobs removes the job of a Tailoring that is gone. One that is back before that is
	// the same to it, so the job can't wait as long as after an analysis.
	missing := func() error {
		lease.RunAgainIn(min(syncEvery, f.interval()))
		return nil
	}
	run, t, err := f.prepare(ctx, home, key, lease)
	if apierrors.IsNotFound(err) {
		return missing()
	}
	if err != nil {
		return err
	}
	run.results.saving = func(context.Context) (context.Context, error) {
		// ctx has some time left when that for the analysis is over, and then the
		// status says so.
		return ctx, cmp.Or(run.interrupted.err(), ctx.Err())
	}

	limited, cancel := context.WithTimeout(ctx, f.timeout-f.saving)
	defer cancel()
	next, err := run.engine.Run(limited, t, f.Log.WithValues("cluster", home.Name))
	switch interrupted := cmp.Or(run.interrupted.err(), ctx.Err()); {
	case interrupted != nil:
		return interrupted
	case apierrors.IsNotFound(err):
		return missing() // It was deleted in the meantime.
	case err != nil:
		return err
	}
	if run.git != nil && !run.git.askAgain.IsZero() {
		next = min(next, max(run.git.askAgain.Sub(f.Now()), time.Second))
	}
	lease.RunAgainIn(next)
	return nil
}

// prepare returns an engine for the Tailoring key in the cluster home. Without the
// lease of its job, nothing is saved.
func (f *Fleet) prepare(
	ctx context.Context, home *clusters.Place, key types.NamespacedName, lease *jobs.Lease,
) (*analysis, *autoscalingv1alpha1.Tailoring, error) {
	run := &analysis{fleet: f, place: *home}
	own, err := run.open(ctx, home.ID)
	if err != nil {
		return nil, nil, err
	}
	results := NewStore(f.DB, home.ID, own, f.Own)
	run.results = results
	var git *gitLog
	if f.WriteToGit {
		git = &gitLog{fleet: f, run: run, results: results, job: history.JobRef{Kind: analysisKind, Key: keyOf(home.ID, key)}, home: home.Name}
		run.git = git
	}
	results.record = f.recorder(home.Name, git)
	results.recordLeft = f.leftRecorder(home.Name)
	if lease != nil {
		results.inTx = lease.InTx
		if err := results.takeOver(ctx, key); err != nil {
			return nil, nil, err
		}
	}
	t, err := results.Tailoring(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	if lease != nil {
		if moved, err := f.adopt(ctx, results, home, t); err != nil {
			return nil, nil, err
		} else if moved {
			if t, err = results.Tailoring(ctx, key); err != nil {
				return nil, nil, err
			}
		}
	}

	run.engine = &engine.Engine{
		Store: results, Cluster: own, WorkloadSource: engine.WorkloadSourceKubernetes, TargetKinds: f.TargetKinds,
		Metrics: run.source, MetricsCluster: func(string) string { return run.label },
		AnalysisInterval: f.interval(), ControllerNamespace: f.Namespace, StartedAt: f.started, Now: f.Now, Jitter: f.Jitter,
		Others: func(ctx context.Context, _ *autoscalingv1alpha1.Tailoring) ([]autoscalingv1alpha1.Tailoring, error) {
			others, err := f.others(ctx, home.Name, key)
			return others, run.interrupted.note(ctx, err)
		},
	}
	run.engine.Overlay = run.overlay
	run.engine.OtherWriters = func(ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier) error {
		return run.interrupted.note(ctx, promotions.Warn(ctx, f.DB, t, atelier))
	}
	run.engine.Decide = func(
		ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, object metav1.Object,
	) (*engine.Decided, error) {
		if git != nil {
			shared, err := f.shared(ctx, home.ID, t, atelier)
			if err != nil {
				return nil, run.interrupted.note(ctx, err)
			}
			git.shared, run.engine.LikeController = shared, home.HadController && !shared
			before := t.DeepCopy()
			git.pause = f.pauseOf(atelier)
			git.again = func(ctx context.Context) (*engine.Decided, error) {
				decided, _, err := f.decide(ctx, results, run.objects(), home.Name, before, atelier, object, git)
				return decided, err
			}
		}
		decided, rules, err := f.decide(ctx, results, run.objects(), home.Name, t, atelier, object, git)
		if git != nil {
			git.rules = rules
		}
		return decided, run.interrupted.note(ctx, err)
	}
	if name := t.Spec.Target.Cluster; name != "" && name != home.Name {
		places, err := f.Clusters.Places(ctx)
		if err != nil {
			return nil, nil, err
		}
		if i := slices.IndexFunc(places, func(p clusters.Place) bool { return p.Name == name }); i >= 0 {
			run.place = places[i]
			if run.engine.Cluster, err = run.open(ctx, run.place.ID); err != nil {
				return nil, nil, err
			}
		} else {
			// Without an agent, only the metrics tell about the workload.
			run.place = clusters.Place{Name: name, Label: name, Source: clusters.MetricsCentral}
			run.engine.WorkloadSource = engine.WorkloadSourceMetrics
		}
	}

	if git != nil {
		git.target = run.place.Name
		agent := run.place
		if agent.ID == 0 {
			agent = *home
		}
		if agent.CanMark {
			git.secure = agent.Name
		}
		run.engine.EnableGitWriteBack, run.engine.Secrets = true, f.Kubernetes
		run.engine.NewGitProvider = f.watchedGit(func() string { return git.pause.check })
		run.engine.ClusterName, run.engine.GitLog = git.target, watchedLog{git, &run.interrupted}
		run.engine.SendToAgent = git.sendToAgent
		run.engine.ToGit = func(ctx context.Context) (*engine.Decided, error) {
			git.toGit = true
			return git.again(ctx)
		}
		run.engine.ForecastTrigger = func(
			ctx context.Context, t *autoscalingv1alpha1.Tailoring, mode autoscalingv1alpha1.ForecastMode,
		) (*engine.TriggerWish, error) {
			return f.forecastWish(ctx, home.Name, t, mode)
		}
		run.engine.TriggerSeen = func(
			ctx context.Context, t *autoscalingv1alpha1.Tailoring, scaledObject string,
		) (engine.TriggerSeen, error) {
			return f.triggerSeen(ctx, workloadOf(t, home.Name), scaledObject)
		}
		if lease != nil {
			if err := git.findUnfinished(ctx, t); err != nil {
				return nil, nil, err
			}
		}
	}
	return run, t, nil
}

func keyOf(cluster int64, name types.NamespacedName) string {
	return fmt.Sprintf("%d/%s/%s", cluster, name.Namespace, name.Name)
}

func parseKey(key string) (cluster int64, name types.NamespacedName, err error) {
	parts := strings.Split(key, "/")
	if len(parts) == 3 {
		cluster, err = strconv.ParseInt(parts[0], 10, 64)
	}
	if len(parts) != 3 || err != nil {
		return 0, name, fmt.Errorf("the job %q isn't for a Tailoring", key)
	}
	return cluster, types.NamespacedName{Namespace: parts[1], Name: parts[2]}, nil
}

// analysis is one run of an engine.
type analysis struct {
	fleet  *Fleet
	engine *engine.Engine
	// results has the Tailoring, and git is nil when nothing is written.
	results *Store
	git     *gitLog
	// place is that of the workload.
	place clusters.Place
	// label is the value of the cluster label in the metrics.
	label       string
	interrupted interruption
}

func (a *analysis) open(ctx context.Context, cluster int64) (objects, error) {
	r, err := snapshot.Open(ctx, a.fleet.DB, cluster)
	return objects{r, &a.interrupted}, err
}

// objects returns those of the cluster of the workload, or nil without an agent there.
func (a *analysis) objects() client.Reader {
	if a.engine.WorkloadSource == engine.WorkloadSourceMetrics {
		return nil
	}
	return a.engine.Cluster
}

func (a *analysis) source(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (src metrics.Source, err error) {
	src, a.label, err = a.metricsOf(ctx, atelier, a.engine.WorkloadSource == engine.WorkloadSourceMetrics)
	return src, err
}

// metricsOf is Fleet.metricsOf for the place, and notices when the agent goes away.
func (a *analysis) metricsOf(ctx context.Context, atelier *autoscalingv1alpha1.Atelier, ownerJoinOnly bool) (metrics.Source, string, error) {
	return a.fleet.metricsOf(ctx, atelier, a.place, ownerJoinOnly, &a.interrupted)
}

// SourceError means that the metrics of a cluster can't be read the way it is
// configured.
type SourceError struct{ message string }

func (e *SourceError) Error() string { return e.message }

// metricsOf returns where the usage of the workloads in a cluster comes from, and
// the value of the cluster label there. There is no other source to fall back to,
// because results from two of them can't be compared. watching is nil when somebody
// waits for the answers, and otherwise notices when the agent goes away.
func (f *Fleet) metricsOf(
	ctx context.Context, atelier *autoscalingv1alpha1.Atelier, place clusters.Place, ownerJoinOnly bool, watching *interruption,
) (src metrics.Source, label string, err error) {
	if place.Source == clusters.MetricsAgent {
		if !place.CanQuery {
			return nil, "", &SourceError{fmt.Sprintf("the metrics of the cluster %s come from its agent, which has no metrics backend: "+
				"set --prometheus-url or --clickhouse-config of the agent or use the central metrics", place.Name)}
		}
		src, err := f.agentMetrics(place, ownerJoinOnly, watching)
		return src, "", err
	}
	if label = place.Label; factory.ClusterLabel(atelier) == "" {
		if place.Name != f.Cluster {
			return nil, "", &SourceError{fmt.Sprintf("the central metrics can't be told apart by cluster, so those of the cluster %s can't be found: "+
				"set the cluster label or attribute in the Atelier, or let the agent read them", place.Name)}
		}
		label = ""
	}
	src, err = factory.New(ctx, f.Kubernetes, atelier, f.Namespace, factory.Options{OwnerJoinOnly: ownerJoinOnly})
	return src, label, err
}

// agentMetrics returns the metrics that the agent of a cluster reads.
func (f *Fleet) agentMetrics(place clusters.Place, ownerJoinOnly bool, watching *interruption) (metrics.Source, error) {
	background := watching != nil
	if place.ClickHouse {
		runner := f.Agents.ClickHouse(place.Name, background)
		if background {
			runner = watchedRunner{runner, watching}
		}
		return clickhouse.NewRemoteClient(runner), nil
	}
	transport := f.Agents.Transport(place.Name, background)
	if background {
		transport = watched{transport, watching}
	}
	src, err := prometheus.NewClient(prometheus.Config{URL: agents.MetricsURL, Transport: transport, OwnerJoinOnly: ownerJoinOnly})
	if err != nil {
		return nil, err
	}
	return src, nil
}

// Queryable returns the clusters whose metrics this server reaches through agents.
func (f *Fleet) Queryable() []string {
	return append(f.Agents.Connected(agentlink.CapabilityPromQL), f.Agents.Connected(agentlink.CapabilityClickHouse)...)
}

// watched notices when the agent goes away.
type watched struct {
	http.RoundTripper
	interrupted *interruption
}

type watchedRunner struct {
	clickhouse.Runner
	interrupted *interruption
}

func (w watchedRunner) RunQuery(ctx context.Context, q clickhouse.Query) (int, []byte, error) {
	status, body, err := w.Runner.RunQuery(ctx, q)
	return status, body, w.interrupted.note(ctx, err)
}

func (w watched) RoundTrip(r *http.Request) (*http.Response, error) {
	answer, err := w.RoundTripper.RoundTrip(r)
	return answer, w.interrupted.note(r.Context(), err)
}

// checkMetrics finds out for which clusters the usage of the workloads can be read:
// those with central metrics, and those whose agents are connected to this server.
func (f *Fleet) checkMetrics(ctx context.Context) error {
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return err
	}
	here := f.Queryable()
	slots := make(chan struct{}, workers)
	var checks sync.WaitGroup
	errs := make([]error, len(places))
	for i, p := range places {
		check := f.checkCentral
		if p.Source == clusters.MetricsAgent {
			check = f.checkAgent
			if p.CanQuery && !slices.Contains(here, p.Name) {
				continue
			}
		} else if due, err := f.Clusters.ClaimMetricsCheck(ctx, p.ID); err != nil || !due {
			errs[i] = err
			continue
		}
		checks.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			limited, cancel := context.WithTimeout(ctx, checkEvery/2)
			defer cancel()
			err := check(limited, p)
			if ctx.Err() != nil || errors.Is(err, agents.ErrNotConnected) || errors.Is(err, agents.ErrNoCapability) {
				return
			}
			problem := ""
			if err != nil {
				problem = asText(err.Error())
			}
			errs[i] = f.Clusters.SetMetricsCheck(ctx, p.ID, problem)
		})
	}
	checks.Wait()
	return errors.Join(errs...)
}

func (f *Fleet) checkAgent(ctx context.Context, p clusters.Place) error {
	src, _, err := f.metricsOf(ctx, nil, p, false, nil)
	if err != nil {
		return err
	}
	return src.CheckConnection(ctx)
}

const checkStep = 5 * time.Minute

// checkCentral also finds out whether the metrics have anything of the cluster. They
// answer without an error when the label is wrong.
func (f *Fleet) checkCentral(ctx context.Context, p clusters.Place) error {
	atelier, err := f.Own.Atelier(ctx)
	if err != nil {
		return err
	}
	src, label, err := f.metricsOf(ctx, atelier, p, false, nil)
	if err != nil {
		return err
	}
	if err := src.CheckConnection(ctx); err != nil {
		return err
	}
	reader, ok := src.(metrics.FleetReader)
	if !ok {
		return nil
	}
	end := f.Now().Truncate(checkStep)
	q := metrics.FleetQuery{Start: end.Add(-2 * checkStep), End: end, Step: checkStep}
	if label != "" {
		q.Clusters = []string{label}
	}
	series, err := reader.GetFleetSeries(ctx, q)
	if err != nil {
		return err
	}
	for _, e := range series.Errors {
		if e.Series == metrics.FleetUsage {
			return e
		}
	}
	if slices.ContainsFunc(slices.Concat(series.CPU.Usage, series.Memory.Usage), func(v *float64) bool { return v != nil }) {
		return nil
	}
	if label == "" {
		return errors.New("the central metrics have no usage of containers")
	}
	return fmt.Errorf("the central metrics have no usage of containers with the value %q of the label or attribute %s: "+
		"check the metrics label of the cluster", label, factory.ClusterLabel(atelier))
}

// asText leaves out what the database can't store.
func asText(s string) string { return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "") }
