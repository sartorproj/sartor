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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/nodes"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

// FixFor names what a fix is for: a Tailoring, or what is used instead of one, and the
// containers of its workload that ran short.
type FixFor struct {
	Home  string               `json:"home"`
	Key   types.NamespacedName `json:"key"`
	Short []engine.Short       `json:"short"`
}

// Fix is more memory or cpu for containers that ran short.
type Fix struct {
	*engine.Raised
	Basis *engine.Basis
	// Live is another one after every change of the workload that matters for its pods, and
	// empty when only the metrics tell about it.
	Live string
	// PullRequest is the open one of the workload, or nil.
	PullRequest *autoscalingv1alpha1.ChangeRecord
}

// ErrFixChanged means that the workload isn't what a fix was made for any more.
var ErrFixChanged = errors.New("the workload was changed since the fix was calculated")

// FixTarget returns for whom a workload is analyzed. A *engine.NoRaise says why there is
// nothing that a fix could be made with.
func (f *Fleet) FixTarget(ctx context.Context, w history.Workload, containers []string) (home string, key types.NamespacedName, err error) {
	all, err := f.Tailorings(ctx, access.Exactly([]string{w.Cluster}))
	if err != nil {
		return "", key, err
	}
	service.ForgetOtherTargets(all)
	all = slices.DeleteFunc(all, func(t autoscalingv1alpha1.Tailoring) bool {
		of := workloadOf(&t, store.ClusterOf(&t))
		return of.Cluster != w.Cluster || of.Namespace != w.Namespace || of.Group != w.Group || of.Kind != w.Kind || of.Name != w.Name
	})
	slices.SortStableFunc(all, func(a, b autoscalingv1alpha1.Tailoring) int {
		if Before(&a, store.ClusterOf(&a), &b, store.ClusterOf(&b)) {
			return -1
		}
		return 1
	})
	// The first one of each component writes for it.
	seen := map[string]bool{}
	all = slices.DeleteFunc(all, func(t autoscalingv1alpha1.Tailoring) bool {
		c := t.TargetIdentity().Component
		again := seen[c]
		seen[c] = true
		return again
	})
	if len(all) > 1 {
		all = slices.DeleteFunc(all, func(t autoscalingv1alpha1.Tailoring) bool {
			a := t.Status.LastAnalysis
			return a == nil || !slices.ContainsFunc(a.Containers, func(c autoscalingv1alpha1.ContainerRecommendation) bool {
				return slices.Contains(containers, c.Name)
			})
		})
		if len(all) != 1 {
			return "", key, &engine.NoRaise{Reason: engine.ReasonNotAnalyzed, Message: "The workload has several components, and it isn't known which of them ran short"}
		}
	}
	if len(all) == 0 {
		return "", key, &engine.NoRaise{Reason: engine.ReasonNotAnalyzed, Message: "Sartor doesn't analyze the workload"}
	}
	return store.ClusterOf(&all[0]), client.ObjectKeyFromObject(&all[0]), nil
}

// AnalyzeFix calculates a fix now. It saves nothing and doesn't ask Git. unavailable is
// true when a *engine.NoRaise is about something that can be over soon.
func (f *Fleet) AnalyzeFix(ctx context.Context, x FixFor) (fix *Fix, unavailable bool, err error) {
	home, err := f.home(ctx, x.Home)
	if err != nil {
		return nil, false, err
	}
	run, t, err := f.prepare(ctx, home, x.Key, nil)
	if err != nil {
		return nil, false, err
	}
	if i := slices.IndexFunc(x.Short, func(s engine.Short) bool { return !slices.Contains(t.Spec.ExcludeContainers, s.Container) }); i < 0 && len(x.Short) > 0 {
		return nil, false, &engine.NoRaise{Reason: engine.ReasonExcluded, Message: "The container " + x.Short[0].Container + " is excluded, so Sartor doesn't change it"}
	}
	run.engine.GitLog = nil
	object, err := run.target(ctx, t)
	if err != nil {
		return nil, true, &engine.NoRaise{Reason: engine.ReasonTargetNotFound, Message: "Sartor can't see the workload: " + err.Error()}
	}
	log := f.Log.WithValues("cluster", home.Name)
	basis, atelier, unavailable, err := run.engine.AnalyzeForRaise(ctx, t, log)
	if interrupted := run.interrupted.err(); interrupted != nil {
		return nil, true, interrupted
	}
	if err != nil {
		return nil, unavailable, err
	}
	raised, err := run.engine.PlanRaise(ctx, t, atelier, basis, x.Short, "", log)
	if err != nil {
		return nil, false, err
	}
	if raised.Blocked == nil && !f.WriteToGit {
		raised.Blocked = &engine.Blocked{Reason: "RecommendOnly", Message: "This server only recommends: it was started without --enable-git-writeback"}
	}
	fix = &Fix{Raised: raised, Basis: basis, Live: liveOf(object)}
	if t.Status.PRState == autoscalingv1alpha1.PRStateOpen {
		if i := slices.IndexFunc(t.Status.Changes, func(c autoscalingv1alpha1.ChangeRecord) bool { return c.PRUrl == t.Status.PRUrl }); i >= 0 {
			fix.PullRequest = &t.Status.Changes[i]
		}
	}
	return fix, false, run.checkNodes(ctx, raised)
}

// Written is what became of a fix.
type Written struct {
	Result *writeback.Result
	// Change is the id of the change, and Wait what it waits for without a pull request.
	Change string
	Wait   *history.Wait
}

// WriteFix sends the fix to Git that basis was made for. check sees what would be written
// now and the last analysis, and can refuse it, while nobody else writes for the workload.
func (f *Fleet) WriteFix(ctx context.Context, x FixFor, basis *engine.Basis, live, why string, check func(context.Context, *engine.Raised, *autoscalingv1alpha1.AnalysisResult) error) (*Written, error) {
	for attempt := 1; ; attempt++ {
		out, err := f.writeFix(ctx, x, basis, live, why, check)
		// Git had a pull request that wasn't known here, and it is now.
		if found := (foundError{}); errors.As(err, &found) && attempt < 3 {
			continue
		}
		return out, err
	}
}

func (f *Fleet) writeFix(
	ctx context.Context, x FixFor, basis *engine.Basis, live, why string, check func(context.Context, *engine.Raised, *autoscalingv1alpha1.AnalysisResult) error,
) (*Written, error) {
	home, err := f.home(ctx, x.Home)
	if err != nil {
		return nil, err
	}
	out := &Written{}
	err = f.withEngine(ctx, x.Home, x.Key, true, func(ctx context.Context, w *service.Writing) error {
		t := w.Tailoring
		log, _ := w.Engine.GitLog.(watchedLog)
		if live != "" {
			object, err := (&analysis{engine: w.Engine}).target(ctx, t)
			if err != nil {
				return err
			}
			if liveOf(object) != live {
				return ErrFixChanged
			}
		}
		last := t.Status.DeepCopy()
		// What is found out about pull requests is saved, and the analysis of the fix isn't.
		restore := func() {
			t.Status.LastAnalysis, t.Status.Scaling, t.Status.Autoscalers = last.LastAnalysis, last.Scaling, last.Autoscalers
			t.Status.ObservedTarget, t.Status.ProfileRecommendation = last.ObservedTarget, last.ProfileRecommendation
		}
		defer restore()
		raised, err := w.Engine.PlanRaise(ctx, t, w.Atelier, basis, x.Short, why, f.Log)
		if err != nil {
			return err
		}
		if err := check(ctx, raised, last.LastAnalysis); err != nil {
			return err
		}
		if raised.Blocked != nil {
			return &engine.NotAllowedError{Blocked: *raised.Blocked}
		}
		out.Result, err = w.Engine.WriteRaise(ctx, t, w.Atelier, raised.Request, func(change func(*autoscalingv1alpha1.Tailoring)) error {
			return w.Save(ctx, x.Key, change)
		})
		if log.gitLog != nil {
			// The next analysis isn't earlier for that: it would replace the fix.
			log.resume = time.Time{}
			out.Wait = log.wait
		}
		return err
	})
	switch {
	case out.Result != nil && out.Result.PR != nil:
		out.Wait = nil
		out.Change, err = f.changeOf(ctx, x, out.Result, err)
	case out.Wait != nil:
		p, failed := history.ProposalOf(ctx, f.DB, history.JobRef{Kind: analysisKind, Key: keyOf(home.ID, x.Key)})
		// While Git doesn't say what became of an earlier change, that one stays instead.
		if by := actor.From(ctx); p != nil && p.RequestedBy != nil && p.RequestedBy.Kind == by.Kind && p.RequestedBy.ID == by.ID {
			out.Change = p.ID
		}
		err = errors.Join(err, failed)
	}
	return out, err
}

// changeOf returns the id of the change with the pull request of a result.
func (f *Fleet) changeOf(ctx context.Context, x FixFor, result *writeback.Result, err error) (string, error) {
	if err != nil {
		return result.ChangeID, err
	}
	home, err := f.home(ctx, x.Home)
	if err != nil {
		return "", err
	}
	run := &analysis{fleet: f, place: *home}
	own, err := run.open(ctx, home.ID)
	if err != nil {
		return "", err
	}
	t, err := NewStore(f.DB, home.ID, own, f.Own).Tailoring(ctx, x.Key)
	if err != nil {
		return "", err
	}
	for _, c := range t.Status.Changes {
		if c.PRUrl == result.PR.URL {
			return c.ID, nil
		}
	}
	return result.ChangeID, nil
}

// ProposalFor returns the change of a Tailoring that has no pull request yet, or nil.
func (f *Fleet) ProposalFor(ctx context.Context, x FixFor) (*history.Proposal, error) {
	home, err := f.home(ctx, x.Home)
	if err != nil {
		return nil, err
	}
	return history.ProposalOf(ctx, f.DB, history.JobRef{Kind: analysisKind, Key: keyOf(home.ID, x.Key)})
}

func (f *Fleet) home(ctx context.Context, name string) (*clusters.Place, error) {
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(places, func(p clusters.Place) bool { return p.Name == name })
	if i < 0 || places[i].Controller {
		return nil, ErrController // The cluster of the server is one without an agent.
	}
	return &places[i], nil
}

// liveOf is a hash of what the pods of a workload are made from.
func liveOf(o metav1.Object) string {
	u, ok := o.(*unstructured.Unstructured)
	if !ok || u == nil {
		return ""
	}
	spec, found, err := unstructured.NestedMap(u.Object, "spec")
	if !found || err != nil {
		return ""
	}
	delete(spec, "replicas")
	unstructured.RemoveNestedField(spec, "template", "metadata") // Restarts are only there.
	data, err := json.Marshal(spec)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

// checkNodes returns a *engine.NoRaise when a container would need more than any node has.
func (a *analysis) checkNodes(ctx context.Context, r *engine.Raised) error {
	snapshot, err := a.fleet.Clusters.Nodes(ctx, a.place.Name)
	if err != nil || snapshot == nil {
		return err
	}
	facts, err := nodes.Decode(snapshot.Data)
	if err != nil {
		return err
	}
	largest := map[string]int64{}
	for _, n := range facts.GetNodes() {
		if n.GetUnknown() || n.GetDeleting() || !n.GetReady() {
			continue
		}
		for name, v := range n.GetAllocatable() {
			largest[name] = max(largest[name], v)
		}
	}
	for _, c := range r.After {
		for _, v := range []struct {
			name, what string
			values     []*resource.Quantity
			show       func(int64) *resource.Quantity
			amount     func(*resource.Quantity) int64
		}{
			{"memory", "memory", quantities(&c, func(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity { return v.Memory }),
				func(n int64) *resource.Quantity { return resource.NewQuantity(n>>20<<20, resource.BinarySI) }, (*resource.Quantity).Value},
			{"cpu", "CPU", quantities(&c, func(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity { return v.CPU }),
				func(n int64) *resource.Quantity { return resource.NewMilliQuantity(n, resource.DecimalSI) }, (*resource.Quantity).MilliValue},
		} {
			for _, q := range v.values {
				if most := largest[v.name]; most > 0 && v.amount(q) > most {
					return &engine.NoRaise{Reason: "NodeTooSmall", Message: fmt.Sprintf(
						"The container %s would need %s of %s, and the largest node has only %s for pods", c.Name, strings.TrimSpace(q.String()), v.what, v.show(most))}
				}
			}
		}
	}
	return nil
}

func quantities(c *autoscalingv1alpha1.ContainerResourcesRecord, of func(*autoscalingv1alpha1.ResourceValues) *resource.Quantity) (out []*resource.Quantity) {
	for _, v := range []*autoscalingv1alpha1.ResourceValues{c.Requests, c.Limits} {
		if v == nil {
			continue
		}
		if q := of(v); q != nil {
			out = append(out, q)
		}
	}
	return out
}
