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

	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/recommender"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
	"github.com/sartorproj/sartor/internal/store"
)

// decide returns what the policies and the override of its workload make of t, a
// Tailoring in the cluster home, and which they are. git is nil when nothing is written.
func (f *Fleet) decide(
	ctx context.Context, from store.Store, objects client.Reader, home string,
	t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, object metav1.Object, git *gitLog,
) (*engine.Decided, policies.Rules, error) {
	var rules policies.Rules
	in, known, err := f.policyInput(ctx, from, objects, home, t, atelier, object)
	if err != nil {
		return nil, rules, err
	}
	without := store.WithoutTailoring(t)

	matching := policies.Matching(in.Policies, in.Workload)
	rules = policies.RulesOf(matching, in.Override)
	in.PullRequestOpen = PullRequestOpen(t) || git != nil && git.toGit
	resolved := policies.Resolve(in)
	if resolved.Agent && git != nil {
		if in.PullRequestOpen, err = git.askedForGit(ctx, rules); err != nil {
			return nil, rules, err
		}
		if in.PullRequestOpen {
			resolved = policies.Resolve(in)
		}
	}
	if resolved.Automatic {
		place, err := f.placeOf(ctx, in.Workload.Cluster)
		if err != nil {
			return nil, rules, err
		}
		if InGitInstead(&resolved, place, in.Workload, engine.AutomaticFailed(&t.Status)) {
			in.PullRequestOpen = true
			resolved = policies.Resolve(in)
		}
	}
	terms := policies.ApprovalFor(matching, in.Override, resolved.Agent)
	d := &engine.Decided{
		Spec: *t.Spec.DeepCopy(), Atelier: atelier.DeepCopy(), Forecast: resolved.Forecast(), NeedsApproval: terms != nil && !terms.Automatic,
	}
	decided := resolved.Decided()
	settle(d, decided)
	if without {
		d.Sizing = &engine.Sizing{Strategy: strategy.StrategyNamePercentile}
		if decided.Strategy != nil {
			d.Sizing = &engine.Sizing{Strategy: *decided.Strategy, Parameters: decided.StrategyParameters}
		}
		d.Spec.WriteBack = policies.WriteBack{}
		if resolved.WriteBack != nil {
			d.Spec.WriteBack = *resolved.WriteBack
		}
	}
	if g := resolved.Limits(); g != nil {
		d.Rails = &engine.Rails{
			SafetyRails:      recommender.SafetyRails{MinCPU: g.MinCPU, MinMemory: g.MinMemory, MaxCPU: g.MaxCPU, MaxMemory: g.MaxMemory},
			MaxChangePercent: g.MaxChangePercent,
		}
	}
	for _, p := range resolved.Policies {
		d.Policies = append(d.Policies, p.Name)
	}
	blocks := resolved.Blocks
	if resolved.Agent {
		more, err := f.forAgent(ctx, d, objects, in.Workload, object, matching, in.Override, terms)
		if err != nil {
			return nil, rules, err
		}
		blocks = append(blocks, more...)
	} else if d.Template, err = replacedTemplate(ctx, objects, in.Workload, object); err != nil {
		return nil, rules, err
	}
	d.Blocked = blockedBy(blocks, without, resolved.Agent)
	if d.Blocked == nil && f.WriteToGit && !known {
		d.Blocked = &engine.Blocked{Reason: "NamespaceUnknown", Message: fmt.Sprintf(
			"%s: the agent doesn't say whether the namespace %s has the annotation %s. "+
				"Update the agent and its permissions", nothing(resolved.Agent), in.Workload.Namespace, policies.AnnotationWriteBack)}
	}
	if d.SupersededBy, err = f.supersededBy(ctx, home, t); d.SupersededBy != "" && d.Blocked == nil {
		d.Blocked = &engine.Blocked{Reason: engine.ReasonSuperseded, Message: d.SupersededBy}
	}
	return d, rules, err
}

// policyInput returns what the policies and the override of the workload of t are resolved
// from, and whether the annotations of its namespace are known.
func (f *Fleet) policyInput(
	ctx context.Context, from store.Store, objects client.Reader, home string,
	t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier, object metav1.Object,
) (in policies.Input, known bool, err error) {
	in = policies.Input{Workload: workloadOf(t, home), Atelier: atelier}
	if object != nil {
		in.Annotations = object.GetAnnotations()
	}
	if in.NamespaceAnnotations, known, err = annotationsOfNamespace(ctx, objects, in.Workload.Namespace); err != nil {
		return in, false, err
	}
	if !store.WithoutTailoring(t) {
		in.Tailoring, in.TailoringCluster = t, home
		ref := t.Spec.FitProfileRef
		profile, err := from.FitProfile(ctx, types.NamespacedName{Namespace: cmp.Or(ref.Namespace, t.Namespace), Name: ref.Name})
		switch {
		case err == nil:
			in.FitProfile = profile
		case !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err):
			return in, false, fmt.Errorf("reading the Fit Profile: %w", err)
		}
	}
	if in.Policies, err = f.policies.All(ctx); err != nil {
		return in, false, err
	}
	override, err := f.policies.Override(ctx, in.Workload)
	switch {
	case err == nil:
		in.Override = &override
	case !errors.Is(err, policies.ErrOverrideNotFound):
		return in, false, err
	}
	return in, known, nil
}

// annotationsOfNamespace also returns whether they are known. An old agent, or one
// with old permissions, doesn't send them. from is nil for a cluster without an
// agent, where nobody can tell.
func annotationsOfNamespace(ctx context.Context, from client.Reader, name string) (annotations map[string]string, known bool, err error) {
	if from == nil {
		return nil, true, nil
	}
	var ns corev1.Namespace
	err = from.Get(ctx, client.ObjectKey{Name: name}, &ns)
	switch {
	case err == nil:
		return ns.Annotations, true, nil
	case errors.Is(err, database.ErrUnavailable) || ctx.Err() != nil:
		return nil, false, err
	}
	return nil, false, nil
}

func workloadOf(t *autoscalingv1alpha1.Tailoring, home string) policies.Workload {
	w := t.TargetIdentity()
	w.Cluster = cmp.Or(w.Cluster, home)
	return w
}

// blockedBy returns the first block that the engine doesn't find itself. With a
// Tailoring it does that for a missing file.
func blockedBy(blocks []policies.Block, withoutTailoring, agent bool) *engine.Blocked {
	reasons := map[string]string{
		policies.BlockOptedOut: "OptedOut", policies.BlockPaused: "Paused", policies.BlockRecommendOnly: "RecommendOnly",
		policies.BlockGuardrailConflict: "GuardrailConflict", policies.BlockAgentCannotApply: "AgentCannotApply",
		policies.BlockKindNotSupported: "KindNotSupported", policies.BlockKubernetesTooOld: "KubernetesTooOld",
		policies.BlockRequesterUnknown: engine.ReasonRequesterUnknown,
	}
	if withoutTailoring {
		reasons[policies.BlockNoFile] = "NoFile"
	}
	for _, b := range blocks {
		if reason, ok := reasons[b.Code]; ok {
			return &engine.Blocked{Reason: reason, Message: nothing(agent) + ": " + b.Message}
		}
	}
	return nil
}

// nothing is the start of a message for the Ready condition.
func nothing(agent bool) string {
	if agent {
		return "Recommendations calculated but nothing applied"
	}
	return "Recommendations calculated but nothing written to Git"
}

// PullRequestOpen tells whether t has one.
func PullRequestOpen(t *autoscalingv1alpha1.Tailoring) bool {
	return t != nil && t.Status.PRNumber != 0 && t.Status.PRState == autoscalingv1alpha1.PRStateOpen
}

// settle writes s where the engine looks for it. In the Atelier it counts for what
// the Tailoring doesn't set.
func settle(d *engine.Decided, s policies.Settings) {
	if s.FitProfileMode != nil {
		d.Spec.FitProfileMode = *s.FitProfileMode
	}
	if s.FitProfileMinConfidence != nil {
		d.Spec.FitProfileMinConfidence = s.FitProfileMinConfidence
	}
	if s.ExcludeContainers != nil {
		d.Spec.ExcludeContainers = s.ExcludeContainers
	}
	if s.Autoscaling != (policies.Autoscaling{}) {
		if d.Spec.Autoscaling == nil {
			d.Spec.Autoscaling = &autoscalingv1alpha1.AutoscalingPolicy{}
		}
		if v := s.Autoscaling.UtilizationTargets; v != nil {
			d.Spec.Autoscaling.UtilizationTargets = *v
		}
		if v := s.Autoscaling.CPURequestFloor; v != nil {
			d.Spec.Autoscaling.CPURequestFloor = *v
		}
	}
	a := &d.Atelier.Spec
	if v := duration(s.AnalysisWindow); v != nil {
		a.DefaultAnalysisWindow = v
	}
	if a.PRSettings == nil && (s.MinChangePercent != nil || s.CooldownPeriod != nil || s.KeepHigherGitValues != nil) {
		a.PRSettings = &autoscalingv1alpha1.PRSettingsConfig{}
	}
	if s.MinChangePercent != nil {
		a.PRSettings.MinChangePercent = s.MinChangePercent
	}
	if s.KeepHigherGitValues != nil {
		a.PRSettings.KeepHigherGitValues = s.KeepHigherGitValues
	}
	if v := duration(s.CooldownPeriod); v != nil {
		a.PRSettings.CooldownPeriod = v
	}
	if (s.RecommendationPolicy == policies.RecommendationPolicy{}) {
		return
	}
	d.PolicySource = "Policies"
	if a.RecommendationPolicy == nil {
		a.RecommendationPolicy = &autoscalingv1alpha1.RecommendationPolicy{}
	}
	p, from := a.RecommendationPolicy, s.RecommendationPolicy
	replace(&p.MemoryRequestPercentile, from.MemoryRequestPercentile)
	if from.Limits != (policies.Limits{}) {
		if p.Limits == nil {
			p.Limits = &autoscalingv1alpha1.LimitPolicy{}
		}
		if v := from.Limits.Memory; v != nil {
			p.Limits.Memory = *v
		}
		if v := from.Limits.CPU; v != nil {
			p.Limits.CPU = *v
		}
		replace(&p.Limits.MemoryHeadroomPercent, from.Limits.MemoryHeadroomPercent)
		if v := from.Limits.CPULimitRatio; v != nil {
			if q, err := resource.ParseQuantity(*v); err == nil { // It was checked before it was saved.
				p.Limits.CPULimitRatio = &q
			}
		}
	}
	if from.RuntimeMemoryCap != (policies.RuntimeMemoryCap{}) {
		if p.RuntimeMemoryCap == nil {
			p.RuntimeMemoryCap = &autoscalingv1alpha1.RuntimeMemoryCapPolicy{}
		}
		replace(&p.RuntimeMemoryCap.Enabled, from.RuntimeMemoryCap.Enabled)
		replace(&p.RuntimeMemoryCap.OverheadPercent, from.RuntimeMemoryCap.OverheadPercent)
		replace(&p.RuntimeMemoryCap.MinOverhead, from.RuntimeMemoryCap.MinOverhead)
	}
}

func replace[T any](to **T, v *T) {
	if v != nil {
		*to = v
	}
}

// duration returns v as Kubernetes has it, where days don't exist.
func duration(v *string) *autoscalingv1alpha1.Duration {
	if v == nil {
		return nil
	}
	d, err := policies.ParseDuration(*v)
	if err != nil {
		return nil // It was checked before it was saved.
	}
	return autoscalingv1alpha1.NewDuration(d)
}

// supersededBy returns which other Tailoring opens the pull requests for the
// workload of t, or "". One in the cluster of the workload wins over one elsewhere,
// and then the older one.
func (f *Fleet) supersededBy(ctx context.Context, home string, t *autoscalingv1alpha1.Tailoring) (string, error) {
	workload := workloadOf(t, home)
	all, err := f.targeting(ctx, workload.Name)
	if err != nil {
		return "", err
	}
	best, at := t, home
	for i := range all {
		o := &all[i]
		if in := store.ClusterOf(o); workloadOf(o, in) == workload && Before(o, in, best, at) {
			best, at = o, in
		}
	}
	if best == t {
		return "", nil
	}
	return fmt.Sprintf("The Tailoring %s/%s in the cluster %s is for the same workload and opens its pull requests, "+
		"because it is in the cluster of the workload or older. Delete one of them", best.Namespace, best.Name, at), nil
}

// targeting returns the Tailorings of all clusters for workloads with this name, like
// Tailorings but without their results. Every analysis needs it, so it doesn't read all.
func (f *Fleet) targeting(ctx context.Context, name string) (list []autoscalingv1alpha1.Tailoring, err error) {
	id, err := f.ownPlace(ctx)
	if err != nil {
		return nil, err
	}
	if id == 0 {
		own, err := f.Own.Tailorings(ctx, store.Filter{})
		if err != nil {
			return nil, err
		}
		for _, t := range own {
			if t.Spec.Target.Name == name {
				list = append(list, store.InCluster(t, f.Cluster))
			}
		}
	}
	err = f.DB.Query(ctx, func(rows pgx.Rows) error {
		var t autoscalingv1alpha1.Tailoring
		var cluster string
		var content []byte
		if err := rows.Scan(&cluster, &content); err != nil {
			return err
		}
		if err := json.Unmarshal(content, &t); err != nil {
			return nil // It is of no use to the others, and its own analysis fails.
		}
		if cluster != f.Cluster || id != 0 {
			list = append(list, store.InCluster(t, cluster))
		}
		return nil
	}, `SELECT c.name, o.content FROM tailorings o JOIN clusters c ON c.id = o.cluster_id
		WHERE o.content->'spec'->'target'->>'name' = $1 ORDER BY o.cluster_id, o.namespace, o.name`, name)
	return list, err
}

// Before tells whether a, a Tailoring in the cluster inA, comes before b in the
// cluster inB, when both are for the same workload. What the server uses instead of a
// Tailoring comes last.
func Before(a *autoscalingv1alpha1.Tailoring, inA string, b *autoscalingv1alpha1.Tailoring, inB string) bool {
	remote := func(t *autoscalingv1alpha1.Tailoring, in string) int {
		if workloadOf(t, in).Cluster == in {
			return 0
		}
		return 1
	}
	without := func(t *autoscalingv1alpha1.Tailoring) int {
		if store.WithoutTailoring(t) {
			return 1
		}
		return 0
	}
	return cmp.Or(
		cmp.Compare(without(a), without(b)),
		cmp.Compare(remote(a, inA), remote(b, inB)), a.CreationTimestamp.Compare(b.CreationTimestamp.Time),
		cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name), cmp.Compare(inA, inB),
	) < 0
}
