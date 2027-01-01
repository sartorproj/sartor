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

// Package owner finds out which GitOps tool deploys a workload, and why a change
// in Git may not reach it.
package owner

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	kindHelmRelease   = "HelmRelease"
	kindKustomization = "Kustomization"
	kindApplication   = "Application"

	groupHelm      = "helm.toolkit.fluxcd.io"
	groupKustomize = "kustomize.toolkit.fluxcd.io"

	// ArgoCDTrackingID is an annotation, and ArgoCDInstance a label.
	ArgoCDTrackingID = "argocd.argoproj.io/tracking-id"
	ArgoCDInstance   = "argocd.argoproj.io/instance"
)

// FluxKinds are the resources of Flux that apply others. A HelmRelease comes
// first: when a workload has the labels of both, it is the direct owner.
var FluxKinds = []targetkind.Object{
	{Group: groupHelm, Kind: kindHelmRelease, Resource: "helmreleases", Versions: []string{"v2", "v2beta2", "v2beta1"}},
	{Group: groupKustomize, Kind: kindKustomization, Resource: "kustomizations", Versions: []string{"v1", "v1beta2"}},
}

// objectName is what a name in an annotation must look like. Unlike a label it
// can be any text, and it is shown to people.
var objectName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// Detect returns the resources whose tools claim the object, from its labels and
// annotations. The result is never nil.
//
// An object that a controller created from another one counts as not claimed:
// many operators copy the labels of their resource to what they create.
func Detect(gk schema.GroupKind, obj metav1.Object) []autoscalingv1alpha1.GitOpsOwner {
	owners := []autoscalingv1alpha1.GitOpsOwner{}
	if metav1.GetControllerOf(obj) != nil {
		return owners
	}
	if o := detectFlux(obj.GetLabels()); o != nil {
		owners = append(owners, *o)
	}
	if o := detectArgoCD(gk, obj); o != nil {
		owners = append(owners, *o)
	}
	return owners
}

func detectFlux(labels map[string]string) *autoscalingv1alpha1.GitOpsOwner {
	for _, k := range FluxKinds {
		name, namespace := labels[k.Group+"/name"], labels[k.Group+"/namespace"]
		if name != "" && namespace != "" {
			return &autoscalingv1alpha1.GitOpsOwner{Tool: autoscalingv1alpha1.GitOpsToolFlux, Kind: k.Kind, Namespace: namespace, Name: name}
		}
	}
	return nil
}

// detectArgoCD uses app.kubernetes.io/instance for nothing, although Argo CD can
// be set up to track resources by it: Helm sets it too.
func detectArgoCD(gk schema.GroupKind, obj metav1.Object) *autoscalingv1alpha1.GitOpsOwner {
	app := obj.GetLabels()[ArgoCDInstance]
	// <application>:<group>/<kind>:<namespace>/<name>
	if id := strings.SplitN(obj.GetAnnotations()[ArgoCDTrackingID], ":", 3); len(id) == 3 {
		if id[1] != gk.Group+"/"+gk.Kind || id[2] != obj.GetNamespace()+"/"+obj.GetName() {
			// Copied from another object, most likely together with the label.
			return nil
		}
		app = id[0]
	}
	// An Application outside the namespace of Argo CD is <namespace>_<name>.
	namespace, name, found := strings.Cut(app, "_")
	if !found {
		namespace, name = "", app
	}
	if !objectName.MatchString(name) || found && !objectName.MatchString(namespace) {
		return nil
	}
	return &autoscalingv1alpha1.GitOpsOwner{Tool: autoscalingv1alpha1.GitOpsToolArgoCD, Kind: kindApplication, Namespace: namespace, Name: name}
}

// Options are what else decides whether a change in Git reaches the workload.
type Options struct {
	WriteBack autoscalingv1alpha1.WriteBackConfig
	// LivePatches is true when Sartor also changes the workload in the cluster.
	LivePatches bool
	// Flux reads the resources of Flux; nil without the permission.
	Flux targetkind.Getter
}

// Check returns who deploys the object, and what can keep a change in Git from
// reaching it. It never fails: what Flux doesn't answer is a note.
func Check(ctx context.Context, gk schema.GroupKind, obj metav1.Object, o Options) *autoscalingv1alpha1.GitOpsStatus {
	c := &check{Options: o, status: &autoscalingv1alpha1.GitOpsStatus{Owners: Detect(gk, obj)}}
	owners := c.status.Owners
	switch {
	case len(owners) > 1:
		c.warn(autoscalingv1alpha1.GitOpsSeveralOwners,
			"Both %s and %s claim this workload and can undo each other's changes. Remove one of them, or its labels and annotations if it is gone.", text(owners[0]), text(owners[1]))
	case len(owners) == 0 && metav1.GetControllerOf(obj) != nil:
		by := metav1.GetControllerOf(obj)
		c.warn(autoscalingv1alpha1.GitOpsGenerated,
			"%s %s created this workload, so its labels don't tell which GitOps tool applies the file. Check that something does.", by.Kind, by.Name)
	case len(owners) == 0:
		c.warn(autoscalingv1alpha1.GitOpsNoOwner,
			"Sartor found no GitOps tool for this workload. Check that something applies this file.")
	}
	c.checkWriteBack()
	c.checkDisabled(obj)
	for i := range owners {
		if o.Flux != nil && owners[i].Tool == autoscalingv1alpha1.GitOpsToolFlux {
			c.readFlux(ctx, &owners[i])
		}
	}
	if o.LivePatches && len(owners) > 0 {
		c.warn(autoscalingv1alpha1.GitOpsLivePatches,
			"Sartor raises the memory limit of this workload after an OOM kill (--enable-oom-patching). Git doesn't have that value, so %s can undo it.", text(owners[0]))
	}
	return c.status
}

// WriteBackWarnings returns the warnings for those who review a change.
func WriteBackWarnings(s *autoscalingv1alpha1.GitOpsStatus) []string {
	if s == nil {
		return nil
	}
	var out []string
	for _, w := range s.Warnings {
		// Live patches are no reason to doubt the change.
		if w.Reason != autoscalingv1alpha1.GitOpsLivePatches {
			out = append(out, w.Message)
		}
	}
	return out
}

type check struct {
	Options
	status *autoscalingv1alpha1.GitOpsStatus
}

func (c *check) warn(reason, format string, args ...any) {
	c.status.Warnings = append(c.status.Warnings, autoscalingv1alpha1.GitOpsWarning{Reason: reason, Message: fmt.Sprintf(format, args...)})
}

func (c *check) note(format string, args ...any) {
	c.status.Note = strings.TrimSpace(c.status.Note + " " + fmt.Sprintf(format, args...))
}

func text(o autoscalingv1alpha1.GitOpsOwner) string {
	name := o.Name
	if o.Namespace != "" {
		name = o.Namespace + "/" + name
	}
	if o.Tool == autoscalingv1alpha1.GitOpsToolArgoCD {
		return "the Argo CD Application " + name
	}
	return "the Flux " + o.Kind + " " + name
}

// writesFlux returns the kind of the resource of Flux that the write-back
// changes, or "".
func (c *check) writesFlux() string {
	switch c.WriteBack.Type {
	case autoscalingv1alpha1.WriteBackTypeFluxHelmRelease:
		return kindHelmRelease
	case autoscalingv1alpha1.WriteBackTypeFluxKustomization:
		return kindKustomization
	}
	return ""
}

// checkWriteBack compares the resource of Flux that is changed in Git with the
// owner.
func (c *check) checkWriteBack() {
	kind, owners := c.writesFlux(), c.status.Owners
	if kind == "" || len(owners) == 0 {
		return
	}
	changed := autoscalingv1alpha1.GitOpsOwner{Tool: autoscalingv1alpha1.GitOpsToolFlux, Kind: kind}
	if f := c.WriteBack.Flux; f != nil {
		changed.Name, changed.Namespace = f.Name, f.Namespace
	}
	if slices.ContainsFunc(owners, func(o autoscalingv1alpha1.GitOpsOwner) bool {
		return o.Kind == kind && cmp.Or(changed.Name, o.Name) == o.Name && cmp.Or(changed.Namespace, o.Namespace) == o.Namespace
	}) {
		return
	}
	what := "a Flux " + kind
	if changed.Name != "" {
		what = text(changed)
	}
	c.warn(autoscalingv1alpha1.GitOpsOtherOwner, "The change is in %s, but %s deploys this workload. Check spec.writeBack.", what, text(owners[0]))
}

// checkDisabled looks for the settings that make a Kustomization skip an object
// it applied. A HelmRelease ignores them.
func (c *check) checkDisabled(obj metav1.Object) {
	if len(c.status.Owners) == 0 || c.status.Owners[0].Kind != kindKustomization {
		return
	}
	for _, s := range []struct{ key, value string }{{"reconcile", "disabled"}, {"ssa", "Ignore"}, {"ssa", "IfNotPresent"}} {
		key := groupKustomize + "/" + s.key
		if strings.EqualFold(obj.GetAnnotations()[key], s.value) || strings.EqualFold(obj.GetLabels()[key], s.value) {
			c.warn(autoscalingv1alpha1.GitOpsReconcileDisabled,
				"Flux doesn't update this object, because it has %s: %s. A merge has no effect until that is removed.", key, s.value)
			return
		}
	}
}

// readFlux adds what the resource of Flux says about itself.
func (c *check) readFlux(ctx context.Context, o *autoscalingv1alpha1.GitOpsOwner) {
	obj := c.get(ctx, *o)
	if obj == nil {
		return
	}
	o.Suspended = ptr.To(suspended(obj))
	ready, reason := readiness(obj)
	o.Ready = ready
	switch {
	case *o.Suspended:
		c.warn(autoscalingv1alpha1.GitOpsSuspended, "%s is suspended. A merge has no effect until it is resumed.", sentence(text(*o)))
	case ready != nil && !*ready:
		// The message of the condition can have values of the release.
		c.warn(autoscalingv1alpha1.GitOpsNotReady, "%s is not ready (%s), so it may not apply a merge.", sentence(text(*o)), cmp.Or(reason, "no reason given"))
	}
	if config, _, _ := unstructured.NestedMap(obj.Object, "spec", "kubeConfig"); config != nil {
		c.note("%s deploys to the cluster of its spec.kubeConfig, so its labels on this workload may be out of date.", sentence(text(*o)))
	}
	if o.Kind == kindHelmRelease {
		c.checkTargetPaths(obj, *o)
	}
	if c.writesFlux() != "" {
		c.checkApplier(ctx, obj, *o)
	}
}

// checkTargetPaths looks for entries of valuesFrom that win over the values in
// another file. For values in the file of the HelmRelease, the write-back itself
// checks that.
func (c *check) checkTargetPaths(release *unstructured.Unstructured, o autoscalingv1alpha1.GitOpsOwner) {
	w := c.WriteBack
	if w.Type != autoscalingv1alpha1.WriteBackTypeHelm && (w.Type != autoscalingv1alpha1.WriteBackTypeFluxHelmRelease || w.Flux == nil || w.Flux.ValuesConfigMap == nil) {
		return
	}
	entries, _, _ := unstructured.NestedSlice(release.Object, "spec", "valuesFrom")
	var targets []string
	for _, e := range entries {
		if e, ok := e.(map[string]any); ok {
			target, _ := e["targetPath"].(string)
			targets = append(targets, target)
		}
	}
	values := writer.ValuePaths{Path: w.HelmValuePath, Containers: map[string]string{}}
	for _, p := range w.Containers {
		values.Containers[p.Name] = p.ValuePath
	}
	if target := writer.OverridingTargetPath(values, targets); target != "" {
		c.warn(autoscalingv1alpha1.GitOpsOverridden,
			"spec.valuesFrom of %s sets %s with targetPath, which wins over the value in this file.", text(o), target)
	}
}

// checkApplier looks at the Kustomization that applies the file with the resource
// of Flux: while it is suspended, a change of the file doesn't arrive.
func (c *check) checkApplier(ctx context.Context, obj *unstructured.Unstructured, o autoscalingv1alpha1.GitOpsOwner) {
	applier := detectFlux(obj.GetLabels())
	if applier == nil || *applier == (autoscalingv1alpha1.GitOpsOwner{Tool: o.Tool, Kind: o.Kind, Namespace: o.Namespace, Name: o.Name}) {
		return // The Kustomization of flux bootstrap applies itself.
	}
	if by := c.get(ctx, *applier); by != nil && suspended(by) {
		c.warn(autoscalingv1alpha1.GitOpsSuspended, "%s, which applies %s, is suspended. A merge has no effect until it is resumed.", sentence(text(*applier)), text(o))
	}
}

// get reads a resource of Flux, or returns nil and says why in the note.
func (c *check) get(ctx context.Context, o autoscalingv1alpha1.GitOpsOwner) *unstructured.Unstructured {
	i := slices.IndexFunc(FluxKinds, func(k targetkind.Object) bool { return k.Kind == o.Kind })
	k := FluxKinds[i]
	obj, err := k.Read(ctx, c.Flux, types.NamespacedName{Namespace: o.Namespace, Name: o.Name})
	switch {
	case err == nil:
		return obj
	case apierrors.IsNotFound(err):
		c.note("%s doesn't exist in this cluster: it is in another one, or the labels are out of date.", sentence(text(o)))
	case targetkind.Forbidden(err):
		c.note("Sartor needs the permission to get %s.%s to tell whether %s is suspended.", k.Resource, k.Group, text(o))
	case meta.IsNoMatchError(err):
		c.note("This cluster has no kind %s of Flux: it is in another cluster, or the labels are out of date.", o.Kind)
	default:
		c.note("%s could not be read: %v.", sentence(text(o)), err)
	}
	return nil
}

func suspended(obj *unstructured.Unstructured) bool {
	v, _, _ := unstructured.NestedBool(obj.Object, "spec", "suspend")
	return v
}

// readiness returns the Ready condition, nil while it is unknown.
func readiness(obj *unstructured.Unstructured) (ready *bool, reason string) {
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conditions {
		c, ok := c.(map[string]any)
		if !ok || c["type"] != "Ready" {
			continue
		}
		reason, _ = c["reason"].(string)
		switch c["status"] {
		case string(metav1.ConditionTrue):
			return ptr.To(true), reason
		case string(metav1.ConditionFalse):
			return ptr.To(false), reason
		}
	}
	return nil, ""
}

func sentence(s string) string { return strings.ToUpper(s[:1]) + s[1:] }
