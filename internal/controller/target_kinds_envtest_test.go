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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// upstreamCRDFiles returns the CRDs of the newest pinned release of each
// operator, which "make upstream-crds" downloads.
func upstreamCRDFiles(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile("../../hack/crds/sources.json")
	require.NoError(t, err)
	var releases []struct {
		Preset, Ref string
		Fixed       bool
		Files       []struct{ Path string }
	}
	require.NoError(t, json.Unmarshal(data, &releases))
	var out []string
	for _, r := range releases {
		for _, f := range r.Files {
			file := filepath.Join("../../bin/crds", r.Preset+"-"+r.Ref, path.Base(f.Path))
			if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) && os.Getenv("SARTOR_REQUIRE_UPSTREAM_CRDS") == "" {
				t.Skipf("%s is missing, run make upstream-crds", file)
			} else {
				require.NoError(t, err)
			}
			if !r.Fixed {
				out = append(out, file)
			}
		}
	}
	return out
}

// kindsEnv is an API server with the operators' CRDs and a sample of every kind.
type kindsEnv struct {
	*prEnv
	env      *envtest.Environment
	registry *targetkind.Registry
	// runs are the runs that the metrics have, by the name of the CronJob,
	// ScaledJob or Job. Those without have defaultRuns.
	runs   map[string][]fakeRun
	runsMu sync.Mutex
}

func newKindsEnv(t *testing.T, containers string, value ...string) *kindsEnv {
	t.Helper()
	crds := upstreamCRDFiles(t)
	k := &kindsEnv{runs: map[string][]fakeRun{}}
	k.prEnv = newPREnv(t, func(env *envtest.Environment) {
		env.CRDDirectoryPaths = append(env.CRDDirectoryPaths, crds...)
		k.env = env
	})
	var err error
	k.registry, err = targetkind.New(targetkind.Config{})
	require.NoError(t, err)

	// Every query has a sample of every container, in every state.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result, ofRuns := k.runMetrics(r, containers, append(value, "0.25")[0])
		if !ofRuns && noHistory(w, r) {
			return
		}
		for name := range strings.SplitSeq(containers, ",") {
			if ofRuns {
				break
			}
			result = append(result, map[string]any{"metric": map[string]string{"container": name}, "value": []any{1234567890.0, append(value, "0.25")[0]}})
		}
		kind := "vector"
		if ofRuns && r.FormValue("step") != "" {
			kind = "matrix"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": kind, "result": result}})
	}))
	t.Cleanup(server.Close)
	atelier := &autoscalingv1alpha1.Atelier{}
	require.NoError(t, k.client.Get(t.Context(), client.ObjectKey{Name: "default"}, atelier))
	atelier.Spec.Prometheus.URL = server.URL
	require.NoError(t, k.client.Update(t.Context(), atelier))
	return k
}

func (k *kindsEnv) create(t *testing.T, obj client.Object, owner *unstructured.Unstructured) {
	t.Helper()
	if owner != nil {
		obj.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: owner.GetAPIVersion(), Kind: owner.GetKind(), Name: owner.GetName(), UID: owner.GetUID(), Controller: ptr.To(true),
		}})
	}
	require.NoError(t, client.IgnoreAlreadyExists(k.client.Create(t.Context(), obj)), "%s", obj.GetName())
}

// generate creates what the operator creates for a component: its Deployment or
// StatefulSet with a container added, or a StrimziPodSet.
func (k *kindsEnv) generate(t *testing.T, obj *unstructured.Unstructured, v targetkind.ComponentView) {
	t.Helper()
	labels := map[string]string{"app": "x"}
	name := strings.ReplaceAll(v.CreatorName, "*", "main-0-0")
	pod := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "added", Image: "example"}}}}
	for _, c := range v.Containers {
		c.Image = "example"
		if c.Resources.Requests == nil && c.Resources.Limits == nil {
			// Operators often have defaults of their own.
			c.Resources.Requests = corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi"),
			}
		}
		if c.Init || c.Sidecar {
			pod.Spec.InitContainers = append(pod.Spec.InitContainers, c.Container)
		} else {
			pod.Spec.Containers = append(pod.Spec.Containers, c.Container)
		}
	}
	pod.Labels = labels
	meta := metav1.ObjectMeta{Name: name, Namespace: obj.GetNamespace()}
	replicas := ptr.To(int32(ptr.Deref(v.Replicas, 1)))
	switch v.CreatedBy {
	case "Deployment":
		k.create(t, &appsv1.Deployment{ObjectMeta: meta, Spec: appsv1.DeploymentSpec{
			Replicas: replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: pod}}, obj)
	case "StatefulSet":
		k.create(t, &appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{
			Replicas: replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: pod}}, obj)
	case "StrimziPodSet":
		set := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": "x"}},
			"pods":     []any{map[string]any{"metadata": map[string]any{"name": name + "-0"}, "spec": map[string]any{"containers": []any{}}}},
		}}}
		set.SetAPIVersion("core.strimzi.io/v1")
		set.SetKind(v.CreatedBy)
		set.SetName(name)
		set.SetNamespace(obj.GetNamespace())
		k.create(t, set, obj)
	}
}

func (k *kindsEnv) tailoring(t *testing.T, name string, target autoscalingv1alpha1.TargetRef) client.ObjectKey {
	t.Helper()
	tl := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.key.Namespace},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target: target, FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: "missing"}, Paused: true,
			WriteBack: autoscalingv1alpha1.WriteBackConfig{Repository: "github.com/example/deploy", Path: "a.yaml", Type: autoscalingv1alpha1.WriteBackTypeRaw},
		},
	}
	require.NoError(t, k.client.Create(t.Context(), tl))
	return client.ObjectKeyFromObject(tl)
}

func (k *kindsEnv) get(t *testing.T, key client.ObjectKey) *autoscalingv1alpha1.Tailoring {
	t.Helper()
	tl := &autoscalingv1alpha1.Tailoring{}
	require.NoError(t, k.client.Get(t.Context(), key, tl))
	return tl
}

func (k *kindsEnv) reconcile(t *testing.T, r *TailoringReconciler, key client.ObjectKey) *autoscalingv1alpha1.Tailoring {
	t.Helper()
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	return k.get(t, key)
}

// samples creates the resources of internal/targetkind/testdata/samples.yaml.
func (k *kindsEnv) samples(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	data, err := os.ReadFile("../targetkind/testdata/samples.yaml")
	require.NoError(t, err)
	docs := regexp.MustCompile(`(?m)^---\s*$`).Split(string(data), -1)
	out := make([]*unstructured.Unstructured, 0, len(docs))
	for _, doc := range docs {
		u := &unstructured.Unstructured{}
		j, err := yaml.YAMLToJSON([]byte(doc))
		require.NoError(t, err)
		require.NoError(t, u.UnmarshalJSON(j))
		u.SetNamespace(k.key.Namespace)
		require.NoError(t, k.client.Create(t.Context(), u), "%s %s", u.GetKind(), u.GetName())
		out = append(out, u)
	}
	return out
}

// presetContainers are the containers of the samples, and one that no resource
// can set.
const presetContainers = "app,agent,added,rabbitmq,shovel,postgres,pgbouncer,kafka,topic-operator,user-operator,cruise-control," +
	"only-topics-extra-metrics,only-topics-kafka-exporter,example-connect,clickhouse,backup,clickhouse-keeper,example,redis-exporter,example-leader," +
	"example-follower,example-replication,sentinel,example-sentinel,redis,elasticsearch,exporter,report,import,worker"

// TestEnvtest_EveryPresetKind has a Tailoring for every component of a sample of
// every kind, with the controller running and only the permissions it needs.
func TestEnvtest_EveryPresetKind(t *testing.T) {
	k := newKindsEnv(t, presetContainers)
	k.create(t, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: k.key.Namespace},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "x"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example"}}},
		}},
	}, nil)

	atelier := &autoscalingv1alpha1.Atelier{}
	require.NoError(t, k.client.Get(t.Context(), client.ObjectKey{Name: "default"}, atelier))
	atelier.Spec.Flux = &autoscalingv1alpha1.FluxConfig{Enabled: true}
	require.NoError(t, k.client.Update(t.Context(), atelier))

	want := map[client.ObjectKey]string{} // the reason, or "" for an analysis
	releases := map[client.ObjectKey]string{}
	kinds := map[string]bool{}
	for i, obj := range k.samples(t) {
		release := fmt.Sprintf("release-%d", i)
		obj.SetLabels(map[string]string{"helm.toolkit.fluxcd.io/name": release, "helm.toolkit.fluxcd.io/namespace": k.key.Namespace})
		require.NoError(t, k.client.Update(t.Context(), obj))
		d := k.registry.Lookup(obj.GroupVersionKind().GroupKind())
		kinds[d.GroupKind().String()] = true
		target := autoscalingv1alpha1.TargetRef{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Name: obj.GetName()}
		views, err := d.View(obj)
		if err != nil {
			target.Component = "small"
			want[k.tailoring(t, fmt.Sprintf("invalid-%d", i), target)] = ReasonInvalidTarget
			continue
		}
		for j, v := range views {
			k.generate(t, obj, v)
			if d.NeedsComponent() {
				target.Component = v.Name
			}
			key := k.tailoring(t, fmt.Sprintf("%s-%d-%d", strings.ToLower(obj.GetKind()), i, j), target)
			want[key], releases[key] = "", release
		}
	}
	assert.Len(t, kinds, len(k.registry.Definitions()))

	mgr, err := ctrl.NewManager(k.limitedUser(t, k.registry), ctrl.Options{
		Scheme: unitScheme(t), Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	require.NoError(t, err)
	analyzer := &TailoringReconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), TargetKinds: k.registry, ControllerNamespace: k.key.Namespace,
		now: time.Now, jitter: func(*autoscalingv1alpha1.Tailoring) float64 { return 0 },
	}
	require.NoError(t, analyzer.SetupWithManager(mgr))
	require.NoError(t, (&AtelierReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), TargetKinds: k.registry}).SetupWithManager(mgr))
	go func() { _ = mgr.Start(t.Context()) }()

	versions := map[client.ObjectKey]string{}
	for key, reasonWanted := range want {
		require.Eventually(t, func() bool {
			tl := k.get(t, key)
			versions[key] = tl.ResourceVersion
			if reasonWanted != "" {
				return reason(tl, ConditionTypeReady) == reasonWanted
			}
			return tl.Status.LastAnalysis != nil && reason(tl, ConditionTypeReady) == "Paused"
		}, 60*time.Second, 50*time.Millisecond, "%s: %+v", key.Name, k.get(t, key).Status.Conditions)
		tl := k.get(t, key)
		if reasonWanted != "" {
			assert.Nil(t, tl.Status.LastAnalysis)
			continue
		}
		assert.Equal(t, tl.TargetIdentity(), *tl.Status.ObservedTarget)
		assert.NotNil(t, tl.Status.PodSource, key.Name)
		assert.NotEmpty(t, tl.Status.LastAnalysis.Containers, key.Name)
		for _, c := range tl.Status.LastAnalysis.Containers {
			assert.NotEqual(t, "added", c.Name, "%s can't set it", key.Name)
		}
		assert.Nil(t, condition(tl, ConditionTypeOwnedByResource))
		assert.Equal(t, &autoscalingv1alpha1.GitOpsStatus{
			Owners: []autoscalingv1alpha1.GitOpsOwner{{Tool: "flux", Kind: "HelmRelease", Namespace: k.key.Namespace, Name: releases[key]}},
			Note: "Sartor needs the permission to get helmreleases.helm.toolkit.fluxcd.io to tell whether the Flux HelmRelease " +
				k.key.Namespace + "/" + releases[key] + " is suspended.",
		}, tl.Status.GitOps, key.Name)
	}
	time.Sleep(2 * time.Second)
	for key, version := range versions {
		assert.Equal(t, version, k.get(t, key).ResourceVersion, "%s was analyzed more than once", key.Name)
	}

	require.NoError(t, k.client.Get(t.Context(), client.ObjectKey{Name: "default"}, atelier))
	assert.Len(t, atelier.Status.TargetKinds, len(k.registry.Definitions())+1)
	for _, s := range atelier.Status.TargetKinds {
		assert.EqualValues(t, "Active", s.State, s.Kind)
	}
	assert.Equal(t, "Available", conditionReason(atelier.Status.Conditions, ConditionTypeTargetKindsAvailable))
}

func conditionReason(conditions []metav1.Condition, conditionType string) string {
	for _, c := range conditions {
		if c.Type == conditionType {
			return c.Reason
		}
	}
	return ""
}

// limitedUser returns the configuration of a user with the permissions that the
// Helm chart gives the controller. It can't read pods and ReplicaSets, and not
// watch the resources of the presets.
func (k *kindsEnv) limitedUser(t *testing.T, registry *targetkind.Registry) *rest.Config {
	t.Helper()
	user, err := k.env.AddUser(envtest.User{Name: "sartor"}, nil)
	require.NoError(t, err)
	read, watch := []string{"get", "list"}, []string{"get", "list", "watch"}
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "sartor"}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{autoscalingv1alpha1.GroupVersion.Group}, Resources: []string{"*"}, Verbs: append([]string{"update", "patch"}, watch...)},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments", "statefulsets", "daemonsets"}, Verbs: watch},
		{APIGroups: []string{""}, Resources: []string{"resourcequotas", "limitranges"}, Verbs: watch},
		{APIGroups: []string{"autoscaling"}, Resources: []string{"horizontalpodautoscalers"}, Verbs: read},
		{APIGroups: []string{"core.strimzi.io"}, Resources: []string{"strimzipodsets"}, Verbs: read},
	}}
	if registry != nil {
		for _, d := range registry.Definitions() {
			role.Rules = append(role.Rules, rbacv1.PolicyRule{APIGroups: []string{d.Group}, Resources: []string{d.Resource}, Verbs: read})
		}
	}
	admin, err := client.New(k.env.Config, client.Options{})
	require.NoError(t, err)
	require.NoError(t, admin.Create(t.Context(), role))
	require.NoError(t, admin.Create(t.Context(), &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "sartor"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "sartor"}},
	}))
	limited, err := client.New(user.Config(), client.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return limited.List(t.Context(), &autoscalingv1alpha1.TailoringList{}) == nil
	}, 10*time.Second, 100*time.Millisecond)
	return user.Config()
}

func kafka(ns, name string, components ...string) *unstructured.Unstructured {
	entity := map[string]any{}
	spec := map[string]any{"kafka": map[string]any{"listeners": []any{
		map[string]any{"name": "plain", "port": int64(9092), "type": "internal", "tls": false},
	}}}
	for _, c := range components {
		if c == "cruiseControl" {
			spec[c] = map[string]any{}
			continue
		}
		entity[c] = map[string]any{}
		spec["entityOperator"] = entity
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetAPIVersion("kafka.strimzi.io/v1")
	u.SetKind("Kafka")
	u.SetNamespace(ns)
	u.SetName(name)
	return u
}

func (k *kindsEnv) components(t *testing.T, obj *unstructured.Unstructured) {
	t.Helper()
	views, err := k.registry.Lookup(obj.GroupVersionKind().GroupKind()).View(obj)
	require.NoError(t, err)
	for _, v := range views {
		k.generate(t, obj, v)
	}
}

// TestEnvtest_Components: every component has a Tailoring of its own, and none
// silently becomes another one.
func TestEnvtest_Components(t *testing.T) {
	k := newKindsEnv(t, "topic-operator,user-operator,cruise-control,added,app")
	obj := kafka(k.key.Namespace, "bus", "topicOperator", "cruiseControl")
	k.create(t, obj, nil)
	k.components(t, obj)
	// Later than the creation of the Tailorings below, so that they are due.
	now := time.Now().Add(time.Minute)
	analyzer := k.analyzer(func() time.Time { return now })
	analyzer.TargetKinds = k.registry
	ref := autoscalingv1alpha1.TargetRef{APIVersion: "kafka.strimzi.io/v1", Kind: "Kafka", Name: "bus"}
	with := func(component string) autoscalingv1alpha1.TargetRef { r := ref; r.Component = component; return r }

	eo, cc := k.tailoring(t, "eo", with("entity-operator")), k.tailoring(t, "cc", with("cruise-control"))
	tl := k.reconcile(t, analyzer, eo)
	require.NotNil(t, tl.Status.LastAnalysis, "%+v", tl.Status.Conditions)
	assert.Equal(t, []string{"bus-entity-operator"}, tl.Status.PodSource.Names)
	assert.Equal(t, "topic-operator", tl.Status.LastAnalysis.Containers[0].Name)
	assert.Equal(t, []string{"bus-cruise-control"}, k.reconcile(t, analyzer, cc).Status.PodSource.Names)

	// Another component is another target.
	stored := k.get(t, cc)
	stored.Spec.Target.Component = "entity-operator"
	require.NoError(t, k.client.Update(t.Context(), stored))
	tl = k.reconcile(t, analyzer, cc)
	assert.Equal(t, "entity-operator", tl.Status.ObservedTarget.Component)
	assert.Equal(t, []string{"bus-entity-operator"}, tl.Status.PodSource.Names)
	version := tl.ResourceVersion
	assert.Equal(t, version, k.reconcile(t, analyzer, cc).ResourceVersion, "analyzed once")

	// The generated Deployment with the Tailoring of another component, and then
	// with one of its own component.
	generated := k.tailoring(t, "generated", autoscalingv1alpha1.TargetRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "bus-cruise-control"})
	stored = k.get(t, generated)
	stored.Spec.Paused = false
	require.NoError(t, k.client.Update(t.Context(), stored))
	tl = k.reconcile(t, analyzer, generated)
	assert.Equal(t, "Generated", reason(tl, ConditionTypeOwnedByResource))
	assert.Contains(t, condition(tl, ConditionTypeOwnedByResource).Message, "generated by Kafka example/bus (cruise-control)")
	assert.NotEqual(t, ReasonOwnerTargeted, reason(tl, ConditionTypeReady))
	k.tailoring(t, "cc2", with("cruise-control"))
	now = now.Add(24 * time.Hour)
	tl = k.reconcile(t, analyzer, generated)
	assert.Equal(t, ReasonOwnerTargeted, reason(tl, ConditionTypeReady))
	assert.NotNil(t, tl.Status.LastAnalysis, "it is still analyzed")
	assert.Zero(t, k.git.Commits())

	// The resource swaps its components.
	swapped := kafka(k.key.Namespace, "swap", "topicOperator")
	k.create(t, swapped, nil)
	k.components(t, swapped)
	ref.Name = "swap"
	key, none := k.tailoring(t, "swap", with("entity-operator")), k.tailoring(t, "swap-none", ref)
	require.NotNil(t, k.reconcile(t, analyzer, key).Status.LastAnalysis)
	tl = k.reconcile(t, analyzer, none)
	assert.Equal(t, ReasonInvalidTarget, reason(tl, ConditionTypeReady), "required even with a single one")
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "it has entity-operator")
	replacement := kafka(k.key.Namespace, "swap", "cruiseControl")
	replacement.SetResourceVersion(swapped.GetResourceVersion())
	require.NoError(t, k.client.Update(t.Context(), replacement))
	now = now.Add(24 * time.Hour)
	tl = k.reconcile(t, analyzer, key)
	assert.Equal(t, ReasonTargetNotFound, reason(tl, ConditionTypeReady))
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "has no component entity-operator: it has cruise-control")
}

func TestEnvtest_TargetsThatNeedAChange(t *testing.T) {
	k := newKindsEnv(t, "app,rabbitmq")
	analyzer := k.analyzer(time.Now)
	analyzer.TargetKinds = k.registry

	// The CRD adds the default API version, apps/v1.
	key := k.tailoring(t, "rollout", autoscalingv1alpha1.TargetRef{Kind: "Rollout", Name: "example"})
	tl := k.reconcile(t, analyzer, key)
	for _, c := range []string{ConditionTypeReady, ConditionTypeAnalyzed} {
		assert.Equal(t, ReasonInvalidTarget, reason(tl, c))
	}
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "set spec.target.apiVersion to argoproj.io/v1alpha1")
	assert.Nil(t, condition(tl, ConditionTypeTargetFound))
	assert.False(t, tl.Status.TargetFound)

	// Corrected, it recovers without help.
	k.samples(t)
	k.create(t, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: k.key.Namespace}, Spec: appsv1.DeploymentSpec{
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "x"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example"}}}},
	}}, nil)
	tl.Spec.Target.APIVersion = "argoproj.io/v1alpha1"
	require.NoError(t, k.client.Update(t.Context(), tl))
	tl = k.reconcile(t, analyzer, key)
	assert.Equal(t, "Paused", reason(tl, ConditionTypeReady))
	assert.True(t, tl.Status.TargetFound)

	// Invalid values are refused by the CRD.
	for _, target := range []autoscalingv1alpha1.TargetRef{
		{Kind: "rollout", Name: "x"}, {Kind: "Roll out", Name: "x"}, {Kind: "Kafka", Name: "x", Component: "a/b"},
	} {
		tl := k.get(t, key)
		tl.Spec.Target = target
		assert.True(t, apierrors.IsInvalid(k.client.Update(t.Context(), tl)), "%+v", target)
	}
}

// Without the permission, the last analysis stays, and the message names what is
// missing.
func TestEnvtest_TargetPermission(t *testing.T) {
	k := newKindsEnv(t, "rabbitmq")
	cfg := k.limitedUser(t, nil)
	limited, err := client.New(cfg, client.Options{Scheme: unitScheme(t)})
	require.NoError(t, err)
	var mq *unstructured.Unstructured
	for _, obj := range k.samples(t) {
		if obj.GetKind() == "RabbitmqCluster" && obj.GetName() == "overridden" {
			mq = obj
			k.components(t, obj)
		}
	}
	key := k.tailoring(t, "mq", autoscalingv1alpha1.TargetRef{APIVersion: "rabbitmq.com/v1beta1", Kind: "RabbitmqCluster", Name: mq.GetName()})
	now := time.Now()
	analyzer := k.analyzer(func() time.Time { return now })
	analyzer.TargetKinds = k.registry
	require.NotNil(t, k.reconcile(t, analyzer, key).Status.LastAnalysis)

	analyzer.APIReader, now = limited, now.Add(24*time.Hour)
	tl := k.reconcile(t, analyzer, key)
	assert.Equal(t, ReasonTargetForbidden, reason(tl, ConditionTypeReady))
	assert.Equal(t, "TargetFound", reason(tl, ConditionTypeTargetFound), "it was not deleted")
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "missing permission to get and list rabbitmqclusters.rabbitmq.com")
	assert.NotNil(t, tl.Status.LastAnalysis)

	atelier := &AtelierReconciler{Client: k.client, APIReader: limited, TargetKinds: k.registry}
	_, err = atelier.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "default"}})
	require.NoError(t, err)
	stored := &autoscalingv1alpha1.Atelier{}
	require.NoError(t, k.client.Get(t.Context(), client.ObjectKey{Name: "default"}, stored))
	assert.Equal(t, "Unavailable", conditionReason(stored.Status.Conditions, ConditionTypeTargetKindsAvailable))
	states := map[string]autoscalingv1alpha1.TargetKindState{}
	for _, s := range stored.Status.TargetKinds {
		states[s.Kind] = s.State
	}
	assert.EqualValues(t, "Forbidden", states["RabbitmqCluster"])
	assert.EqualValues(t, "Active", states["StrimziPodSet"])
}

// The values that something else sets are not written.
func TestEnvtest_OverriddenResources(t *testing.T) {
	k := newKindsEnv(t, "rabbitmq")
	var key client.ObjectKey
	for _, obj := range k.samples(t) {
		if obj.GetKind() != "RabbitmqCluster" || obj.GetName() != "overridden" {
			continue
		}
		k.components(t, obj)
		sts := &appsv1.StatefulSet{}
		require.NoError(t, k.client.Get(t.Context(), client.ObjectKey{Namespace: k.key.Namespace, Name: "overridden-server"}, sts))
		for i := range sts.Spec.Template.Spec.Containers {
			sts.Spec.Template.Spec.Containers[i].Resources = corev1.ResourceRequirements{}
		}
		require.NoError(t, k.client.Update(t.Context(), sts))
		key = k.tailoring(t, "mq", autoscalingv1alpha1.TargetRef{APIVersion: "rabbitmq.com/v1beta1", Kind: "RabbitmqCluster", Name: "overridden"})
	}
	tl := k.get(t, key)
	tl.Spec.Paused = false
	require.NoError(t, k.client.Update(t.Context(), tl))
	analyzer := k.analyzer(time.Now)
	analyzer.TargetKinds = k.registry
	tl = k.reconcile(t, analyzer, key)
	assert.Equal(t, ReasonResourcesOverridden, reason(tl, ConditionTypeReady))
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "the memory limit of container rabbitmq is 6Gi in the RabbitmqCluster, but not set in StatefulSet overridden-server")
	assert.NotNil(t, tl.Status.LastAnalysis)
	assert.Zero(t, k.git.Commits())
}

// TestEnvtest_UpgradeKeepsExistingTailorings: with the definitions, an existing
// Tailoring keeps its analysis and its open pull request.
func TestEnvtest_UpgradeKeepsExistingTailorings(t *testing.T) {
	k := newKindsEnv(t, "app")
	now := time.Now()
	before := k.analyzer(func() time.Time { return now })
	old := k.reconcile(t, before, k.key)
	require.Equal(t, 1, old.Status.PRNumber, "%+v", old.Status.Conditions)

	after := k.analyzer(func() time.Time { return now })
	after.TargetKinds = k.registry
	assert.Equal(t, old.ResourceVersion, k.reconcile(t, after, k.key).ResourceVersion, "no new analysis")
	now = now.Add(24 * time.Hour)
	tl := k.reconcile(t, after, k.key)
	assert.Equal(t, old.Status.LastAnalysis.Containers, tl.Status.LastAnalysis.Containers, "the same recommendation")
	assert.Equal(t, old.Status.ObservedTarget, tl.Status.ObservedTarget)
	assert.Nil(t, tl.Status.PodSource)
	assert.Equal(t, 1, tl.Status.PRNumber)
	assert.Equal(t, 1, k.git.Commits(), "Git already has the values")
}

// TestEnvtest_ComponentChangedWithOpenPullRequest: the pull request of another
// component is neither updated nor taken for its own, with and without the
// record of what it changed.
func TestEnvtest_ComponentChangedWithOpenPullRequest(t *testing.T) {
	k := newKindsEnv(t, "topic-operator,cruise-control")
	const values = "topicOperator:\n  resources: {}\ncruiseControl:\n  resources: {}\n"
	k.git = fakegit.New("main", map[string]string{"values.yaml": values})
	obj := kafka(k.key.Namespace, "bus", "topicOperator", "cruiseControl")
	k.create(t, obj, nil)
	k.components(t, obj)
	now := time.Now()
	analyzer := k.analyzer(func() time.Time { return now })
	analyzer.TargetKinds = k.registry
	key := k.tailoring(t, "bus", autoscalingv1alpha1.TargetRef{
		APIVersion: "kafka.strimzi.io/v1", Kind: "Kafka", Name: "bus", Component: "entity-operator",
	})
	edit := func(component, valuePath string) {
		t.Helper()
		tl := k.get(t, key)
		tl.Spec.Paused, tl.Spec.Target.Component = false, component
		tl.Spec.WriteBack.Type, tl.Spec.WriteBack.Path, tl.Spec.WriteBack.HelmValuePath = autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", valuePath
		require.NoError(t, k.client.Update(t.Context(), tl))
		now = now.Add(24 * time.Hour)
	}
	edit("entity-operator", "topicOperator.resources")
	tl := k.reconcile(t, analyzer, key)
	require.Equal(t, 1, tl.Status.PRNumber, "%+v", tl.Status.Conditions)
	require.Len(t, tl.Status.Changes, 1)
	assert.Equal(t, "entity-operator", tl.Status.Changes[0].Target.Component)

	edit("cruise-control", "cruiseControl.resources")
	tl = k.reconcile(t, analyzer, key)
	assert.Equal(t, ReasonOtherTargetPullRequest, reason(tl, ConditionTypeReady))
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, "pull request #1 changes Kafka example/bus (entity-operator)")
	assert.Equal(t, "cruise-control", tl.Status.LastAnalysis.Containers[0].Name)
	assert.Equal(t, 1, k.git.Commits())

	tl.Status.Changes = nil
	require.NoError(t, k.client.Status().Update(t.Context(), tl))
	now = now.Add(24 * time.Hour)
	tl = k.reconcile(t, analyzer, key)
	assert.Equal(t, 1, k.git.Commits(), "%+v", tl.Status.Conditions)
	assert.Len(t, k.git.PullRequests(), 1)

	edit("entity-operator", "topicOperator.resources")
	tl = k.reconcile(t, analyzer, key)
	assert.NotEqual(t, ReasonOtherTargetPullRequest, reason(tl, ConditionTypeReady), "its pull request is still open")
}

// TestEnvtest_PullRequestForEveryPresetKind runs from the analysis to the pull
// request, and then applies what the pull request has to the cluster: the values
// must arrive in the containers of the component, and nowhere else.
func TestEnvtest_PullRequestForEveryPresetKind(t *testing.T) {
	k := newKindsEnv(t, presetContainers)
	k.runs["example"] = repeated(5, fakeRun{cpu: "0.5", memory: "0.25"}) // Not what the ScaledJob requests.
	files := map[string]string{}
	samples := k.samples(t)
	for i, obj := range samples {
		clean := obj.DeepCopy()
		for _, field := range []string{"uid", "resourceVersion", "generation", "creationTimestamp", "managedFields"} {
			unstructured.RemoveNestedField(clean.Object, "metadata", field)
		}
		data, err := yaml.Marshal(clean.Object)
		require.NoError(t, err)
		files[fmt.Sprintf("%d.yaml", i)] = string(data)
	}
	k.git = fakegit.New("main", files)
	now := time.Now().Add(time.Minute)
	analyzer := k.analyzer(func() time.Time { return now })
	analyzer.TargetKinds = k.registry

	written := map[string]bool{}
	for i, obj := range samples {
		d := k.registry.Lookup(obj.GroupVersionKind().GroupKind())
		views, err := d.View(obj)
		if err != nil {
			continue
		}
		for j, v := range views {
			if v.Template != nil {
				continue // The template is in another file.
			}
			k.generate(t, obj, v)
			target := autoscalingv1alpha1.TargetRef{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Name: obj.GetName()}
			if d.NeedsComponent() {
				target.Component = v.Name
			}
			name := fmt.Sprintf("%s-%d-%d", strings.ToLower(obj.GetKind()), i, j)
			key, file := k.tailoring(t, name, target), fmt.Sprintf("%d.yaml", i)
			tl := k.get(t, key)
			tl.Spec.Paused, tl.Spec.WriteBack.Path = false, file
			require.NoError(t, k.client.Update(t.Context(), tl))

			t.Run(name+"-"+v.Name, func(t *testing.T) {
				tl := k.reconcile(t, analyzer, key)
				if d.Kind.Kind == "Job" {
					assert.Equal(t, ReasonTargetImmutable, reason(tl, ConditionTypeReady))
					return
				}
				first := v.Containers[0].Resources
				if first.Requests == nil && (v.CreatedBy == "" || first.Limits != nil) {
					// As for a Deployment without requests.
					assert.Equal(t, "BelowThreshold", reason(tl, ConditionTypeReady))
					return
				}
				require.Len(t, tl.Status.Changes, 1, "%s", condition(tl, ConditionTypeReady).Message)
				change := tl.Status.Changes[0]
				assert.Equal(t, tl.TargetIdentity(), *change.Target)
				content, ok := k.git.File("sartor/example/"+name, file)
				require.True(t, ok)

				changed := &unstructured.Unstructured{}
				j, err := yaml.YAMLToJSON([]byte(content))
				require.NoError(t, err)
				require.NoError(t, changed.UnmarshalJSON(j))
				changed.SetResourceVersion(obj.GetResourceVersion())
				require.NoError(t, k.client.Update(t.Context(), changed, client.DryRunAll), "the API server refuses it")
				after, err := d.View(changed)
				require.NoError(t, err)
				require.Len(t, after, len(views))
				for n := range views {
					for m, c := range after[n].Containers {
						at := slices.IndexFunc(change.Written, func(w autoscalingv1alpha1.ContainerResourcesRecord) bool { return w.Name == c.Name })
						if after[n].Name != v.Name || at < 0 {
							assert.Equal(t, views[n].Containers[m].Resources, c.Resources, "%s of %s", c.Name, after[n].Name)
							continue
						}
						want := change.Written[at].Requests
						assert.Zero(t, want.CPU.Cmp(*c.Resources.Requests.Cpu()), "%s: %s, not %s", c.Name, c.Resources.Requests.Cpu(), want.CPU)
						assert.Zero(t, want.Memory.Cmp(*c.Resources.Requests.Memory()), "%s: %s, not %s", c.Name, c.Resources.Requests.Memory(), want.Memory)
					}
				}
			})
			written[d.GroupKind().String()] = true
		}
	}
	for _, d := range k.registry.Definitions() {
		assert.True(t, written[d.GroupKind().String()], d.GroupKind())
	}
}

// Strimzi doesn't reconcile a Kafka with a cpu request of 0 anymore. For a
// Deployment nothing changes.
func TestEnvtest_IdleContainers(t *testing.T) {
	k := newKindsEnv(t, "topic-operator,app", "0.0001")
	obj := kafka(k.key.Namespace, "bus", "topicOperator")
	require.NoError(t, unstructured.SetNestedField(obj.Object, "1m", "spec", "entityOperator", "topicOperator", "resources", "requests", "cpu"))
	k.create(t, obj, nil)
	k.components(t, obj)
	analyzer := k.analyzer(func() time.Time { return time.Now().Add(time.Minute) })
	analyzer.TargetKinds = k.registry
	key := k.tailoring(t, "bus", autoscalingv1alpha1.TargetRef{
		APIVersion: "kafka.strimzi.io/v1", Kind: "Kafka", Name: "bus", Component: "entity-operator",
	})
	tl := k.reconcile(t, analyzer, key)
	require.NotNil(t, tl.Status.LastAnalysis)
	assert.Equal(t, "1m", tl.Status.LastAnalysis.Containers[0].Recommended.Requests.CPU.String())
	logger := logr.Discard()
	atelier := &autoscalingv1alpha1.Atelier{}
	assert.Equal(t, "1m", analyzer.writeBackGuard(t.Context(), tl, atelier, logger).MinCPU.String())

	web := k.reconcile(t, analyzer, k.key)
	require.NotNil(t, web.Status.LastAnalysis)
	assert.Nil(t, analyzer.writeBackGuard(t.Context(), web, atelier, logger).MinCPU)
}
