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

package controller

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	metricsapi "github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/metricstest"
)

const (
	helmReleaseLabel    = "helm.toolkit.fluxcd.io/"
	kustomizationLabel  = "kustomize.toolkit.fluxcd.io/"
	argoCDInstanceLabel = "argocd.argoproj.io/instance"
)

func fluxLabels(prefix, name string) map[string]string {
	return map[string]string{prefix + "namespace": "example", prefix + "name": name}
}

func (e *prEnv) setLabels(t *testing.T, obj client.Object, labels map[string]string) {
	t.Helper()
	require.NoError(t, e.client.Get(t.Context(), client.ObjectKeyFromObject(obj), obj))
	obj.SetLabels(labels)
	require.NoError(t, e.client.Update(t.Context(), obj))
}

func (e *prEnv) enableFlux(t *testing.T) {
	t.Helper()
	atelier := &autoscalingv1alpha1.Atelier{}
	require.NoError(t, e.client.Get(t.Context(), client.ObjectKey{Name: "default"}, atelier))
	atelier.Spec.Flux = &autoscalingv1alpha1.FluxConfig{Enabled: true}
	require.NoError(t, e.client.Update(t.Context(), atelier))
}

func fluxResource(apiVersion, kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

// fluxReader returns the optional role of the installation.
func fluxReader(t *testing.T) *rbacv1.ClusterRole {
	t.Helper()
	data, err := os.ReadFile("../../config/rbac/flux_reader_role.yaml")
	require.NoError(t, err)
	first, _, _ := strings.Cut(string(data), "\n---\n")
	role := &rbacv1.ClusterRole{}
	require.NoError(t, yaml.UnmarshalStrict([]byte(first), role))
	return role
}

// Without spec.flux.enabled nothing of Flux is read, so the installation must
// not ask for the permission.
func TestDefaultRole_WithoutFlux(t *testing.T) {
	data, err := os.ReadFile("../../config/rbac/role.yaml")
	require.NoError(t, err)
	assert.NotContains(t, string(data), "fluxcd.io")
	for _, rule := range fluxReader(t).Rules {
		assert.Equal(t, []string{"get"}, rule.Verbs)
	}
}

// TestEnvtest_GitOpsOwner follows one workload with the CRDs of Flux, first
// without and then with the optional permission.
func TestEnvtest_GitOpsOwner(t *testing.T) {
	k := newKindsEnv(t, "app")
	limited, err := client.New(k.limitedUser(t, k.registry), client.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)

	now := time.Now()
	r := k.analyzer(func() time.Time { return now })
	r.APIReader, r.TargetKinds = limited, k.registry
	analyze := func() *autoscalingv1alpha1.TailoringStatus {
		t.Helper()
		now = now.Add(24 * time.Hour)
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: k.key})
		require.NoError(t, err)
		return &k.stored(t).Status
	}
	web := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "example", Name: "web"}}
	release := autoscalingv1alpha1.GitOpsOwner{Tool: "flux", Kind: "HelmRelease", Namespace: "example", Name: "web"}
	owners := func(o ...autoscalingv1alpha1.GitOpsOwner) []autoscalingv1alpha1.GitOpsOwner { return o }

	// None is found: the pull request is opened with a warning.
	s := analyze()
	require.NotNil(t, s.GitOps)
	assert.NotNil(t, s.GitOps.Owners, "checked, none found")
	assert.Empty(t, s.GitOps.Owners)
	require.Equal(t, 1, s.PRNumber, "%+v", s.Conditions)
	const none = "Sartor found no GitOps tool for this workload. Check that something applies this file."
	assert.Contains(t, k.git.Body(1), "> [!WARNING]\n> **A merge may not change the workload:**\n> - "+none+"\n\n### Changes")
	assert.Equal(t, "github", PullRequestProvider(s))

	// The labels alone tell the owner.
	k.setLabels(t, web, fluxLabels(helmReleaseLabel, "web"))
	s = analyze()
	assert.Equal(t, &autoscalingv1alpha1.GitOpsStatus{Owners: owners(release)}, s.GitOps)

	// Without the permission that stays the same, apart from a note.
	k.enableFlux(t)
	s = analyze()
	assert.Equal(t, owners(release), s.GitOps.Owners)
	assert.Empty(t, s.GitOps.Warnings)
	assert.Contains(t, s.GitOps.Note, "needs the permission to get helmreleases.helm.toolkit.fluxcd.io")
	assert.Equal(t, "True", string(condition(k.stored(t), ConditionTypeReady).Status))

	role := fluxReader(t)
	admin, err := client.New(k.env.Config, client.Options{})
	require.NoError(t, err)
	require.NoError(t, admin.Create(t.Context(), role))
	require.NoError(t, admin.Create(t.Context(), &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: role.Name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "sartor"}},
	}))
	require.Eventually(t, func() bool { return strings.Contains(analyze().GitOps.Note, "doesn't exist in this cluster") }, 10*time.Second, 100*time.Millisecond)

	hr := fluxResource("helm.toolkit.fluxcd.io/v2", "HelmRelease", "example", "web", map[string]any{
		"interval": "1h", "suspend": true, "values": map[string]any{"password": "example-password"},
		"chart": map[string]any{"spec": map[string]any{"chart": "web", "sourceRef": map[string]any{"kind": "HelmRepository", "name": "web"}}},
	})
	require.NoError(t, k.client.Create(t.Context(), hr))
	s = analyze()
	release.Suspended = ptr.To(true)
	assert.Equal(t, &autoscalingv1alpha1.GitOpsStatus{Owners: owners(release), Warnings: []autoscalingv1alpha1.GitOpsWarning{{
		Reason: "Suspended", Message: "The Flux HelmRelease example/web is suspended. A merge has no effect until it is resumed."}}}, s.GitOps)

	// A suspended owner doesn't stop the write-back.
	k.git.SetPRState(1, "closed", false)
	s = analyze()
	require.Equal(t, 2, s.PRNumber, "%+v", s.Conditions)
	assert.Contains(t, k.git.Body(2), "The Flux HelmRelease example/web is suspended.")

	hr.Object["spec"].(map[string]any)["suspend"] = false
	require.NoError(t, k.client.Update(t.Context(), hr))
	hr.Object["status"] = map[string]any{"conditions": []any{map[string]any{
		"type": "Ready", "status": "True", "reason": "UpgradeSucceeded", "message": "example-message", "lastTransitionTime": "2026-01-01T00:00:00Z",
	}}}
	require.NoError(t, k.client.Status().Update(t.Context(), hr))
	release.Suspended, release.Ready = ptr.To(false), ptr.To(true)
	assert.Equal(t, &autoscalingv1alpha1.GitOpsStatus{Owners: owners(release)}, analyze().GitOps)

	// The owner changes to a Kustomization, then to Argo CD, with both for a while.
	require.NoError(t, k.client.Create(t.Context(), fluxResource("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "example", "base", map[string]any{
		"interval": "1h", "prune": true, "sourceRef": map[string]any{"kind": "GitRepository", "name": "deploy"},
	})))
	labels := fluxLabels(kustomizationLabel, "base")
	k.setLabels(t, web, labels)
	base := autoscalingv1alpha1.GitOpsOwner{Tool: "flux", Kind: "Kustomization", Namespace: "example", Name: "base", Suspended: ptr.To(false)}
	assert.Equal(t, &autoscalingv1alpha1.GitOpsStatus{Owners: owners(base)}, analyze().GitOps)

	app := autoscalingv1alpha1.GitOpsOwner{Tool: "argocd", Kind: "Application", Name: "shop"}
	labels[argoCDInstanceLabel] = "shop"
	k.setLabels(t, web, labels)
	s = analyze()
	assert.Equal(t, owners(base, app), s.GitOps.Owners)
	require.Len(t, s.GitOps.Warnings, 1)
	assert.Equal(t, autoscalingv1alpha1.GitOpsSeveralOwners, s.GitOps.Warnings[0].Reason)
	assert.Equal(t, "shop", s.ArgoCDApp)

	k.setLabels(t, web, map[string]string{argoCDInstanceLabel: "shop"})
	assert.Equal(t, &autoscalingv1alpha1.GitOpsStatus{Owners: owners(app)}, analyze().GitOps)

	k.setLabels(t, web, fluxLabels(kustomizationLabel, "base"))
	s = analyze()
	assert.Equal(t, owners(base), s.GitOps.Owners)
	assert.Empty(t, s.ArgoCDApp)

	// Another target starts without an owner.
	ForgetTarget(s)
	assert.Nil(t, s.GitOps)
}

// TestEnvtest_GitOpsOwner_Builtin has the three kinds without a definition, on a
// cluster without the CRDs of Flux.
func TestEnvtest_GitOpsOwner_Builtin(t *testing.T) {
	e := newPREnv(t)
	e.enableFlux(t)
	labels := map[string]string{"app": "x"}
	meta := metav1.ObjectMeta{Namespace: "example", Name: "app", Labels: fluxLabels(helmReleaseLabel, "web")}
	selector := &metav1.LabelSelector{MatchLabels: labels}
	pod := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "x", argoCDInstanceLabel: "pods"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example"}}}}
	r := e.analyzer(time.Now)
	r.OOMPatching = true
	for kind, obj := range map[string]client.Object{
		"Deployment":  &appsv1.Deployment{ObjectMeta: meta, Spec: appsv1.DeploymentSpec{Selector: selector, Template: pod}},
		"StatefulSet": &appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{Selector: selector, Template: pod}},
		"DaemonSet":   &appsv1.DaemonSet{ObjectMeta: meta, Spec: appsv1.DaemonSetSpec{Selector: selector, Template: pod}},
	} {
		require.NoError(t, e.client.Create(t.Context(), obj))
		tl := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Name: strings.ToLower(kind), Namespace: "example"}, Spec: autoscalingv1alpha1.TailoringSpec{
			Target: autoscalingv1alpha1.TargetRef{Kind: kind, Name: "app"}, FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: "missing"},
			WriteBack: autoscalingv1alpha1.WriteBackConfig{Repository: "github.com/example/deploy", Path: "manifests/web.yaml", Type: autoscalingv1alpha1.WriteBackTypeRaw},
		}}
		require.NoError(t, e.client.Create(t.Context(), tl))
		_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tl)})
		require.NoError(t, err)
		require.NoError(t, e.client.Get(t.Context(), client.ObjectKeyFromObject(tl), tl))
		require.NotNil(t, tl.Status.GitOps, kind)
		assert.Equal(t, []autoscalingv1alpha1.GitOpsOwner{{Tool: "flux", Kind: "HelmRelease", Namespace: "example", Name: "web"}}, tl.Status.GitOps.Owners, kind)
		assert.Contains(t, tl.Status.GitOps.Note, "no kind HelmRelease of Flux")
		require.Len(t, tl.Status.GitOps.Warnings, 1)
		assert.Equal(t, autoscalingv1alpha1.GitOpsLivePatches, tl.Status.GitOps.Warnings[0].Reason)
	}
}

// In metrics-only mode the Kubernetes API is not used, so nothing is known.
func TestSetGitOpsStatus_MetricsOnly(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(unitScheme(t)).Build()
	r := &TailoringReconciler{Client: c, WorkloadSource: WorkloadSourceMetrics}
	tl := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "example"},
		Spec:       autoscalingv1alpha1.TailoringSpec{Target: autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"}},
		Status: autoscalingv1alpha1.TailoringStatus{
			GitOps: &autoscalingv1alpha1.GitOpsStatus{Owners: []autoscalingv1alpha1.GitOpsOwner{{Name: "before"}}}, ArgoCDApp: "before",
		},
	}
	source := &metricstest.Source{GetWorkloadStateFunc: func(context.Context, string, metricsapi.Workload) (*metricsapi.WorkloadState, error) {
		return &metricsapi.WorkloadState{Exists: true, Pods: 1, Containers: map[string]metricsapi.ContainerResources{"app": {}}}, nil
	}}
	target, view, err := r.readWorkload(t.Context(), tl, source, ctrl.Log)
	require.NoError(t, err)
	r.setGitOpsStatus(t.Context(), tl, &autoscalingv1alpha1.Atelier{}, target, view)
	assert.Nil(t, tl.Status.GitOps, "not checked")
	assert.Empty(t, tl.Status.ArgoCDApp)
}
