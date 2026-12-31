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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	trackingKind = "track-pull-request"

	trackingWorkers    = 4
	trackingPerCluster = 2
	// trackingTimeout is for a pull request and the earlier ones of the same Tailoring.
	trackingTimeout = 5 * time.Minute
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
	// wait says why the proposal isn't written, if there is one. written is true when it
	// was, and undecided when the next analysis has to decide again.
	wait               *history.Wait
	written, undecided bool
	correction         bool
}

// Begin implements engine.GitLog.
func (g *gitLog) Begin(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, req writeback.Request, correction bool,
) (begun engine.Begun, err error) {
	g.wait, g.written, g.undecided, g.correction = nil, false, false, correction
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
	err = g.results.inTx(ctx, func(tx pgx.Tx) error {
		if correction {
			return nil
		}
		begun.ChangeID, begun.Unfinished, err = history.Propose(ctx, tx, g.job, history.Change{
			Workload: history.In(g.home, req.Workload), Record: engine.ProposedChange(req, g.fleet.Now()),
			Tailoring: nameOf(t), TailoringCluster: g.home,
		}, req.Repository, req.Branch)
		return err
	})
	if err != nil {
		return engine.Begun{}, err
	}
	if unavailable != "" {
		g.wait = &history.Wait{Code: history.WaitCluster, Message: unavailable}
		return engine.Begun{}, &engine.NotAllowedError{Blocked: engine.Blocked{
			Reason: "ClusterUnavailable", Message: "Recommendations calculated but nothing written to Git: " + unavailable,
		}}
	}
	until, err := g.pause.Until(ctx)
	if err != nil {
		return engine.Begun{}, err
	}
	if g.fleet.Now().Before(until) {
		return engine.Begun{}, &provider.RateLimitError{ResetAt: until, Err: errors.New("waiting until the Git provider accepts requests again")}
	}
	return begun, g.compare(ctx, t, req, begun)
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

// End implements engine.GitLog.
func (g *gitLog) End(ctx context.Context, err error) (again time.Time) {
	var (
		found   foundError
		refused *engine.NotAllowedError
		limited *provider.RateLimitError
	)
	switch {
	case err == nil:
		g.written = !g.correction
	case errors.As(err, &found):
		g.undecided = true
		return g.fleet.Now()
	case errors.As(err, &refused):
		if refused.Reason == engine.ReasonControllerPullRequest {
			g.wait = &history.Wait{Code: history.WaitController, Message: refused.Message}
		}
	case errors.As(err, &limited):
		again = g.fleet.tracker(g.results, g.pause).PauseUntil(limited.ResetAt)
		if err := g.pause.Pause(ctx, again, limited); err != nil {
			g.fleet.Log.Error(err, "Could not tell the other servers about the rate limit of the Git provider")
		}
		g.wait = &history.Wait{Code: history.WaitRateLimit, Message: err.Error(), Until: new(again.UTC())}
	case provider.Unavailable(err):
		g.wait = &history.Wait{Code: history.WaitUnavailable, Message: err.Error()}
	default:
		g.wait = &history.Wait{Code: history.WaitRefused, Message: err.Error()}
	}
	return again
}

// recorder returns what keeps the history of a Tailoring in the transaction that
// saves its status. g can be nil.
func (f *Fleet) recorder(cluster string, g *gitLog) func(context.Context, pgx.Tx, *autoscalingv1alpha1.Tailoring, bool) error {
	return func(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, analysis bool) error {
		err := f.recordHistory(ctx, tx, t, cluster, new(actor.From(ctx)))
		if err != nil || !analysis || g == nil {
			return err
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
		return history.Postpone(ctx, tx, g.job, *g.wait)
	case g.written:
		return history.Finish(ctx, tx, g.job)
	}
	reason := ""
	if c := meta.FindStatusCondition(t.Status.Conditions, engine.ConditionTypeReady); c != nil {
		reason = c.Message
	}
	return history.Withdraw(ctx, tx, g.job, reason)
}

func (f *Fleet) recordHistory(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, cluster string, by *actor.Actor) error {
	err := pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error { return history.RecordTailoring(ctx, tx, t, cluster, by) })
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
		return f.recordHistory(ctx, tx, t, cluster, nil)
	}
}

// Unrecorded returns the Tailorings whose history isn't kept when their status is
// saved: those that a controller analyzes in the cluster the server runs in.
func (f *Fleet) Unrecorded(ctx context.Context) (list []autoscalingv1alpha1.Tailoring, err error) {
	_, _, own, err := f.known(ctx)
	if err != nil || own != 0 {
		return nil, err
	}
	all, err := f.Tailorings(ctx)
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
		var limited *provider.RateLimitError
		err := f.compareRestored(ctx, results, home, key, log)
		if errors.As(err, &limited) {
			lease.RunAgainIn(cmp.Or(f.PRCheckInterval, engine.PRCheckInterval))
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
	tracker := f.tracker(results, f.pauseOf(atelier))
	next, err := tracker.Check(ctx, t, log)
	if err != nil {
		return err
	}
	lease.RunAgainIn(cmp.Or(next, tracker.SlowInterval()))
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
