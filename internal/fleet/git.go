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
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	trackingKind = "track-pull-request"

	trackingWorkers    = 4
	trackingPerCluster = 2
	// trackingTimeout is for a pull request and the earlier ones of the same Tailoring.
	trackingTimeout = 5 * time.Minute

	// resumeSpread is how long after a rate limit the last Tailoring goes on. All at
	// once could reach it again.
	resumeSpread = 5 * time.Minute
)

// gitPause is an engine.GitPause of all servers for one Git provider.
type gitPause struct {
	db                *database.DB
	provider, baseURL string
}

func (f *Fleet) pauseOf(atelier *autoscalingv1alpha1.Atelier) gitPause {
	gp := atelier.Spec.GitProvider
	return gitPause{db: f.DB, provider: string(gp.Type), baseURL: gp.BaseURL}
}

// Until implements engine.GitPause.
func (p gitPause) Until(ctx context.Context) (until time.Time, err error) {
	err = p.db.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&until) },
		"SELECT paused_until FROM git_provider_state WHERE provider = $1 AND base_url = $2", p.provider, p.baseURL)
	return until, err
}

// Pause implements engine.GitPause.
func (p gitPause) Pause(ctx context.Context, until time.Time, why error) error {
	_, err := p.db.Exec(ctx, `INSERT INTO git_provider_state AS old (provider, base_url, paused_until, reason) VALUES ($1, $2, $3, $4)
		ON CONFLICT (provider, base_url) DO UPDATE SET paused_until = excluded.paused_until, reason = excluded.reason
		WHERE old.paused_until < excluded.paused_until`, p.provider, p.baseURL, until, why.Error())
	return err
}

// resumeAt returns when t goes on after a pause that ends at until.
func (f *Fleet) resumeAt(t *autoscalingv1alpha1.Tailoring, until time.Time) time.Time {
	offset := engine.SpreadOffset
	if f.Jitter != nil {
		offset = f.Jitter
	}
	return until.Add(time.Duration(offset(t) * float64(resumeSpread)))
}

// pausedUntil returns when Git can be asked again if err is about its rate limit. When it
// is an answer of the provider, all servers wait from now on.
func (f *Fleet) pausedUntil(ctx context.Context, results *Store, pause gitPause, err error) (until time.Time, ok bool) {
	var paused *engine.PausedError
	var limited *provider.RateLimitError
	switch {
	case errors.As(err, &paused):
		return paused.Until, true
	case !errors.As(err, &limited):
		return time.Time{}, false
	}
	until = f.tracker(results, pause).PauseUntil(limited.ResetAt)
	if err := pause.Pause(ctx, until, limited); err != nil {
		f.Log.Error(err, "Could not tell the other servers about the rate limit of the Git provider")
	} else if longer, err := pause.Until(ctx); err == nil && longer.After(until) {
		until = longer // Another answer asked for more.
	}
	return until, true
}

func (f *Fleet) tracker(results *Store, pause engine.GitPause) *engine.PullRequestTracker {
	return &engine.PullRequestTracker{
		Store: results, Secrets: f.Kubernetes, ControllerNamespace: f.Namespace, NewGitProvider: f.NewGitProvider,
		CheckInterval: f.PRCheckInterval, Pause: pause, Now: f.Now,
	}
}

// gitLog is the engine.GitLog of one Tailoring. It makes sure that this server is
// still the one that may write, which also needs the database, and keeps what is
// proposed until there is a pull request.
type gitLog struct {
	fleet   *Fleet
	results *Store
	job     history.JobRef
	// home is the cluster of the Tailoring, and target that of the workload.
	home, target string
	// secure is the cluster whose agent keeps a mark before a write, or empty.
	secure string
	// shared is that of engine.Comparison.
	shared bool
	// again decides once more, because a policy can change during an analysis.
	again func(context.Context) (*engine.Decided, error)
	pause gitPause
	// rules are what the values were calculated with.
	rules policies.Rules
	// approved is true when only what somebody approved is written, and not the last analysis.
	approved bool
	// prState is that of the pull request at the last Begin.
	prState autoscalingv1alpha1.PRState
	// wait says why the proposal isn't written, if there is one. written is true when it
	// was, and undecided when the next analysis has to decide again.
	wait               *history.Wait
	written, undecided bool
	correction         bool
	// tailoring is that of the last Begin.
	tailoring *autoscalingv1alpha1.Tailoring
	// found is true while the pull request of the proposal is saved.
	found bool
	// unknown is why Git didn't say what became of the proposal, or nil. Until it does, the
	// proposal isn't given up, and Git is asked again at askAgain.
	unknown  error
	askAgain time.Time
	// resume is when a proposal that waits for a rate limit is tried again.
	resume time.Time

	// agent is true when the last Begin was for the agent of the cluster and not for Git, and
	// using is the approval that lets it begin.
	agent bool
	using *approval.Request
	// toGit is that of writeOptions.
	toGit bool
	// run is the analysis that this is for.
	run *analysis
}

// Begin implements engine.GitLog.
func (g *gitLog) Begin(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, req *writeback.Request, correction bool,
) (begun engine.Begun, err error) {
	g.wait, g.tailoring, g.resume, g.prState = nil, t, time.Time{}, t.Status.PRState
	g.written, g.undecided, g.correction = false, false, correction
	g.agent, g.using = req.Agent != nil, nil
	again := g.agent && g.approved // The agent can be asked for the same change again.
	if g.unknown != nil && !correction && !again && g.waitFor(g.unknown).Code != history.WaitRefused {
		return engine.Begun{}, g.unknown // The new proposal can be for another branch.
	}
	unavailable, err := g.unavailable(ctx)
	if err != nil {
		return engine.Begun{}, err
	}
	decided, err := g.again(ctx)
	if err != nil {
		return engine.Begun{}, err
	}
	if decided.Blocked != nil {
		return engine.Begun{}, &engine.NotAllowedError{Blocked: *decided.Blocked}
	}
	if (decided.Agent != nil) != g.agent {
		return engine.Begun{}, g.policiesChanged()
	}
	var gate gate
	err = g.results.inTx(ctx, func(tx pgx.Tx) error {
		gate, err = g.gate(ctx, tx, t, req, correction, decided.Atelier)
		return err
	})
	if err != nil {
		return engine.Begun{}, err
	}
	begun = gate.Begun
	if gate.stop != nil {
		return engine.Begun{}, g.stopped(ctx, t, *req, begun, gate.stop, unavailable)
	}
	if unavailable != "" {
		g.wait = &history.Wait{Code: history.WaitCluster, Message: unavailable}
		return engine.Begun{}, &engine.NotAllowedError{Blocked: engine.Blocked{
			Reason: "ClusterUnavailable", Message: nothing(g.agent) + ": " + unavailable,
		}}
	}
	if g.agent {
		return begun, g.beginWithAgent(ctx, t, *req, gate.approval)
	}
	until, err := g.pause.Until(ctx)
	if err != nil {
		return engine.Begun{}, err
	}
	if g.fleet.Now().Before(until) {
		return engine.Begun{}, &engine.PausedError{Until: until}
	}
	if err := g.compare(ctx, t, *req, begun); err != nil || gate.approval == nil {
		return begun, err
	}
	return begun, g.use(ctx, t, *req, gate.approval)
}

// nameOf returns the name of t, or none when the workload has no Tailoring.
func nameOf(t *autoscalingv1alpha1.Tailoring) types.NamespacedName {
	if store.WithoutTailoring(t) {
		return types.NamespacedName{}
	}
	return client.ObjectKeyFromObject(t)
}

// unavailable says why the cluster of the Tailoring can't be relied on. When the one
// of the workload is gone, the whole analysis is worth nothing, which is an error.
func (g *gitLog) unavailable(ctx context.Context) (string, error) {
	places, err := g.fleet.Clusters.Places(ctx)
	if err != nil {
		return "", err
	}
	usable := func(name string) bool {
		return slices.ContainsFunc(places, func(p clusters.Place) bool {
			return p.Name == name && p.Complete && p.Connected && !p.Controller
		})
	}
	agent := slices.ContainsFunc(places, func(p clusters.Place) bool { return p.Name == g.target })
	switch {
	case agent && !usable(g.target):
		return "", fmt.Errorf("the cluster %s went away during the analysis: %w", g.target, agents.ErrNotConnected)
	case !usable(g.home):
		return fmt.Sprintf("the agent of the cluster %s, which has the Tailoring, isn't connected or hasn't sent everything yet", g.home), nil
	}
	return "", nil
}

// Read implements engine.GitLog.
func (g *gitLog) Read(ctx context.Context, read func() error) error {
	until, err := g.pause.Until(ctx)
	if err != nil {
		return err
	}
	if g.fleet.Now().Before(until) {
		return &engine.PausedError{Until: until}
	}
	err = read()
	g.fleet.pausedUntil(ctx, g.results, g.pause, err)
	return err
}

// End implements engine.GitLog.
func (g *gitLog) End(ctx context.Context, err error) (again time.Time) {
	var (
		found   foundError
		refused *engine.NotAllowedError
	)
	if until, ok := g.fleet.pausedUntil(ctx, g.results, g.pause, err); ok {
		g.wait = &history.Wait{Code: history.WaitRateLimit, Message: err.Error(), Until: new(until.UTC())}
		g.resume = g.fleet.resumeAt(g.tailoring, until)
		return g.resume
	}
	switch {
	case err == nil:
		g.written = !g.correction
	case errors.As(err, &found):
		g.undecided = true
		return g.fleet.Now()
	case errors.As(err, &refused):
		if g.wait != nil && slices.Contains([]string{history.WaitApproval, history.WaitSignIn}, g.wait.Code) {
			g.wait.Message = refused.Message
		}
		if refused.Reason == engine.ReasonControllerPullRequest {
			g.wait = &history.Wait{Code: history.WaitController, Message: refused.Message}
		}
	default:
		g.wait = g.waitFor(err)
	}
	return again
}

// waitFor returns what a proposal waits for after err, an answer of Git or none.
func (g *gitLog) waitFor(err error) *history.Wait {
	var paused *engine.PausedError
	switch {
	case errors.As(err, &paused):
		return &history.Wait{Code: history.WaitRateLimit, Message: err.Error(), Until: new(paused.Until.UTC())}
	case errors.As(err, new(*unconfirmedError)):
		return &history.Wait{Code: history.WaitCluster, Message: err.Error()}
	case provider.Unavailable(err):
		return &history.Wait{Code: history.WaitUnavailable, Message: err.Error()}
	}
	return &history.Wait{Code: history.WaitRefused, Message: err.Error()}
}

// findUnfinished finds out whether there is a pull request for the proposal of an earlier
// analysis. The server can have been killed, or the answer of Git lost, after it was opened.
// That goes first, because this analysis may write nothing, or something else.
func (g *gitLog) findUnfinished(ctx context.Context, t *autoscalingv1alpha1.Tailoring) error {
	p, err := history.ProposalOf(ctx, g.fleet.DB, g.job)
	if err != nil || p == nil || p.Held {
		return err
	}
	if p.Record.Applied != nil {
		return g.findSent(ctx, t, p)
	}
	atelier, err := engine.GetAtelier(ctx, g.results)
	if err != nil {
		return client.IgnoreNotFound(err) // The analysis says what is missing.
	}
	pause := g.fleet.pauseOf(atelier)
	tracker := g.fleet.tracker(g.results, pause)
	p.Record.ID = p.ID
	write := engine.UnfinishedWrite{Cluster: g.target, Repository: p.Repository, Branch: p.Branch, Since: p.CreatedAt, Record: p.Record}
	if p.Record.Target != nil {
		write.Cluster = cmp.Or(p.Record.Target.Cluster, g.home)
	}
	found, err := tracker.FindUnfinished(ctx, t, write)
	if until, ok := g.fleet.pausedUntil(ctx, g.results, pause, err); ok {
		g.unknown, g.askAgain = &engine.PausedError{Until: until}, g.fleet.resumeAt(t, until)
		return nil
	}
	if errors.Is(err, database.ErrUnavailable) || ctx.Err() != nil {
		return cmp.Or(ctx.Err(), err)
	}
	if err != nil {
		g.unknown, g.askAgain = err, g.fleet.Now().Add(tracker.SlowInterval())
		return nil
	}
	if !found {
		return nil
	}
	if p.RequestedBy != nil {
		ctx = actor.Into(ctx, *p.RequestedBy)
	}
	g.found = true
	err = g.results.saveOnce(ctx, t, false)
	g.found = false
	if err != nil {
		return err
	}
	g.fleet.Log.Info("Found the pull request of a write whose end wasn't seen", "cluster", g.home, "namespace", t.Namespace, "name", t.Name, "pr", t.Status.PRUrl)
	return nil
}

// recorder returns what keeps the history of a Tailoring in the transaction that
// saves its status. g can be nil.
func (f *Fleet) recorder(cluster string, g *gitLog) func(context.Context, pgx.Tx, *autoscalingv1alpha1.Tailoring, bool) error {
	return func(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, analysis bool) error {
		by := new(actor.From(ctx))
		err := f.recordHistory(ctx, tx, t, cluster, func(tx pgx.Tx) error { return history.RecordTailoring(ctx, tx, t, cluster, by) })
		if err == nil {
			err = f.undoRegressed(ctx, tx, t, cluster)
		}
		if err != nil || g == nil {
			return err
		}
		if g.found {
			return history.Finish(ctx, tx, g.job)
		}
		if !analysis {
			return nil
		}
		return g.settle(ctx, tx, t)
	}
}

// settle says what became of the proposal, if there is one, after an analysis.
func (g *gitLog) settle(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring) error {
	switch {
	case g.undecided:
		return nil
	case g.wait != nil:
		return g.postpone(ctx, tx)
	case g.written:
		return g.finish(ctx, tx, t)
	case g.unknown != nil:
		return history.Postpone(ctx, tx, g.job, *g.waitFor(g.unknown))
	}
	reason := metav1.Condition{}
	if c := meta.FindStatusCondition(t.Status.Conditions, engine.ConditionTypeReady); c != nil {
		reason = *c
	}
	if kept, err := g.endRequest(ctx, tx, reason); err != nil || kept {
		return err
	}
	return history.Withdraw(ctx, tx, g.job, reason.Message)
}

func (f *Fleet) recordHistory(
	ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, cluster string, record func(pgx.Tx) error,
) error {
	err := pgx.BeginFunc(ctx, tx, record)
	if database.Refused(err) {
		// The status is worth more than its history.
		f.Log.Error(err, "Could not record the history of a Tailoring", "cluster", cluster, "namespace", t.Namespace, "name", t.Name)
		err = nil
	}
	return err
}

// leftRecorder returns what does the same for what a controller has left. Who asked
// for its changes isn't known.
func (f *Fleet) leftRecorder(cluster string) func(context.Context, pgx.Tx, *autoscalingv1alpha1.Tailoring) error {
	return func(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring) error {
		return f.recordHistory(ctx, tx, t, cluster, func(tx pgx.Tx) error { return history.RecordLeft(ctx, tx, t, cluster) })
	}
}

// Unrecorded returns the Tailorings whose history isn't kept when their status is
// saved: those that a controller analyzes in the cluster the server runs in.
func (f *Fleet) Unrecorded(ctx context.Context) (list []autoscalingv1alpha1.Tailoring, err error) {
	_, _, own, err := f.known(ctx)
	if err != nil || own != 0 {
		return nil, err
	}
	all, err := f.Tailorings(ctx, access.Everything())
	return slices.DeleteFunc(all, func(t autoscalingv1alpha1.Tailoring) bool { return store.ClusterOf(&t) != f.Cluster }), err
}

func (f *Fleet) pullRequests() jobs.Pool {
	return jobs.Pool{
		Kind: jobs.Kind{
			Name: trackingKind, Every: cmp.Or(f.PRCheckInterval, engine.PRCheckInterval), Timeout: trackingTimeout, Run: f.trackPullRequest,
		},
		Workers: trackingWorkers, PerCluster: trackingPerCluster, Clusters: f.ours,
	}
}

// ours returns the clusters without a controller. What became of a pull request can
// also be found out while the agent is away.
func (f *Fleet) ours(ctx context.Context) (ids []int64, err error) {
	places, err := f.Clusters.Places(ctx)
	for _, p := range places {
		if !p.Controller {
			ids = append(ids, p.ID)
		}
	}
	return ids, err
}

// trackPullRequest finds out what became of the pull request of one Tailoring.
func (f *Fleet) trackPullRequest(ctx context.Context, lease *jobs.Lease) error {
	home, key, err := f.homeOf(ctx, lease)
	if err != nil || home == nil {
		return err
	}
	results := NewStore(f.DB, home.ID, nil, f.Own)
	results.inTx, results.record = lease.InTx, f.recorder(home.Name, nil)
	results.recordLeft = f.leftRecorder(home.Name)
	log := f.Log.WithValues("cluster", home.Name, "namespace", key.Namespace, "name", key.Name)
	if restored, err := f.restored(ctx, home.ID, key); err != nil || restored && home.LeftoverUnread {
		lease.RunAgainIn(checkEvery)
		return err
	} else if restored {
		if err := results.takeOver(ctx, key); err != nil {
			return err
		}
		again, err := f.compareRestored(ctx, results, home, key, log)
		if !again.IsZero() {
			lease.RunAgainIn(again.Sub(f.Now()))
			return nil
		}
		if err != nil {
			return err
		}
	}
	t, err := results.Tailoring(ctx, key)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	atelier, err := engine.GetAtelier(ctx, results)
	if err != nil {
		return err
	}
	pause := f.pauseOf(atelier)
	tracker := f.tracker(results, pause)
	next, err := tracker.Check(ctx, t, log)
	if err != nil {
		return err
	}
	next = cmp.Or(next, tracker.SlowInterval())
	until, err := pause.Until(ctx)
	if err != nil {
		return err
	}
	if now := f.Now(); now.Before(until) && now.Add(next).Before(until.Add(resumeSpread)) {
		next = f.resumeAt(t, until).Sub(now)
	}
	lease.RunAgainIn(next)
	return nil
}

// homeOf returns the cluster of the Tailoring a job is about, and its name there. It
// returns nil when the cluster was removed, or a controller has started there.
func (f *Fleet) homeOf(ctx context.Context, lease *jobs.Lease) (*clusters.Place, types.NamespacedName, error) {
	id, key, err := parseKey(lease.Key)
	if err != nil {
		return nil, key, err
	}
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return nil, key, err
	}
	i := slices.IndexFunc(places, func(p clusters.Place) bool { return p.ID == id && !p.Controller })
	if i < 0 {
		return nil, key, nil
	}
	return &places[i], key, nil
}

// tracked is what Store keeps to know which pull requests have to be checked. It
// changes when one should be checked at once.
func tracked(t *autoscalingv1alpha1.Tailoring) string {
	unpaused := *t
	unpaused.Spec.Paused = false // The query for the jobs looks at that.
	if !engine.NeedsPullRequestCheck(&unpaused) {
		return ""
	}
	text, _ := json.Marshal([]any{t.Status.PRNumber, t.Status.PRUrl, t.Status.PRState})
	return string(text)
}
