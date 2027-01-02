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
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	sizing "github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/podvalues"
	"github.com/sartorproj/sartor/internal/policies"
)

// oldestKubernetes is the first version whose API server changes new pods with a policy. An agent
// that doesn't say what its cluster can do needs that.
var oldestKubernetes = version.MajorMinor(1, 36)

// AppliedKey is the name of a workload in AppliedResources.
func AppliedKey(kind, name string) string { return kind + "/" + name }

// AgentBlocks returns what keeps the agent of the cluster at place from applying anything to w.
// place is nil without one.
func AgentBlocks(place *clusters.Place, w policies.Workload) (blocks []policies.Block) {
	block := func(code, format string, args ...any) {
		blocks = append(blocks, policies.Block{Code: code, Message: fmt.Sprintf(format, args...)})
	}
	if w.Group != appsv1.GroupName || !slices.Contains([]string{"Deployment", "StatefulSet", "DaemonSet"}, w.Kind) {
		block(policies.BlockKindNotSupported,
			"The agent only applies changes to a Deployment, StatefulSet or DaemonSet. Set applyWith to pullRequest for a %s", w.Kind)
	}
	switch {
	case place == nil:
		block(policies.BlockAgentCannotApply, "No agent is connected for the cluster %s", w.Cluster)
	case place.Resize == clusters.ResizeNone:
		block(policies.BlockKubernetesTooOld, "The cluster can't change running pods: its API has no pods/resize, which usually comes with Kubernetes 1.33. It has %s", place.Kubernetes)
	case place.CanApply:
	default:
		if v, err := version.ParseGeneric(place.Kubernetes); place.Resize == clusters.ResizeUnknown && err == nil && v.LessThan(oldestKubernetes) {
			block(policies.BlockKubernetesTooOld, "This version of the agent needs Kubernetes %s or newer to apply changes, and the cluster has %s. A newer one may do with less", oldestKubernetes, place.Kubernetes)
			break
		}
		block(policies.BlockAgentCannotApply,
			"The agent of the cluster %s can't apply changes: that isn't turned on there, or a permission or its admission policy is missing. Its log says more", w.Cluster)
	}
	return blocks
}

// InGitInstead tells whether a change of w gets a pull request although r lets the agent apply it
// automatically: it can't, or it has just failed to. Without a file in Git there is no other way.
// failed is that of engine.AutomaticFailed.
func InGitInstead(r *policies.Result, place *clusters.Place, w policies.Workload, failed bool) bool {
	return r.Automatic && r.WriteBack != nil && (failed || len(AgentBlocks(place, w)) > 0)
}

// RequesterUnknown is the block of a workload whose policies or override somebody unknown edited, or
// nil. matching and o are those in force.
func (f *Fleet) RequesterUnknown(ctx context.Context, w policies.Workload, matching []policies.Policy, o *policies.Override) (*policies.Block, error) {
	unknown, err := approval.UnknownEdits(ctx, f.DB, w, matching, o)
	if err != nil || len(unknown) == 0 {
		return nil, err
	}
	return &policies.Block{Code: policies.BlockRequesterUnknown, Message: unknownText(unknown)}, nil
}

// unknownText says which edits nobody knows the author of, and what to do about it.
func unknownText(edits []policies.Edit) string {
	const most = 50 // A message can't have any length.
	removed := false
	var list []string
	for _, e := range edits {
		what, did := "the override of the workload", "saved"
		if e.Policy != "" {
			what = "the policy " + e.Policy
		}
		if e.Deleted {
			did, removed = "removed", true
		}
		list = append(list, fmt.Sprintf("%s (%s on %s)", what, did, e.At.Format(time.DateOnly)))
	}
	if more := len(list) - most; more > 0 {
		list = append(list[:most], fmt.Sprintf("%d more", more))
	}
	names := list[0]
	if n := len(list) - 1; n > 0 {
		names = strings.Join(list[:n], ", ") + " and " + list[n]
	}
	way := "Save each of them again, signed in or with a personal token. It can stay as it is"
	if removed {
		way += ". What was removed can be removed again after that"
	}
	return fmt.Sprintf("Nobody knows who last changed %s, because that was done with a key. So nobody can be kept from approving their own change. "+
		"%s. Or let a policy allow people to approve what they asked for. A pipeline that saves policies or overrides needs a personal token too", names, way)
}

// requesterUnknown is why nobody can approve a change that somebody unknown asked for.
func (g *gitLog) requesterUnknown() *engine.NotAllowedError {
	return refuse(engine.ReasonRequesterUnknown, nothing(g.agent)+": nobody knows who asked for the change, so nobody can be kept from approving their own. "+
		"Ask again signed in or with a personal token. The policies and the override of the workload have to be saved that way too", 0)
}

// forAgent puts into d what an agent needs to apply the changes of w, whose object is nil if it
// isn't known. It returns what keeps it from that.
func (f *Fleet) forAgent(
	ctx context.Context, d *engine.Decided, objects client.Reader, w policies.Workload, object metav1.Object, matching []policies.Policy, override *policies.Override, terms *policies.Approval,
) ([]policies.Block, error) {
	d.Agent = &writeback.AgentTarget{Automatic: terms.Automatic}
	d.Spec.WriteBack.IncludeInitContainers = false
	if d.Spec.Autoscaling == nil {
		d.Spec.Autoscaling = &autoscalingv1alpha1.AutoscalingPolicy{}
	}
	d.Spec.Autoscaling.UtilizationTargets = autoscalingv1alpha1.UtilizationTargetsKeep

	place, err := f.placeOf(ctx, w.Cluster)
	if err != nil {
		return nil, err
	}
	blocks := AgentBlocks(place, w)
	if !terms.AllowSelf && !terms.Automatic {
		unknown, err := f.RequesterUnknown(ctx, w, matching, override)
		if err != nil {
			return nil, err
		}
		if unknown != nil {
			blocks = append(blocks, *unknown)
		}
	}
	if len(blocks) > 0 || object == nil {
		return blocks, nil
	}
	pod, err := podOf(object)
	if err != nil {
		return nil, err
	}
	containers := pod.Containers
	applied, err := appliedIn(ctx, objects, w.Namespace)
	if err != nil {
		return nil, err
	}
	d.Agent.RunningOnly = place.Resize == clusters.ResizeRunningPods
	d.Agent.Limits, d.Agent.UID, d.Agent.Template = place.ApplyLimits, string(object.GetUID()), map[string]autoscalingv1alpha1.ResourceRequirements{}
	for i := range containers {
		d.Agent.Template[containers[i].Name] = sizing.CurrentResources(&containers[i])
	}
	ranges := &corev1.LimitRangeList{}
	if objects != nil {
		if err := objects.List(ctx, ranges, client.InNamespace(w.Namespace)); err != nil && !meta.IsNoMatchError(err) {
			return nil, fmt.Errorf("listing the LimitRanges: %w", err)
		}
	}
	d.Agent.Pod = podvalues.WithDefaults(pod, ranges.Items)
	d.Agent.Live = map[string]autoscalingv1alpha1.ResourceRequirements{}
	for name, v := range d.Agent.Template {
		d.Agent.Live[name] = resourcesOf(podvalues.Defaulted(engine.AppliedValuesOf(v), ranges.Items))
	}
	if entry, ok := entryOf(applied, w.Kind, w.Name, object); ok && entry.Active {
		d.Agent.Changed = slices.Sorted(maps.Keys(entry.Containers))
		for name, c := range newPods(applied, entry, containers) {
			d.Agent.Live[name] = sizing.CurrentResources(c)
		}
	}
	return nil, nil
}

// placeOf returns nil when there is no agent for the cluster.
func (f *Fleet) placeOf(ctx context.Context, cluster string) (*clusters.Place, error) {
	places, err := f.Clusters.Places(ctx)
	if err != nil {
		return nil, err
	}
	return PlaceNamed(places, cluster), nil
}

// containersOf returns those of the pod template of a Deployment, StatefulSet or DaemonSet.
func containersOf(object metav1.Object) ([]corev1.Container, error) {
	pod, err := podOf(object)
	if err != nil {
		return nil, err
	}
	return pod.Containers, nil
}

// podOf returns what the pod template of a Deployment, StatefulSet or DaemonSet says.
func podOf(object metav1.Object) (*corev1.PodSpec, error) {
	encoded, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	var w struct {
		Spec struct {
			Template corev1.PodTemplateSpec `json:"template"`
		} `json:"spec"`
	}
	err = json.Unmarshal(encoded, &w)
	return &w.Spec.Template.Spec, err
}

// appliedIn returns what the agent has applied in a namespace, or nil.
func appliedIn(ctx context.Context, objects client.Reader, namespace string) (*autoscalingv1alpha1.AppliedResources, error) {
	if objects == nil {
		return nil, nil
	}
	a := &autoscalingv1alpha1.AppliedResources{}
	err := objects.Get(ctx, client.ObjectKey{Namespace: namespace, Name: autoscalingv1alpha1.AppliedResourcesName}, a)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	return a, err
}

// entryOf returns the last change of a workload, unless it is of a former one with this name.
func entryOf(a *autoscalingv1alpha1.AppliedResources, kind, name string, object metav1.Object) (autoscalingv1alpha1.AppliedWorkload, bool) {
	if a == nil {
		return autoscalingv1alpha1.AppliedWorkload{}, false
	}
	entry, ok := a.Workloads[AppliedKey(kind, name)]
	return entry, ok && entry.UID == string(object.GetUID())
}

// newPods returns copies of the containers that new pods get other values for, with those.
func newPods(
	a *autoscalingv1alpha1.AppliedResources, entry autoscalingv1alpha1.AppliedWorkload, containers []corev1.Container,
) map[string]*corev1.Container {
	out := map[string]*corev1.Container{}
	if a.Stopped || !entry.Active {
		return out
	}
	for i := range containers {
		c := &containers[i]
		change, ok := entry.Containers[c.Name]
		if !ok || change.NewPods == nil || !stillTemplate(c, change.Template) {
			continue
		}
		c = c.DeepCopy()
		c.Resources.Requests = withValues(c.Resources.Requests, change.NewPods.CPURequest, change.NewPods.MemoryRequest)
		c.Resources.Limits = withValues(c.Resources.Limits, change.NewPods.CPULimit, change.NewPods.MemoryLimit)
		out[c.Name] = c
	}
	return out
}

// replacedTemplate returns what the workload itself has for the containers that new pods get other
// values for. Git is compared with that: it can't have what only the agent has changed.
func replacedTemplate(
	ctx context.Context, objects client.Reader, w policies.Workload, object metav1.Object,
) (map[string]autoscalingv1alpha1.ResourceRequirements, error) {
	if object == nil || w.Group != appsv1.GroupName {
		return nil, nil
	}
	applied, err := appliedIn(ctx, objects, w.Namespace)
	if err != nil {
		return nil, err
	}
	entry, ok := entryOf(applied, w.Kind, w.Name, object)
	if !ok || !entry.Active {
		return nil, nil
	}
	containers, err := containersOf(object)
	if err != nil {
		return nil, err
	}
	replaced, out := newPods(applied, entry, containers), map[string]autoscalingv1alpha1.ResourceRequirements{}
	for i := range containers {
		if c := &containers[i]; replaced[c.Name] != nil {
			out[c.Name] = sizing.CurrentResources(c)
		}
	}
	return out, nil
}

// stillTemplate tells whether the workload has the values that the change was made for. The
// template also has those that a LimitRange adds.
func stillTemplate(c *corev1.Container, template autoscalingv1alpha1.AppliedValues) bool {
	for _, v := range []struct {
		list     corev1.ResourceList
		name     corev1.ResourceName
		expected *resource.Quantity
	}{
		{c.Resources.Requests, corev1.ResourceCPU, template.CPURequest}, {c.Resources.Requests, corev1.ResourceMemory, template.MemoryRequest},
		{c.Resources.Limits, corev1.ResourceCPU, template.CPULimit}, {c.Resources.Limits, corev1.ResourceMemory, template.MemoryLimit},
	} {
		if set, ok := v.list[v.name]; ok && (v.expected == nil || set.Cmp(*v.expected) != 0) {
			return false
		}
	}
	return true
}

func resourcesOf(v autoscalingv1alpha1.AppliedValues) (r autoscalingv1alpha1.ResourceRequirements) {
	if v.CPURequest != nil || v.MemoryRequest != nil {
		r.Requests = &autoscalingv1alpha1.ResourceValues{CPU: v.CPURequest, Memory: v.MemoryRequest}
	}
	if v.CPULimit != nil || v.MemoryLimit != nil {
		r.Limits = &autoscalingv1alpha1.ResourceValues{CPU: v.CPULimit, Memory: v.MemoryLimit}
	}
	return r
}

func withValues(list corev1.ResourceList, cpu, memory *resource.Quantity) corev1.ResourceList {
	out := maps.Clone(list)
	for name, q := range map[corev1.ResourceName]*resource.Quantity{corev1.ResourceCPU: cpu, corev1.ResourceMemory: memory} {
		if q == nil {
			continue
		}
		if out == nil {
			out = corev1.ResourceList{}
		}
		out[name] = q.DeepCopy()
	}
	return out
}

// overlay lets view have what new pods get, which the agent can have changed.
func (a *analysis) overlay(ctx context.Context, t *autoscalingv1alpha1.Tailoring, view *sizing.WorkloadView) error {
	if view.Object == nil || view.Containers == nil {
		return nil
	}
	id := t.TargetIdentity()
	applied, err := appliedIn(ctx, a.objects(), id.Namespace)
	if err != nil {
		return err
	}
	entry, ok := entryOf(applied, id.Kind, id.Name, view.Object)
	if !ok || id.Group != appsv1.GroupName {
		return nil
	}
	changed := newPods(applied, entry, view.Containers)
	view.Containers = slices.Clone(view.Containers) // The object keeps its own.
	for i := range view.Containers {
		if c := changed[view.Containers[i].Name]; c != nil {
			view.Containers[i], view.Current[c.Name] = *c, sizing.CurrentResources(c)
		}
	}
	return nil
}
