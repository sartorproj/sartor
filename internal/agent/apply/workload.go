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

package apply

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/podvalues"
)

const (
	kindDeployment  = "Deployment"
	kindStatefulSet = "StatefulSet"
	kindDaemonSet   = "DaemonSet"
)

// workload is one as it is in the cluster now.
type workload struct {
	kind, namespace, name string
	uid                   types.UID
	annotations           map[string]string
	template              corev1.PodSpec
	selector              *metav1.LabelSelector
	// wanted is how many pods there should be.
	wanted int32
	// rolling is true while a new version of it is rolled out.
	rolling bool
	// rejected says since when pods can't be created. Only a Deployment has it.
	rejected time.Time
	// missing is true when a StatefulSet or DaemonSet has fewer pods than it should, and none
	// of them is on its way.
	missing bool
	// rejectedReason is why Kubernetes refused a pod, for all kinds.
	rejectedReason string
	pods           []corev1.Pod
	ranges         []corev1.LimitRange
	// failing are nodes that don't work, as far as the agent can see them.
	failing map[string]bool
	// quotas are only read before a change begins.
	quotas []corev1.ResourceQuota
	// obstacle is what somebody has set up against changes. Before a change begins it ends
	// it, and later it only holds it up.
	obstacle *obstacle
}

// obstacle is why a change can't begin. When it is final, waiting doesn't help.
type obstacle struct {
	reason, message string
	final           bool
}

// key is the name in the record, which the admission policy finds as well.
func key(kind, name string) string { return kind + "/" + name }

func (w *workload) key() string { return key(w.kind, w.name) }

// effective returns what a new pod gets without a change.
func (w *workload) effective(container string) (values, bool) {
	v, ok := templateValues(&w.template, container)
	return podvalues.Defaulted(v, w.ranges), ok
}

// podResources reports whether the workload has resources for the whole pod.
func (w *workload) podResources() bool {
	r := w.template.Resources
	return r != nil && len(r.Requests)+len(r.Limits) > 0
}

// revision is that of the pods, or empty when they have different ones.
func (w *workload) revision() string {
	var out string
	for i := range w.pods {
		r := podRevision(&w.pods[i])
		if out != "" && r != out {
			return ""
		}
		out = r
	}
	return out
}

func podRevision(p *corev1.Pod) string {
	return cmp.Or(p.Labels[appsv1.DefaultDeploymentUniqueLabelKey], p.Labels[appsv1.ControllerRevisionHashLabelKey])
}

// reader reads what there is now. It has no cache, because a decision needs the latest.
type reader struct{ client.Client }

func byName(name string) client.ListOption {
	return client.MatchingFields{metav1.ObjectNameField: name}
}

// workload returns nil when there is none. It is a list, because the agent has no
// permission to read a single one.
func (r reader) workload(ctx context.Context, kind, namespace, name string) (*workload, error) {
	in := []client.ListOption{client.InNamespace(namespace), byName(name)}
	w := &workload{kind: kind, namespace: namespace, name: name}
	switch kind {
	case kindDeployment:
		var list appsv1.DeploymentList
		if err := r.List(ctx, &list, in...); err != nil || len(list.Items) == 0 {
			return nil, err
		}
		w.fromDeployment(&list.Items[0])
	case kindStatefulSet:
		var list appsv1.StatefulSetList
		if err := r.List(ctx, &list, in...); err != nil || len(list.Items) == 0 {
			return nil, err
		}
		w.fromStatefulSet(&list.Items[0])
	case kindDaemonSet:
		var list appsv1.DaemonSetList
		if err := r.List(ctx, &list, in...); err != nil || len(list.Items) == 0 {
			return nil, err
		}
		w.fromDaemonSet(&list.Items[0])
	default:
		return nil, fmt.Errorf("workloads of the kind %.64q can't be changed", kind)
	}
	var ranges corev1.LimitRangeList
	if err := r.List(ctx, &ranges, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	w.ranges = ranges.Items
	return w, nil
}

func (w *workload) from(o *metav1.ObjectMeta, selector *metav1.LabelSelector, template *corev1.PodSpec) {
	w.uid, w.annotations, w.selector, w.template = o.UID, o.Annotations, selector, *template
}

func (w *workload) fromDeployment(d *appsv1.Deployment) {
	w.from(&d.ObjectMeta, d.Spec.Selector, &d.Spec.Template.Spec)
	w.wanted = ptr.Deref(d.Spec.Replicas, 1)
	w.rolling = d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedReplicas < d.Status.Replicas
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentReplicaFailure && c.Status == corev1.ConditionTrue {
			w.rejected, w.rejectedReason = c.LastTransitionTime.Time, c.Message
		}
	}
}

func (w *workload) fromStatefulSet(s *appsv1.StatefulSet) {
	w.from(&s.ObjectMeta, s.Spec.Selector, &s.Spec.Template.Spec)
	w.wanted = ptr.Deref(s.Spec.Replicas, 1)
	w.rolling = s.Status.ObservedGeneration < s.Generation || s.Status.CurrentRevision != s.Status.UpdateRevision
	w.missing = s.Status.Replicas < w.wanted && s.Status.ReadyReplicas == s.Status.Replicas
}

func (w *workload) fromDaemonSet(d *appsv1.DaemonSet) {
	w.from(&d.ObjectMeta, d.Spec.Selector, &d.Spec.Template.Spec)
	w.wanted = d.Status.DesiredNumberScheduled
	w.rolling = d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedNumberScheduled < w.wanted
	w.missing = d.Status.CurrentNumberScheduled < w.wanted
}

// readPods adds the pods that the workload has made and that aren't on their way out.
func (r reader) readPods(ctx context.Context, w *workload) error {
	selector, err := metav1.LabelSelectorAsSelector(w.selector)
	if err != nil {
		return err
	}
	if selector.Empty() {
		selector = labels.Nothing()
	}
	var list corev1.PodList
	if err := r.List(ctx, &list, client.InNamespace(w.namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return err
	}
	w.pods = slices.DeleteFunc(list.Items, func(p corev1.Pod) bool { return !w.owns(&p) || finished(&p) || p.DeletionTimestamp != nil })
	slices.SortFunc(w.pods, func(a, b corev1.Pod) int { return comparePods(a.Name, b.Name) })
	return nil
}

// readRejected returns why Kubernetes didn't create the last pod that w lacks, or nothing if it
// didn't refuse any. Only a Deployment has that in its status.
func (r reader) readRejected(ctx context.Context, w *workload) (string, error) {
	var list corev1.EventList
	err := r.List(ctx, &list, client.InNamespace(w.namespace), client.MatchingFields{
		"involvedObject.uid": string(w.uid), "reason": "FailedCreate",
	})
	if err != nil {
		return "", err
	}
	var last corev1.Event
	at := func(e *corev1.Event) time.Time { return latest(e.LastTimestamp.Time, e.EventTime.Time) }
	for i := range list.Items {
		if e := &list.Items[i]; last.Message == "" || at(e).After(at(&last)) {
			last = *e
		}
	}
	return last.Message, nil
}

func finished(p *corev1.Pod) bool {
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
}

// owns tells the pods of the workload from others with the same labels.
func (w *workload) owns(p *corev1.Pod) bool {
	c := metav1.GetControllerOf(p)
	if c == nil {
		return false
	}
	if w.kind == kindDeployment {
		hash := p.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
		return c.Kind == "ReplicaSet" && hash != "" && c.Name == w.name+"-"+hash
	}
	return c.Kind == w.kind && c.UID == w.uid
}

// comparePods puts the pod with the highest number first, which is the first that a
// StatefulSet replaces.
func comparePods(a, b string) int {
	return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(b, a))
}

var vpas = schema.GroupVersionKind{Group: "autoscaling.k8s.io", Version: "v1", Kind: "VerticalPodAutoscalerList"}

// autoscaler returns the name of a VerticalPodAutoscaler that changes the pods too.
func (r reader) autoscaler(ctx context.Context, w *workload) (string, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(vpas)
	if err := r.List(ctx, list, client.InNamespace(w.namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return "", nil
		}
		return "", err
	}
	for _, v := range list.Items {
		get := func(path ...string) string {
			s, _, _ := unstructured.NestedString(v.Object, append([]string{"spec"}, path...)...)
			return s
		}
		if get("targetRef", "kind") == w.kind && get("targetRef", "name") == w.name && get("updatePolicy", "updateMode") != "Off" {
			return v.GetName(), nil
		}
	}
	return "", nil
}

// scalesOn returns the name of a HorizontalPodAutoscaler that looks at a request that a change
// makes another one, and which resource that is. KEDA makes one of these as well.
func (r reader) scalesOn(ctx context.Context, w *workload, cs containers) (string, corev1.ResourceName, error) {
	var list autoscalingv2.HorizontalPodAutoscalerList
	if err := r.List(ctx, &list, client.InNamespace(w.namespace)); err != nil {
		return "", "", err
	}
	// Without a name, it is about all containers.
	changes := func(container string, resource corev1.ResourceName) bool {
		of := cpuOf
		if resource == corev1.ResourceMemory {
			of = memoryOf
		} else if resource != corev1.ResourceCPU {
			return false
		}
		for name, c := range cs {
			if (container == "" || container == name) &&
				(!same(of(c.From).request, of(c.To).request) || !same(of(c.Template).request, of(c.To).request)) {
				return true
			}
		}
		return false
	}
	for _, h := range list.Items {
		if t := h.Spec.ScaleTargetRef; t.Kind != w.kind || t.Name != w.name {
			continue
		}
		for _, m := range h.Spec.Metrics {
			if x := m.Resource; x != nil && x.Target.AverageUtilization != nil && changes("", x.Name) {
				return h.Name, x.Name, nil
			}
			if x := m.ContainerResource; x != nil && x.Target.AverageUtilization != nil && changes(x.Container, x.Name) {
				return h.Name, x.Name, nil
			}
		}
	}
	return "", "", nil
}

// needsNewPods returns why pods can't get all values of a change while they run, or "". It matters
// when new pods come with those of the workload.
func (w *workload) needsNewPods(cs containers) string {
	to := map[string]values{}
	for i := range w.template.Containers {
		c := &w.template.Containers[i]
		change, ok := cs[c.Name]
		if !ok {
			continue
		}
		to[c.Name] = change.To
		for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			why := cmp.Or(podvalues.InPlace(c, name, change.Template, change.To), podvalues.InPlace(c, name, change.From, change.To))
			if why != "" {
				return fmt.Sprintf("The %s of the container %s has to change in Git, because new pods of this cluster come with what the workload has, and %s.", name, c.Name, why)
			}
		}
	}
	before := map[string]values{}
	for name := range to {
		before[name] = cs[name].Template
	}
	if podvalues.QoS(&w.template, before) != podvalues.QoS(&w.template, to) {
		return "The values have to change in Git, because " + podvalues.OtherClass + "."
	}
	return ""
}
