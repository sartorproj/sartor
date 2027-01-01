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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	podresource "k8s.io/component-helpers/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/nodes"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/workload"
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
	// Raising has the values that Git doesn't have yet. It is nil when Git can't be asked now.
	Raising *[]autoscalingv1alpha1.ContainerResourcesRecord
	// GitError is why Raising isn't known.
	GitError error
	// Refused is why Git can't get the fix until somebody changes something there, or "".
	Refused string
	// Lowered are the values that the open pull request has below those in Git, and SetBack what the
	// fix makes of them. They are empty while that only lowers what is running too.
	Lowered []string
	SetBack []autoscalingv1alpha1.ContainerResourcesRecord
}

// readTimeout is how long a fix waits for what Git has.
const readTimeout = 30 * time.Second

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

// AnalyzeFix calculates a fix now. It saves nothing, and only reads from Git. unavailable is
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
	if err := run.checkNodes(ctx, t, basis.Pod, raised); err != nil {
		return nil, false, err
	}
	if raised.Blocked == nil {
		if err = run.raising(ctx, atelier, fix, true); err != nil {
			if ctx.Err() == nil && run.git.refuses(err) {
				fix.Refused = err.Error()
				return fix, false, nil
			}
			log.Info("Could not read from Git what a fix for an alert changes there", "namespace", x.Key.Namespace, "name", x.Key.Name, "reason", redact.Text(err.Error()))
		}
	}
	return fix, false, ctx.Err()
}

// refuses tells whether err lasts until somebody changes something in Git or the settings for it.
// Kubernetes, which has the credentials, and the database can be away too.
func (g *gitLog) refuses(err error) bool {
	away := errors.Is(err, database.ErrUnavailable) || provider.RateLimited(err) ||
		apierrors.ReasonForError(err) != metav1.StatusReasonUnknown && !apierrors.IsNotFound(err)
	return !away && g.waitFor(err).Code == history.WaitRefused
}

// raising sets the values of fix that Git doesn't have yet. With check, it also looks at the open pull
// request, and returns an error when the values are known but can't be written.
func (a *analysis) raising(ctx context.Context, atelier *autoscalingv1alpha1.Atelier, fix *Fix, check bool) error {
	req := fix.Request
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	return a.git.Read(ctx, func() error {
		p, err := engine.NewGitProvider(ctx, a.fleet.Kubernetes, atelier, a.fleet.Namespace, a.fleet.watchedGit(func() string { return a.git.pause.check }))
		if err != nil {
			return err
		}
		updates, err := writeback.Raising(ctx, p, req)
		if err != nil {
			return err
		}
		_, written := engine.RecordsOf(updates, nil)
		if fix.Raising = &written; !check || len(updates) == 0 && fix.PullRequest == nil {
			return nil
		}
		low, err := writeback.Check(ctx, p, req)
		for _, v := range low {
			fix.Lowered = append(fix.Lowered, v.Lowered())
		}
		_, fix.SetBack = engine.RecordsOf(writeback.BackTo(low), nil)
		return err
	})
}

// Written is what became of a fix.
type Written struct {
	Result *writeback.Result
	// Change is the id of the change, and Wait what it waits for without a pull request.
	Change string
	Wait   *history.Wait
}

// WriteFix sends the fix to Git that basis was made for. check sees what would be written
// now, with what Git doesn't have yet if it can be asked, and the last analysis. It can refuse
// that, while nobody else writes for the workload. When it returns the GitError of the fix, the
// write waits for Git.
func (f *Fleet) WriteFix(ctx context.Context, x FixFor, basis *engine.Basis, live, why string, check func(context.Context, *Fix, *autoscalingv1alpha1.AnalysisResult) error) (*Written, error) {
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
	ctx context.Context, x FixFor, basis *engine.Basis, live, why string, check func(context.Context, *Fix, *autoscalingv1alpha1.AnalysisResult) error,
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
		// A basis can be from before the kills couldn't be read any more, but not from such an analysis.
		if a := t.Status.LastAnalysis; engine.KillsUnread(t) && !a.Timestamp.Before(&basis.Analysis.Timestamp) {
			return &engine.NotAllowedError{Blocked: engine.Blocked{Reason: engine.ReasonSignalsUnavailable, Message: engine.UnreadKills}}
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
		now := &Fix{Raised: raised, Basis: basis, Live: live}
		if raised.Blocked == nil && log.gitLog != nil {
			now.GitError = (&analysis{fleet: f, git: log.gitLog}).raising(ctx, w.Atelier, now, false)
		}
		if err := check(ctx, now, last.LastAnalysis); err != nil {
			if now.GitError != nil && errors.Is(err, now.GitError) {
				out.Wait = log.waitFor(err) // As if the write had failed.
			}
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

// liveOf is a hash of what the pods of a workload are made from, as far as the agent reports it.
// It leaves out images, commands, args and env.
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

// checkNodes returns a *engine.NoRaise when a container, or its pod as a whole, would need
// more than any node has. pod has the containers as they are now.
func (a *analysis) checkNodes(ctx context.Context, t *autoscalingv1alpha1.Tailoring, pod *corev1.PodSpec, r *engine.Raised) error {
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
	now, then := podRequests(pod, nil), podRequests(pod, r.After)
	for _, v := range []struct {
		name corev1.ResourceName
		what string
		of   func(*autoscalingv1alpha1.ResourceValues) *resource.Quantity
		show func(int64) *resource.Quantity
	}{
		{corev1.ResourceMemory, "memory", func(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity { return v.Memory },
			func(n int64) *resource.Quantity { return resource.NewQuantity(n>>20<<20, resource.BinarySI) }},
		{corev1.ResourceCPU, "CPU", func(v *autoscalingv1alpha1.ResourceValues) *resource.Quantity { return v.CPU },
			func(n int64) *resource.Quantity { return resource.NewMilliQuantity(n, resource.DecimalSI) }},
	} {
		most := largest[string(v.name)]
		if most <= 0 {
			continue
		}
		for _, c := range r.After {
			for _, q := range quantities(&c, v.of) {
				if amount(v.name, *q) > most {
					return &engine.NoRaise{Reason: "NodeTooSmall", Message: fmt.Sprintf(
						"The container %s would need %s of %s, and the largest node has only %s for pods", c.Name, strings.TrimSpace(q.String()), v.what, v.show(most))}
				}
			}
		}
		before, after := amount(v.name, now[v.name]), amount(v.name, then[v.name])
		if after <= before {
			continue
		}
		if whole := after + addedToPods(facts, t, string(v.name), before); whole > most {
			return &engine.NoRaise{Reason: "NodeTooSmall", Message: fmt.Sprintf(
				"A pod would need %s of %s with all its containers, and the largest node has only %s for pods", v.show(whole), v.what, v.show(most))}
		}
	}
	return nil
}

// amount returns q in the units of Node.allocatable.
func amount(name corev1.ResourceName, q resource.Quantity) int64 {
	if name == corev1.ResourceCPU {
		return q.MilliValue()
	}
	return q.Value()
}

// podRequests returns what Kubernetes reserves on a node for a pod, with the raised values.
func podRequests(spec *corev1.PodSpec, raised []autoscalingv1alpha1.ContainerResourcesRecord) corev1.ResourceList {
	pod := &corev1.Pod{Spec: *spec.DeepCopy()}
	for _, list := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for i := range list {
			c := &list[i].Resources
			set := func(to *corev1.ResourceList, v *autoscalingv1alpha1.ResourceValues) {
				if *to == nil {
					*to = corev1.ResourceList{}
				}
				if v != nil && v.CPU != nil {
					(*to)[corev1.ResourceCPU] = *v.CPU
				}
				if v != nil && v.Memory != nil {
					(*to)[corev1.ResourceMemory] = *v.Memory
				}
			}
			var more autoscalingv1alpha1.ResourceRequirements
			if at := slices.IndexFunc(raised, func(r autoscalingv1alpha1.ContainerResourcesRecord) bool { return r.Name == list[i].Name }); at >= 0 {
				more = raised[at].ResourceRequirements
			}
			set(&c.Requests, more.Requests)
			set(&c.Limits, more.Limits)
			// A limit without a request is the request as well.
			for name, limit := range c.Limits {
				if _, ok := c.Requests[name]; !ok {
					c.Requests[name] = limit
				}
			}
		}
	}
	return podresource.PodRequests(pod, podresource.PodResourcesOptions{})
}

// addedToPods returns how much more the pods of the workload request than their template
// says: the overhead of a RuntimeClass, and containers that something injects. It is the
// least of all pods, because some can still be from an older template.
func addedToPods(facts *agentv1.NodeFacts, t *autoscalingv1alpha1.Tailoring, name string, template int64) int64 {
	added := int64(-1)
	of := workload.MetricsOf(t)
	for _, p := range facts.GetPods() {
		owner, shape := int(p.GetOwner()), int(p.GetShape())
		if p.GetNamespace() != t.Namespace || p.GetDeleted() != 0 || owner < 1 || owner > len(facts.GetOwners()) || shape < 1 || shape > len(facts.GetShapes()) {
			continue
		}
		if o := facts.GetOwners()[owner-1]; o.GetWorkloadKind() != of.Kind || !slices.Contains(of.Names(), o.GetWorkloadName()) {
			continue
		}
		more := max(0, facts.GetShapes()[shape-1].GetRequests()[name]-template)
		if added < 0 || more < added {
			added = more
		}
	}
	return max(0, added)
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
