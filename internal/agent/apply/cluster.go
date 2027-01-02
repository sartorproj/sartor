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
	"context"
	"encoding/json"
	"fmt"
	"slices"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	resourcehelper "k8s.io/component-helpers/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// check finds out if the policy is there and what the agent may do. What can't be found
// out counts as missing.
func (a *Applier) check(ctx context.Context) {
	c := conditions{denied: map[string]*autoscalingv1alpha1.AppliedNotice{}}
	c.support, c.policy = a.checkAPI(ctx)
	may := func(r authorizationv1.ResourceAttributes) (bool, error) {
		review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &r}}
		err := a.Create(ctx, review)
		return review.Status.Allowed, err
	}
	c.nodes = true
	for _, resource := range []string{"nodes", "pods"} {
		ok, err := may(authorizationv1.ResourceAttributes{Verb: "list", Resource: resource, Version: "v1"})
		c.nodes = c.nodes && ok && err == nil
	}
	for _, namespace := range a.Namespaces {
		ok, err := may(authorizationv1.ResourceAttributes{Namespace: namespace, Verb: "patch", Resource: "pods", Subresource: "resize", Version: "v1"})
		switch {
		case err != nil:
			c.denied[namespace] = notice(reasonNoPermission, "The agent could not find out what it may do in this namespace: "+err.Error())
		case !ok:
			c.denied[namespace] = notice(reasonNoPermission,
				"The agent may not change pods in this namespace. It needs the RoleBinding in config/agent/apply_role.yaml.")
		}
	}
	if ctx.Err() != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if p := c.policy; p != nil && (a.condition.policy == nil || a.condition.policy.Message != p.Message) {
		a.Log.Info("No pods are changed", "reason", p.Reason, "message", p.Message)
	}
	a.condition = c
	policyInstalled.Set(map[bool]float64{true: 1}[c.policy == nil && (c.support == nil || c.support.NewPods)])
}

// checkAPI finds out if the cluster can change running pods, and if new ones get the values. An API
// that can't be asked now still has what it had before.
func (a *Applier) checkAPI(ctx context.Context) (*Support, *autoscalingv1alpha1.AppliedNotice) {
	a.mu.Lock()
	support := a.condition.support
	a.mu.Unlock()
	if a.Discovery == nil {
		support = &Support{Resize: true, NewPods: true}
	} else if s, err := Discover(ctx, a.Discovery); err == nil {
		support = &s
	} else if support == nil {
		return nil, notice(reasonUnknown, "The agent can't find out if the cluster can change running pods: "+err.Error())
	}
	switch {
	case !support.Resize:
		return support, notice(reasonNoResize, "This cluster can't change the resources of running pods: its API has no pods/resize.")
	case !support.NewPods:
		return support, nil
	}
	return support, a.checkPolicy(ctx)
}

func (a *Applier) checkPolicy(ctx context.Context) *autoscalingv1alpha1.AppliedNotice {
	ours, err := Policy()
	if err != nil {
		return notice(reasonPolicyDiffers, err.Error())
	}
	policy, binding := &admissionv1.MutatingAdmissionPolicy{}, &admissionv1.MutatingAdmissionPolicyBinding{}
	for _, o := range []client.Object{policy, binding} {
		err := a.Get(ctx, client.ObjectKey{Name: PolicyName}, o)
		switch {
		case meta.IsNoMatchError(err):
			return notice(reasonPolicyMissing, "This cluster has no MutatingAdmissionPolicy.")
		case apierrors.IsNotFound(err):
			return notice(reasonPolicyMissing, fmt.Sprintf("The %T %s isn't installed, so new pods get the values of their workload.", o, PolicyName))
		case err != nil:
			return notice(reasonUnknown, "The admission policy can't be read: "+err.Error())
		}
	}
	if !samePolicy(ours, policy) {
		return notice(reasonPolicyDiffers, "The MutatingAdmissionPolicy "+PolicyName+" isn't the one of this version of the agent.")
	}
	if !sameBinding(a.Namespaces, binding) {
		return notice(reasonPolicyDiffers, "The MutatingAdmissionPolicyBinding "+PolicyName+" isn't for the namespaces of --apply-namespaces.")
	}
	return nil
}

func (r reader) readQuotas(ctx context.Context, namespace string) ([]corev1.ResourceQuota, error) {
	var list corev1.ResourceQuotaList
	err := r.List(ctx, &list, client.InNamespace(namespace))
	return list.Items, err
}

// annotationWriteBack on a workload or its namespace stops all changes by Sartor, unless
// it is "enabled".
const annotationWriteBack = "sartor.sartorproj.io/write-back"

// readObstacle looks for what forbids any change of a workload.
func (a *Applier) readObstacle(ctx context.Context, w *workload, e *autoscalingv1alpha1.AppliedWorkload) (*obstacle, error) {
	r := a.reader
	refuse := func(reason, format string, args ...any) (*obstacle, error) {
		return &obstacle{final: true, reason: reason, message: fmt.Sprintf(format, args...)}, nil
	}
	out := func(annotations map[string]string) bool {
		v, ok := annotations[annotationWriteBack]
		return ok && v != "enabled"
	}
	if out(w.annotations) {
		return refuse("OptedOut", "The workload has the annotation %s.", annotationWriteBack)
	}
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: w.namespace}, ns); err != nil {
		return nil, err
	}
	if out(ns.Annotations) {
		return refuse("OptedOut", "The namespace has the annotation %s.", annotationWriteBack)
	}
	if w.podResources() {
		return refuse("PodResources", "The workload has resources for the whole pod.")
	}
	if w.template.OS != nil && w.template.OS.Name == corev1.Windows {
		return refuse("Windows", "Pods with Windows can't be changed.")
	}
	name, err := r.autoscaler(ctx, w)
	if err != nil {
		return nil, err
	}
	if name != "" {
		return refuse("OtherAutoscaler", "The VerticalPodAutoscaler %s changes the pods too.", name)
	}
	if !e.Automatic && !a.onlyRunning() {
		return nil, nil // Somebody has seen and approved what it does to the HorizontalPodAutoscaler.
	}
	hpa, resource, err := r.scalesOn(ctx, w, e.Containers)
	if err != nil {
		return nil, err
	}
	if hpa != "" {
		return refuse("HorizontalPodAutoscaler", "The HorizontalPodAutoscaler %s scales on the %s that pods use in percent of their request, so another request would change how many pods there are.", hpa, resource)
	}
	return nil, nil
}

// readFailingNodes finds out which pods aren't ready because their node isn't.
func (a *Applier) readFailingNodes(ctx context.Context, w *workload) error {
	if !a.seesNodes() {
		return nil
	}
	for i := range w.pods {
		p := &w.pods[i]
		if _, known := w.failing[p.Spec.NodeName]; known || p.Spec.NodeName == "" || ready(p) {
			continue
		}
		node, err := a.node(ctx, p.Spec.NodeName)
		if err != nil {
			return err
		}
		if w.failing == nil {
			w.failing = map[string]bool{}
		}
		w.failing[p.Spec.NodeName] = node == nil || !slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
			return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
		})
	}
	return nil
}

func (r reader) node(ctx context.Context, name string) (*corev1.Node, error) {
	var list corev1.NodeList
	if err := r.List(ctx, &list, byName(name)); err != nil || len(list.Items) == 0 {
		return nil, err
	}
	return &list.Items[0], nil
}

// room returns why a running pod can't get more, or an empty reason. It is asked right
// before the change, because other pods come and go.
func (a *Applier) room(ctx context.Context, p *corev1.Pod, next map[string]values) (reason, message string, err error) {
	want := corev1.ResourceList{}
	have := podValues(p)
	for name, v := range next {
		for _, r := range []struct {
			name     corev1.ResourceName
			old, now pair
		}{{corev1.ResourceCPU, cpuOf(have[name]), cpuOf(v)}, {corev1.ResourceMemory, memoryOf(have[name]), memoryOf(v)}} {
			if r.now.request == nil {
				continue
			}
			sum := want[r.name]
			sum.Add(*r.now.request)
			if r.old.request != nil {
				sum.Sub(*r.old.request)
			}
			want[r.name] = sum
		}
	}
	if !slices.ContainsFunc([]corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory}, func(n corev1.ResourceName) bool {
		q := want[n]
		return q.Sign() > 0
	}) {
		return "", "", nil
	}
	if !a.seesNodes() {
		if a.evicts {
			return reasonNodesHidden, a.nodesHidden(), nil
		}
		return "", "", nil
	}
	node, err := a.node(ctx, p.Spec.NodeName)
	if err != nil {
		return "", "", err
	}
	if node == nil {
		return reasonNodeGone, "", nil
	}
	var others corev1.PodList
	if err := a.List(ctx, &others, client.MatchingFields{"spec.nodeName": node.Name}); err != nil {
		return "", "", err
	}
	free := node.Status.Allocatable.DeepCopy()
	for i := range others.Items {
		o := &others.Items[i]
		if finished(o) {
			continue
		}
		for name, q := range resourcehelper.PodRequests(o, resourcehelper.PodResourcesOptions{UseStatusResources: true}) {
			if left, ok := free[name]; ok {
				left.Sub(q)
				free[name] = left
			}
		}
	}
	for name, q := range want {
		if left := free[name]; q.Sign() > 0 && left.Cmp(q) < 0 {
			return reasonNoRoom, "", nil
		}
	}
	return "", "", nil
}

// write changes running pods. Right before each one it makes sure that nobody has stopped,
// paused or replaced the change.
func (a *Applier) write(ctx context.Context, namespace, k string, e *autoscalingv1alpha1.AppliedWorkload, pods []podWrite, m *memory) error {
	for _, w := range pods {
		record := &autoscalingv1alpha1.AppliedResources{}
		if err := a.Get(ctx, client.ObjectKey{Namespace: namespace, Name: autoscalingv1alpha1.AppliedResourcesName}, record); err != nil {
			return err
		}
		undoing := e.Phase == autoscalingv1alpha1.AppliedUndoing
		now := record.Workloads[k]
		held := record.Paused || a.problem(namespace) != nil
		if record.Stopped || now.Change != e.Change || now.Phase != e.Phase || held && !undoing && !w.back {
			a.nudge()
			return nil
		}
		if !undoing && !w.back {
			reason, message, err := a.room(ctx, w.pod, w.next)
			if err != nil {
				m.block(w.pod, reasonResizeAskFailed, "The agent couldn't find out if the node has room: "+err.Error(), a.now().Add(a.timing.blocked))
				continue
			}
			if reason != "" {
				m.block(w.pod, reason, message, a.now().Add(a.timing.blocked))
				continue
			}
		}
		if err := a.spare(ctx, w, undoing || w.back || w.promised, func() error { return a.writePod(ctx, k, e, w, m) }); err != nil {
			return err
		}
	}
	return nil
}

const reasonDrained = "NodeDrained"

// spare calls fn, unless a node has begun to be emptied since the step and the pod is there, or
// would take the room that the pods of that node need. What a pod gets back doesn't wait for that.
func (a *Applier) spare(ctx context.Context, w podWrite, back bool, fn func() error) error {
	if a.Drains == nil {
		return fn()
	}
	return a.Drains.Spare(ctx, func(drained map[string]bool) error {
		if drained[w.pod.Spec.NodeName] || !back && len(drained) > 0 && grows(w.pod, w.next) {
			return nil // The next step finds that too.
		}
		return fn()
	})
}

func (a *Applier) writePod(ctx context.Context, k string, e *autoscalingv1alpha1.AppliedWorkload, w podWrite, m *memory) error {
	data, err := patchOf(w.pod, w.next)
	if err != nil {
		return err
	}
	log := a.Log.WithValues("namespace", w.pod.Namespace, "pod", w.pod.Name, "workload", k, "change", e.Change)
	err = a.SubResource("resize").Patch(ctx, w.pod.DeepCopy(), client.RawPatch(types.StrategicMergePatchType, data), client.FieldOwner(fieldManager))
	switch {
	case err == nil:
		result := "changed"
		if w.back {
			result = "taken_back"
		} else if e.Phase == autoscalingv1alpha1.AppliedUndoing {
			result = "given_back"
		}
		podChanges.WithLabelValues(result).Inc()
		log.Info("Changed the resources of a pod", "result", result, "patch", string(data))
	case apierrors.IsConflict(err), apierrors.IsNotFound(err):
		// The pod is different now, and is looked at again.
	case apierrors.IsForbidden(err), apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		podChanges.WithLabelValues("refused").Inc()
		log.Info("Kubernetes didn't let the agent change the resources of a pod", "error", err.Error())
		m.block(w.pod, reasonRefused, "Kubernetes refused the values: "+err.Error(), a.now().Add(a.timing.blocked))
	default:
		// Not a refusal: the pod is tried again after the block, and the hour of a trial still ends.
		podChanges.WithLabelValues("failed").Inc()
		log.Info("Kubernetes didn't change the resources of a pod", "error", err.Error())
		m.block(w.pod, reasonResizeAskFailed, "Kubernetes didn't change the pod: "+err.Error(), a.now().Add(a.timing.blocked))
	}
	return nil
}

// patchOf has nothing but cpu and memory. It only works on the pod that was looked at, in
// the state it was in.
func patchOf(p *corev1.Pod, next map[string]values) ([]byte, error) {
	type container struct {
		Name      string                      `json:"name"`
		Resources corev1.ResourceRequirements `json:"resources"`
	}
	var patch struct {
		Metadata struct {
			UID             types.UID `json:"uid"`
			ResourceVersion string    `json:"resourceVersion"`
		} `json:"metadata"`
		Spec struct {
			Containers []container `json:"containers"`
		} `json:"spec"`
	}
	patch.Metadata.UID, patch.Metadata.ResourceVersion = p.UID, p.ResourceVersion
	for _, c := range p.Spec.Containers {
		if v, ok := next[c.Name]; ok {
			patch.Spec.Containers = append(patch.Spec.Containers, container{c.Name, requirements(v)})
		}
	}
	return json.Marshal(patch)
}
