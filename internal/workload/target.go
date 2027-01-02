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

package workload

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/recommender/scaling"
	"github.com/sartorproj/sartor/internal/targetkind"
)

var (
	// ErrInvalidTarget marks a target that can't be sized as it is written in
	// spec.target. The message says what to change.
	ErrInvalidTarget = errors.New("invalid target")
	// ErrForbidden marks a target that can't be read without another permission.
	ErrForbidden = errors.New("missing permission")
)

// Target is a workload to size, with what its definition says about it.
type Target struct {
	ID autoscalingv1alpha1.TargetIdentity
	// Metrics selects its pods in the metrics source.
	Metrics metricsapi.Workload
	// Definition is nil for a Deployment, StatefulSet or DaemonSet. The other
	// fields are only set with one.
	Definition *targetkind.Definition

	// Containers have the resources their pods get: those of the generated
	// workload, or else of the resource. InitContainers are the init containers
	// and the sidecars among them. Both only have containers the resource can set.
	Containers     []corev1.Container
	InitContainers []corev1.Container
	// NotSized are the other containers whose resources the resource can't set,
	// for example because the operator adds them.
	NotSized []string
	// Overridden says which values of the resource the generated workload
	// doesn't have, because something else sets them.
	Overridden []string
	// Disagreeing are the containers with other resources in some of the
	// generated workloads.
	Disagreeing []string
	// MemorySettings are what the definition knows about the memory of the
	// containers, by name.
	MemorySettings map[string]runtimecap.Result
	// Replicas is nil when it isn't known, and for pods that run to completion.
	Replicas   *int32
	RollingOut bool
	// Suspended is true when the resource starts no new runs for now.
	Suspended bool
	// Once is true for a Job of its own, which has only one run. Kubernetes
	// refuses to change its pod template.
	Once bool

	// object is the metadata of the resource; nil without a definition.
	object metav1.Object
	// scaled are the objects an autoscaler of the target can refer to.
	scaled []metricsapi.Workload
}

// PodSource returns what Tailoring.status.podSource says about the target.
func (t *Target) PodSource() *autoscalingv1alpha1.PodSource {
	if t.Definition == nil {
		return nil
	}
	return &autoscalingv1alpha1.PodSource{Kind: t.Metrics.Kind, Names: t.Metrics.Names(), Through: string(t.Metrics.Pods)}
}

// MetricsOf returns the workload that the metrics source knows the target of a
// Tailoring by, as far as its status and spec tell. For a kind with a
// definition that is only known after an analysis; without one, the metrics
// source refuses the kind.
func MetricsOf(t *autoscalingv1alpha1.Tailoring) metricsapi.Workload {
	target := t.Spec.Target
	if s := t.Status.PodSource; s != nil && len(s.Names) > 0 && !t.TargetChanged() {
		return metricsapi.WorkloadOf(s.Kind, metricsapi.PodsBy(s.Through), target.Cluster, s.Names...)
	}
	return metricsapi.Workload{Kind: target.Kind, Name: target.Name, Cluster: target.Cluster}
}

// Resolve finds the target by its definition and reads what it consists of.
// Errors wrap ErrInvalidTarget, ErrForbidden or ErrNotFound; others are read
// failures. A Deployment, StatefulSet or DaemonSet is not read.
func (r Reader) Resolve(ctx context.Context, id autoscalingv1alpha1.TargetIdentity) (*Target, error) {
	t := &Target{ID: id, Metrics: metricsapi.Workload{Kind: id.Kind, Name: id.Name, Cluster: id.Cluster}}
	d, err := r.definition(id)
	if err != nil || d == nil {
		return t, err
	}
	t.Definition = d
	if id.Component != "" && !d.NeedsComponent() {
		return nil, fmt.Errorf("%w: a %s has no components, so spec.target.component must be empty", ErrInvalidTarget, id.Kind)
	}
	obj, err := d.Read(ctx, targetkind.FromReader(r.autoscalerReader()), types.NamespacedName{Namespace: id.Namespace, Name: id.Name})
	switch {
	case err == nil:
	case targetkind.Forbidden(err):
		return nil, fmt.Errorf("%w to get and list %s.%s: %v", ErrForbidden, d.Resource, d.Group, err)
	case apierrors.IsNotFound(err) && d.GroupKind() == jobKind:
		return nil, fmt.Errorf("%w: %v. Kubernetes deletes a Job with ttlSecondsAfterFinished some time after it ended", ErrNotFound, err)
	case apierrors.IsNotFound(err) || targetkind.Unreadable(err):
		return nil, fmt.Errorf("%w: %v", ErrNotFound, err)
	default:
		return nil, err
	}
	views, err := d.View(obj)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	return r.resolveComponent(ctx, t, obj, views)
}

// Components returns a Target for every component of obj, a resource with the
// definition d.
func (r Reader) Components(ctx context.Context, d *targetkind.Definition, obj *unstructured.Unstructured, cluster string) ([]*Target, error) {
	views, err := d.View(obj)
	if err != nil {
		return nil, err
	}
	out := make([]*Target, 0, len(views))
	for _, v := range views {
		id := autoscalingv1alpha1.TargetIdentity{Group: d.Group, Kind: d.Kind.Kind, Namespace: obj.GetNamespace(), Name: obj.GetName(), Cluster: cluster}
		if d.NeedsComponent() {
			id.Component = v.Name
		}
		t, err := r.resolveComponent(ctx, &Target{ID: id, Definition: d}, obj, views)
		if errors.Is(err, ErrNotFound) {
			// The operator didn't create it, for example because it is suspended.
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// CheckKind returns an error that wraps ErrInvalidTarget when the kind of a target
// is not supported or its preset is turned off.
func (r Reader) CheckKind(id autoscalingv1alpha1.TargetIdentity) error {
	_, err := r.definition(id)
	return err
}

// definition returns nil for a Deployment, StatefulSet or DaemonSet.
func (r Reader) definition(id autoscalingv1alpha1.TargetIdentity) (*targetkind.Definition, error) {
	gk := schema.GroupKind{Group: id.Group, Kind: id.Kind}
	if r.TargetKinds != nil {
		if d := r.TargetKinds.Lookup(gk); d != nil {
			return d, nil
		}
	}
	if targetkind.Builtin(id.Kind) {
		if id.Component != "" {
			return nil, fmt.Errorf("%w: a %s has no components, so spec.target.component must be empty", ErrInvalidTarget, id.Kind)
		}
		return nil, nil
	}
	if r.TargetKinds == nil {
		return nil, fmt.Errorf("%w: %s is not Deployment, StatefulSet or DaemonSet, the only kinds that are supported when workloads are read from metrics",
			ErrInvalidTarget, id.Kind)
	}
	if set := r.TargetKinds.Disabled(gk); set != "" {
		return nil, fmt.Errorf("%w: the preset %s, which defines %s, is turned off", ErrInvalidTarget, set, gk)
	}
	var versions []string
	for _, d := range r.TargetKinds.LookupKind(id.Kind) {
		versions = append(versions, d.Group+"/"+d.Versions[0])
	}
	if len(versions) > 0 {
		return nil, fmt.Errorf("%w: there is no kind %s in the API group %q: set spec.target.apiVersion to %s",
			ErrInvalidTarget, id.Kind, id.Group, strings.Join(versions, " or "))
	}
	return nil, fmt.Errorf("%w: there is no target kind definition for %s", ErrInvalidTarget, gk)
}

// resolveComponent fills in t for the component it names.
func (r Reader) resolveComponent(ctx context.Context, t *Target, obj *unstructured.Unstructured, views []targetkind.ComponentView) (*Target, error) {
	i := 0
	if t.Definition.NeedsComponent() {
		names := make([]string, 0, len(views))
		for _, v := range views {
			names = append(names, v.Name)
		}
		has := "it has none now"
		if len(names) > 0 {
			has = "it has " + strings.Join(names, ", ")
		}
		if t.ID.Component == "" {
			return nil, fmt.Errorf("%w: a %s can have several components, so spec.target.component is required: %s", ErrInvalidTarget, t.ID.Kind, has)
		}
		if i = slices.Index(names, t.ID.Component); i < 0 {
			return nil, fmt.Errorf("%w: %s %s/%s has no component %s: %s", ErrNotFound, t.ID.Kind, t.ID.Namespace, t.ID.Name, t.ID.Component, has)
		}
	} else if len(views) == 0 {
		return nil, fmt.Errorf("%w: %s %s/%s has no pods of its own", ErrNoPods, t.ID.Kind, t.ID.Namespace, t.ID.Name)
	}
	v := &views[i]
	t.object = obj

	t.scaled = []metricsapi.Workload{{Kind: t.ID.Kind, Name: t.ID.Name}}
	generated, err := r.podSource(ctx, t, obj, v)
	if err != nil {
		return nil, err
	}
	if len(generated) == 1 && targetkind.Builtin(v.CreatedBy) {
		t.scaled = append(t.scaled, metricsapi.Workload{Kind: v.CreatedBy, Name: generated[0].name})
	}

	configurable := v.Containers
	memory, err := r.targetMemory(ctx, t, v, generated)
	if err != nil {
		return nil, err
	}
	if v.Template != nil {
		if configurable, err = r.template(ctx, t.ID.Namespace, v.Template); err != nil {
			return nil, err
		}
	}
	t.setContainers(configurable, generated, memory)
	t.setReplicas(obj, v, generated)
	return t, nil
}

// podSource sets t.Metrics, and returns the Deployments, StatefulSets or
// DaemonSets that the operator generated for the component.
func (r Reader) podSource(ctx context.Context, t *Target, obj *unstructured.Unstructured, v *targetkind.ComponentView) ([]generatedWorkload, error) {
	cluster := t.ID.Cluster
	switch v.CreatedBy {
	case "":
		t.Metrics = metricsapi.WorkloadOf(t.ID.Kind, metricsapi.PodsByItself, cluster, t.ID.Name)
		return nil, nil
	case string(metricsapi.PodsByReplicaSet), string(metricsapi.PodsByJob):
		t.Metrics = metricsapi.WorkloadOf(t.ID.Kind, metricsapi.PodsBy(v.CreatedBy), cluster, t.ID.Name)
		return nil, nil
	}
	noCreator := func() error {
		return fmt.Errorf("%w: %s %s/%s has no %s %s", ErrNotFound, t.ID.Kind, t.ID.Namespace, t.ID.Name, v.CreatedBy, v.CreatorName)
	}
	read, pods := r.generated, metricsapi.PodsBy("")
	if !targetkind.Builtin(v.CreatedBy) {
		read, pods = r.intermediates, metricsapi.PodsByItself
	}
	generated, err := read(ctx, obj, v)
	if err != nil {
		return nil, err
	}
	if len(generated) == 0 {
		return nil, noCreator()
	}
	names := make([]string, 0, len(generated))
	for _, g := range generated {
		names = append(names, g.name)
	}
	t.Metrics = metricsapi.WorkloadOf(v.CreatedBy, pods, cluster, names...)
	return generated, nil
}

// intermediates is generated for the objects of an intermediate kind.
func (r Reader) intermediates(ctx context.Context, obj *unstructured.Unstructured, v *targetkind.ComponentView) ([]generatedWorkload, error) {
	kind, ok := r.TargetKinds.Intermediate(v.CreatedBy)
	if !ok {
		return nil, fmt.Errorf("%w: there is no intermediate kind %s", ErrInvalidTarget, v.CreatedBy)
	}
	items, err := kind.List(ctx, r.autoscalerReader(), obj.GetNamespace())
	switch {
	case targetkind.Forbidden(err):
		return nil, fmt.Errorf("%w to get and list %s.%s: %v", ErrForbidden, kind.Resource, kind.Group, err)
	case err != nil:
		return nil, err
	}
	var out []generatedWorkload
	for i := range items {
		if !ownedBy(&items[i], obj) || !v.MatchCreator(items[i].GetName()) {
			continue
		}
		specs, err := kind.PodSpecs(&items[i])
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", v.CreatedBy, items[i].GetName(), err)
		}
		g := generatedWorkload{name: items[i].GetName(), pod: &corev1.PodSpec{}, replicas: int32(len(specs)), unknown: kind.Pods.IsZero()}
		if len(specs) > 0 {
			g.pod = &specs[0]
		}
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b generatedWorkload) int { return cmp.Compare(a.name, b.name) })
	return out, nil
}

// generatedWorkload is a workload that an operator created.
type generatedWorkload struct {
	name     string
	pod      *corev1.PodSpec
	replicas int32
	rolling  bool
	// unknown is true when pod and replicas are not known.
	unknown bool
}

// generated returns the workloads of v that obj owns, sorted by name. One with
// the exact name that has no owner at all counts too: nothing else can have
// that name then.
func (r Reader) generated(ctx context.Context, obj *unstructured.Unstructured, v *targetkind.ComponentView) ([]generatedWorkload, error) {
	var out []generatedWorkload
	add := func(o client.Object, pod *corev1.PodSpec, replicas int32, rolling bool) {
		if v.MatchCreator(o.GetName()) && (ownedBy(o, obj) || v.ExactCreator() && len(o.GetOwnerReferences()) == 0) {
			out = append(out, generatedWorkload{name: o.GetName(), pod: pod, replicas: replicas, rolling: rolling})
		}
	}
	in := client.InNamespace(obj.GetNamespace())
	switch v.CreatedBy {
	case metricsapi.KindDeployment:
		list := &appsv1.DeploymentList{}
		if err := r.List(ctx, list, in); err != nil {
			return nil, err
		}
		for i := range list.Items {
			d := &list.Items[i]
			add(d, &d.Spec.Template.Spec, ptr.Deref(d.Spec.Replicas, 1), deploymentRolling(d))
		}
	case metricsapi.KindStatefulSet:
		list := &appsv1.StatefulSetList{}
		if err := r.List(ctx, list, in); err != nil {
			return nil, err
		}
		for i := range list.Items {
			s := &list.Items[i]
			add(s, &s.Spec.Template.Spec, ptr.Deref(s.Spec.Replicas, 1), statefulSetRolling(s))
		}
	case metricsapi.KindDaemonSet:
		list := &appsv1.DaemonSetList{}
		if err := r.List(ctx, list, in); err != nil {
			return nil, err
		}
		for i := range list.Items {
			d := &list.Items[i]
			add(d, &d.Spec.Template.Spec, d.Status.DesiredNumberScheduled, daemonSetRolling(d))
		}
	}
	slices.SortFunc(out, func(a, b generatedWorkload) int { return cmp.Compare(a.name, b.name) })
	return out, nil
}

func ownedBy(o client.Object, owner *unstructured.Unstructured) bool {
	return slices.ContainsFunc(o.GetOwnerReferences(), func(ref metav1.OwnerReference) bool { return ref.UID == owner.GetUID() })
}

// template returns the containers of the workload that has the pod template.
func (r Reader) template(ctx context.Context, ns string, ref *targetkind.TemplateRef) ([]targetkind.ContainerView, error) {
	if !targetkind.Builtin(ref.Kind) {
		return nil, fmt.Errorf("%w: its pod template is in a %s, which is not supported", ErrInvalidTarget, ref.Kind)
	}
	_, pod, _, err := r.getPodSpec(ctx, ns, metricsapi.Workload{Kind: ref.Kind, Name: ref.Name})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: its pod template is in %s %s/%s, which does not exist", ErrNotFound, ref.Kind, ns, ref.Name)
	}
	if err != nil {
		return nil, err
	}
	out := make([]targetkind.ContainerView, 0, len(pod.Containers)+len(pod.InitContainers))
	for _, c := range pod.Containers {
		out = append(out, targetkind.ContainerView{Container: c})
	}
	for _, c := range pod.InitContainers {
		sidecar := ptr.Deref(c.RestartPolicy, "") == corev1.ContainerRestartPolicyAlways
		out = append(out, targetkind.ContainerView{Container: c, Init: !sidecar, Sidecar: sidecar})
	}
	return out, nil
}

// setContainers sets the containers from the generated workloads, as far as the
// resource can set them, and compares both.
func (t *Target) setContainers(configurable []targetkind.ContainerView, generated []generatedWorkload, memory func(targetkind.ContainerView) ContainerMemory) {
	live := func(g generatedWorkload, name string) *corev1.Container {
		for _, list := range [][]corev1.Container{g.pod.Containers, g.pod.InitContainers} {
			for i := range list {
				if list[i].Name == name {
					return &list[i]
				}
			}
		}
		return nil
	}
	known := map[string]bool{}
	for _, c := range configurable {
		known[c.Name] = true
		container := c.Container
		for i, g := range generated {
			l := live(g, c.Name)
			if l == nil {
				continue
			}
			if i == 0 {
				container = *l
				t.Overridden = append(t.Overridden, overridden(t, c.Container, l, g.name)...)
			} else if !sameResources(container.Resources, l.Resources) {
				t.Disagreeing = append(t.Disagreeing, c.Name)
				break
			}
		}
		t.addMemorySettings(c, container.Env, memory(c))
		if c.Init || c.Sidecar {
			t.InitContainers = append(t.InitContainers, container)
		} else {
			t.Containers = append(t.Containers, container)
		}
	}
	for _, g := range generated[:min(1, len(generated))] {
		for _, c := range g.pod.Containers {
			if !known[c.Name] {
				t.NotSized = append(t.NotSized, c.Name)
			}
		}
	}
}

// addMemorySettings reads the memory settings of a container, those in variables
// from the environment that the operator generated. known are those that were
// found in the container where it is.
func (t *Target) addMemorySettings(c targetkind.ContainerView, env []corev1.EnvVar, known ContainerMemory) {
	out := runtimecap.Result{Caps: slices.Clone(known.Set.Caps), Warnings: slices.Clone(known.Set.Warnings)}
	for _, m := range c.Memory {
		value, source := m.Value, m.Field
		if m.Variable != "" {
			source = "env " + m.Variable
			i := slices.IndexFunc(env, func(e corev1.EnvVar) bool { return e.Name == m.Variable })
			if i < 0 {
				out.Caps = append(out.Caps, known.variable(m.Runtime, source)...)
				continue
			}
			value = env[i].Value
		}
		r := runtimecap.Parse(runtimecap.Runtime(m.Runtime), value, source)
		out.Caps, out.Warnings = append(out.Caps, r.Caps...), append(out.Warnings, r.Warnings...)
	}
	if len(out.Caps)+len(out.Warnings) == 0 {
		return
	}
	if t.MemorySettings == nil {
		t.MemorySettings = map[string]runtimecap.Result{}
	}
	t.MemorySettings[c.Name] = out
}

// resourceNames are the resources that are sized.
var resourceNames = []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory}

// overridden compares what the resource sets for a container with what the
// generated workload has. Defaults that the operator adds are no difference.
func overridden(t *Target, set corev1.Container, live *corev1.Container, generated string) []string {
	var out []string
	compare := func(what string, want, got corev1.ResourceList) {
		for _, name := range resourceNames {
			w, ok := want[name]
			if !ok {
				continue
			}
			value := "not set"
			g, ok := got[name]
			if ok {
				value = g.String()
			}
			if !ok || g.Cmp(w) != 0 {
				out = append(out, fmt.Sprintf("the %s %s of container %s is %s in the %s, but %s in %s %s",
					name, what, set.Name, w.String(), t.ID.Kind, value, t.Metrics.Kind, generated))
			}
		}
	}
	compare("request", set.Resources.Requests, live.Resources.Requests)
	compare("limit", set.Resources.Limits, live.Resources.Limits)
	return out
}

func sameResources(a, b corev1.ResourceRequirements) bool {
	same := func(a, b corev1.ResourceList) bool {
		return !slices.ContainsFunc(resourceNames, func(name corev1.ResourceName) bool {
			x, inA := a[name]
			y, inB := b[name]
			return inA != inB || x.Cmp(y) != 0
		})
	}
	return same(a.Requests, b.Requests) && same(a.Limits, b.Limits)
}

// jobKind is the only kind that can't be changed but has pods to size.
var jobKind = schema.GroupKind{Group: "batch", Kind: "Job"}

// setRuns finds out whether there will be other runs.
func (t *Target) setRuns(obj *unstructured.Unstructured) {
	suspend, _, _ := unstructured.NestedBool(obj.Object, "spec", "suspend")
	annotations := obj.GetAnnotations()
	t.Suspended = suspend || t.Definition.Group == ScaledObjectListKind.Group && strings.EqualFold(annotations["autoscaling.keda.sh/paused"], "true")
	t.Once = t.Definition.GroupKind() == jobKind && !createdAgain(annotations)
}

// createdAgain reports whether the annotations of a Job tell the tool that
// deploys it to delete it and create it again, instead of changing it.
func createdAgain(annotations map[string]string) bool {
	if annotations["helm.sh/hook"] != "" || annotations["argocd.argoproj.io/hook"] != "" ||
		strings.EqualFold(annotations["kustomize.toolkit.fluxcd.io/force"], "enabled") {
		return true
	}
	options := map[string]bool{}
	for _, o := range strings.Split(annotations["argocd.argoproj.io/sync-options"], ",") {
		options[strings.TrimSpace(o)] = true
	}
	return options["Force=true"] && options["Replace=true"]
}

func (t *Target) setReplicas(obj *unstructured.Unstructured, v *targetkind.ComponentView, generated []generatedWorkload) {
	if t.Definition.Runs {
		t.setRuns(obj)
		return
	}
	switch {
	case len(generated) > 0 && !generated[0].unknown:
		n := int32(0)
		for _, g := range generated {
			n += g.replicas
			t.RollingOut = t.RollingOut || g.rolling
		}
		t.Replicas = &n
	case v.Replicas != nil:
		t.Replicas = ptr.To(int32(min(max(*v.Replicas, 0), 1<<30)))
	default:
		// The API defaults it to one in every kind that has the field.
		t.Replicas = ptr.To[int32](1)
	}
	if t.Metrics.Pods == metricsapi.PodsByReplicaSet {
		total, _, _ := unstructured.NestedInt64(obj.Object, "status", "replicas")
		updated, _, _ := unstructured.NestedInt64(obj.Object, "status", "updatedReplicas")
		t.RollingOut = updated < total
	}
}

// ReadTarget returns the state of the target for an analysis, like Read.
func (r Reader) ReadTarget(ctx context.Context, src metricsapi.Source, t *Target, logger logr.Logger) (*analysis.WorkloadView, error) {
	if t.Definition == nil {
		return r.Read(ctx, src, t.ID.Namespace, t.Metrics, logger)
	}
	view := &analysis.WorkloadView{
		Object: t.object, Current: containerResources(t.Containers), Containers: t.Containers, InitContainers: t.InitContainers,
		MemorySettings: t.MemorySettings, Replicas: t.Replicas, RollingOut: t.RollingOut, Disagreeing: t.Disagreeing,
		NoNewRuns:   t.Suspended || t.Once,
		VPAPolicies: map[string][]scaling.VPAPolicy{}, AutoscalerDetails: map[string]scaling.Details{},
	}
	if err := r.readNamespace(ctx, t.ID.Namespace, view); err != nil {
		return nil, err
	}
	for i, scaled := range t.scaled {
		group := t.ID.Group
		if i > 0 {
			group = appsv1.GroupName // The operator generated it.
		}
		found, err := r.detectAutoscalers(ctx, t.ID.Namespace, group, scaled, view.VPAPolicies, view.AutoscalerDetails)
		if err != nil {
			return nil, err
		}
		view.Autoscalers = append(view.Autoscalers, found...)
	}
	sortAutoscalers(view.Autoscalers)
	return view, nil
}

// LastRuns returns how many runs an analysis looks at, 0 unless the pods run to
// completion.
func (t *Target) LastRuns() int {
	if t.Definition == nil {
		return 0
	}
	return t.Definition.RunsToSize()
}

// SizedContainers returns the names of the containers an analysis of the target
// is limited to; nil means all.
func (t *Target) SizedContainers() []string {
	if t.Definition == nil {
		return nil
	}
	out := make([]string, 0, len(t.Containers)+len(t.InitContainers))
	for _, c := range slices.Concat(t.Containers, t.InitContainers) {
		out = append(out, c.Name)
	}
	return out
}
