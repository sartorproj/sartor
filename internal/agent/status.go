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

package agent

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agent/collect"
)

// The reasons of the condition AgentConnected.
const (
	reasonConnected    = "Connected"
	reasonDisconnected = "Disconnected"
)

// reasonImported is that of the condition HistoryImported.
const reasonImported = "Imported"

// listPage is how many Tailorings are read at once.
const listPage = 500

// Tailorings is the StatusWriter for a cluster. Client must not have a cache.
type Tailorings struct{ Client client.Client }

// Write stores the short form of a result, unless the Tailoring is another one
// now.
func (w Tailorings) Write(ctx context.Context, r *agentv1.TailoringStatus) error {
	summary, err := summaryOf(r)
	if err != nil {
		return err
	}
	return w.update(ctx, types.NamespacedName{Namespace: r.GetNamespace(), Name: r.GetName()}, func(t *autoscalingv1alpha1.Tailoring, mark string) error {
		if string(t.UID) != r.GetUid() {
			return errors.New("the Tailoring was replaced by another one")
		}
		t.Status.Summary = summary
		// A controller that has written since then isn't done yet.
		if mark != "" && mark == r.GetImported() {
			t.Status.LastAnalysis = nil
			meta.SetStatusCondition(&t.Status.Conditions, metav1.Condition{
				Type: autoscalingv1alpha1.ConditionTypeHistoryImported, Status: metav1.ConditionTrue, Reason: reasonImported,
				Message:            "The server has the history and the pull requests of the controller. The recommendation is in status.summary.",
				ObservedGeneration: t.Generation,
			})
		}
		setConnected(t, true, "")
		return nil
	})
}

// update calls change with the Tailoring and the mark of what a controller has left
// in its status.
func (w Tailorings) update(ctx context.Context, name types.NamespacedName, change func(*autoscalingv1alpha1.Tailoring, string) error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// The mark is that of the object as it was sent, also with fields that this
		// version doesn't know.
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(autoscalingv1alpha1.GroupVersion.WithKind("Tailoring"))
		if err := w.Client.Get(ctx, name, obj); err != nil {
			return err
		}
		var t autoscalingv1alpha1.Tailoring
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &t); err != nil {
			return err
		}
		before := t.DeepCopy()
		if err := change(&t, collect.ControllerMark(obj)); err != nil {
			return err
		}
		// The conditions are a list, which a patch replaces. So it must not have
		// changed since.
		return w.Client.Status().Patch(ctx, &t, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}

// Connected updates the condition of all Tailorings with a summary.
func (w Tailorings) Connected(ctx context.Context, up bool, message string) error {
	var errs []error
	next := ""
	for {
		// Decoding into the list of the last page would keep fields of its items.
		var list autoscalingv1alpha1.TailoringList
		if err := w.Client.List(ctx, &list, client.Limit(listPage), client.Continue(next)); err != nil {
			return errors.Join(append(errs, err)...)
		}
		for i := range list.Items {
			t := &list.Items[i]
			if t.Status.Summary == nil || !setConnected(t.DeepCopy(), up, message) {
				continue
			}
			err := w.update(ctx, client.ObjectKeyFromObject(t), func(t *autoscalingv1alpha1.Tailoring, _ string) error {
				setConnected(t, up, message)
				return nil
			})
			if client.IgnoreNotFound(err) != nil {
				errs = append(errs, err)
			}
			if apierrors.IsForbidden(err) || ctx.Err() != nil {
				return errors.Join(errs...)
			}
		}
		if next = list.Continue; next == "" {
			return errors.Join(errs...)
		}
	}
}

func setConnected(t *autoscalingv1alpha1.Tailoring, up bool, message string) bool {
	c := metav1.Condition{
		Type: autoscalingv1alpha1.ConditionTypeAgentConnected, Status: metav1.ConditionTrue, Reason: reasonConnected,
		Message: "The agent is connected to the server.", ObservedGeneration: t.Generation,
	}
	if !up {
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, reasonDisconnected, message
	}
	return meta.SetStatusCondition(&t.Status.Conditions, c)
}

func summaryOf(r *agentv1.TailoringStatus) (*autoscalingv1alpha1.ResultSummary, error) {
	out := &autoscalingv1alpha1.ResultSummary{
		AnalyzedAt: metav1.NewTime(r.GetAnalyzedAt().AsTime()), ObservedGeneration: r.GetObservedGeneration(), Confidence: r.GetConfidence(),
	}
	for _, c := range r.GetContainers() {
		s := autoscalingv1alpha1.ContainerSummary{Name: c.GetName()}
		for _, v := range []struct {
			to    *corev1.ResourceList
			name  corev1.ResourceName
			value string
		}{
			{&s.Requests, corev1.ResourceCPU, c.GetCpuRequest()}, {&s.Requests, corev1.ResourceMemory, c.GetMemoryRequest()},
			{&s.Limits, corev1.ResourceCPU, c.GetCpuLimit()}, {&s.Limits, corev1.ResourceMemory, c.GetMemoryLimit()},
		} {
			if v.value == "" {
				continue
			}
			q, err := resource.ParseQuantity(v.value)
			if err != nil {
				return nil, fmt.Errorf("the %s of the container %q is not a quantity: %q", v.name, c.GetName(), v.value)
			}
			if *v.to == nil {
				*v.to = corev1.ResourceList{}
			}
			(*v.to)[v.name] = q
		}
		out.Containers = append(out.Containers, s)
	}
	return out, nil
}
