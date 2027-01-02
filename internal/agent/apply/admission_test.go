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
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

var scheme = runtime.NewScheme()

func init() {
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	if err := autoscalingv1alpha1.AddToScheme(scheme); err != nil {
		panic(err)
	}
}

// apiServer starts a real API server without a kubelet and without controllers.
func apiServer(t *testing.T) (*rest.Config, client.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; envtest binaries unavailable")
	}
	t.Parallel()
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	return cfg, c
}

func quantityOf(s string) *resource.Quantity {
	if s == "" {
		return nil
	}
	q := resource.MustParse(s)
	return &q
}

// parsed reads "cpu request/cpu limit/memory request/memory limit".
func parsed(s string) values {
	p := strings.Split(s, "/")
	return values{CPURequest: quantityOf(p[0]), CPULimit: quantityOf(p[1]), MemoryRequest: quantityOf(p[2]), MemoryLimit: quantityOf(p[3])}
}

func resourcesOf(s string) corev1.ResourceRequirements { return requirements(parsed(s)) }

func brief(v values) string {
	show := func(q *resource.Quantity) string {
		if q == nil {
			return ""
		}
		return q.String()
	}
	return strings.Join([]string{show(v.CPURequest), show(v.CPULimit), show(v.MemoryRequest), show(v.MemoryLimit)}, "/")
}

// podOf is a pod as the controller of a workload makes it. containers are name=values.
func podOf(namespace, kind, name string, containers ...string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Labels: map[string]string{"app": name[:min(len(name), 63)]}}}
	switch kind {
	case "Deployment":
		p.GenerateName, p.Labels["pod-template-hash"] = name+"-5d4f8c7b9-", "5d4f8c7b9"
	case "StatefulSet":
		p.GenerateName, p.Name = name+"-", name+"-0"
		p.Labels["controller-revision-hash"], p.Labels["statefulset.kubernetes.io/pod-name"] = name+"-6b7", name+"-0"
	case "DaemonSet":
		p.GenerateName, p.Labels["controller-revision-hash"] = name+"-", "6b7"
	}
	for _, c := range containers {
		n, v, _ := strings.Cut(c, "=")
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: n, Image: "app", Resources: resourcesOf(v)})
	}
	return p
}

func entryOf(change string, containers map[string][2]string) autoscalingv1alpha1.AppliedWorkload {
	e := autoscalingv1alpha1.AppliedWorkload{
		UID: "u", Change: change, Revision: 1, Active: true, Phase: autoscalingv1alpha1.AppliedDone, Since: metav1.Now(), StartBefore: metav1.Now(),
		Containers: map[string]autoscalingv1alpha1.AppliedContainer{},
	}
	for name, v := range containers {
		to := parsed(v[1])
		e.Containers[name] = autoscalingv1alpha1.AppliedContainer{Template: parsed(v[0]), From: parsed(v[0]), To: to, NewPods: &to}
	}
	return e
}

func install(t *testing.T, c client.Client, namespaces ...string) {
	t.Helper()
	p, err := Policy()
	require.NoError(t, err)
	require.NoError(t, c.Create(t.Context(), p))
	require.NoError(t, c.Create(t.Context(), Binding(namespaces)))
}

func namespaceNamed(t *testing.T, c client.Client, name string) {
	t.Helper()
	require.NoError(t, c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	// Without a controller nobody makes it, and pods need it.
	require.NoError(t, c.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: name}}))
}

// created creates a pod until the policy knows the record, and returns its values.
func created(t *testing.T, c client.Client, pod *corev1.Pod, want []string, change string) {
	t.Helper()
	assert.EventuallyWithT(t, func(t *assert.CollectT) {
		p := pod.DeepCopy()
		if !assert.NoError(t, c.Create(context.Background(), p)) {
			return
		}
		defer func() { _ = c.Delete(context.Background(), p, client.GracePeriodSeconds(0)) }()
		got := make([]string, 0, len(p.Spec.Containers))
		for _, c := range p.Spec.Containers {
			got = append(got, brief(valuesOf(c.Resources)))
		}
		assert.Equal(t, want, got)
		assert.Equal(t, change, p.Annotations[AnnotationChange])
	}, 15*time.Second, 200*time.Millisecond)
}

func TestPolicy(t *testing.T) {
	_, c := apiServer(t)
	install(t, c, "shop", "defaults")
	namespaceNamed(t, c, "shop")
	namespaceNamed(t, c, "other")
	namespaceNamed(t, c, "defaults")
	require.NoError(t, c.Create(t.Context(), &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Name: "defaults", Namespace: "defaults"},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type: corev1.LimitTypeContainer, DefaultRequest: resourcesOf("100m///").Requests, Default: resourcesOf("//256Mi/256Mi").Limits,
		}}},
	}))

	const before, after = "200m//256Mi/256Mi", "80m//160Mi/160Mi"
	long := strings.Repeat("a", 180)
	record := &autoscalingv1alpha1.AppliedResources{
		ObjectMeta: metav1.ObjectMeta{Name: "applied", Namespace: "shop"},
		Workloads: map[string]autoscalingv1alpha1.AppliedWorkload{
			"Deployment/cart":     entryOf("c1", map[string][2]string{"app": {before, after}}),
			"StatefulSet/cart":    entryOf("c2", map[string][2]string{"app": {before, "90m//160Mi/160Mi"}}),
			"DaemonSet/cart":      entryOf("c3", map[string][2]string{"app": {before, "70m//160Mi/160Mi"}}),
			"Deployment/two":      entryOf("c4", map[string][2]string{"app": {before, after}, "log": {"10m///", "20m///"}}),
			"Deployment/bare":     entryOf("c5", map[string][2]string{"app": {"///", "50m//64Mi/64Mi"}}),
			"Deployment/limits":   entryOf("c6", map[string][2]string{"app": {"1/2/256Mi/", "500m/1/300Mi/400Mi"}}),
			"Deployment/" + long:  entryOf("c7", map[string][2]string{"app": {before, after}}),
			"Deployment/inactive": entryOf("c8", map[string][2]string{"app": {before, after}}),
		},
	}
	inactive := record.Workloads["Deployment/inactive"]
	inactive.Active = false
	record.Workloads["Deployment/inactive"] = inactive
	require.NoError(t, c.Create(t.Context(), record))
	other := record.DeepCopy()
	other.ResourceVersion, other.Namespace = "", "other"
	require.NoError(t, c.Create(t.Context(), other))
	require.NoError(t, c.Create(t.Context(), &autoscalingv1alpha1.AppliedResources{
		ObjectMeta: metav1.ObjectMeta{Name: "applied", Namespace: "defaults"},
		Workloads: map[string]autoscalingv1alpha1.AppliedWorkload{
			"Deployment/cart": entryOf("d1", map[string][2]string{"app": {"100m//256Mi/256Mi", "50m//200Mi/200Mi"}}),
		},
	}))

	forged := podOf("shop", "Deployment", "cart", "app="+before)
	forged.Labels["pod-template-hash"] = "other"
	job := podOf("shop", "DaemonSet", "cart", "app="+before)
	delete(job.Labels, "controller-revision-hash")
	named := podOf("shop", "Deployment", "cart", "app="+before)
	named.GenerateName, named.Name = "", "cart-by-hand"
	bare := podOf("shop", "Deployment", "bare", "app=///")
	bare.Labels = nil
	for name, tt := range map[string]struct {
		pod    *corev1.Pod
		want   []string
		change string
	}{
		"deployment":        {podOf("shop", "Deployment", "cart", "app="+before), []string{after}, "c1"},
		"stateful set":      {podOf("shop", "StatefulSet", "cart", "app="+before), []string{"90m//160Mi/160Mi"}, "c2"},
		"daemon set":        {podOf("shop", "DaemonSet", "cart", "app="+before), []string{"70m//160Mi/160Mi"}, "c3"},
		"other notation":    {podOf("shop", "Deployment", "cart", "app=0.2//268435456/256Mi"), []string{after}, "c1"},
		"sidecar":           {podOf("shop", "Deployment", "cart", "app="+before, "proxy=1//1Gi/"), []string{after, "1//1Gi/"}, "c1"},
		"two containers":    {podOf("shop", "Deployment", "two", "app="+before, "log=10m///"), []string{after, "20m///"}, "c4"},
		"one is different":  {podOf("shop", "Deployment", "two", "app="+before, "log=11m///"), []string{before, "11m///"}, ""},
		"one is missing":    {podOf("shop", "Deployment", "two", "app="+before), []string{before}, ""},
		"nothing set":       {podOf("shop", "Deployment", "bare", "app=///"), []string{"50m//64Mi/64Mi"}, "c5"},
		"now something set": {podOf("shop", "Deployment", "bare", "app=///1Gi"), []string{"//1Gi/1Gi"}, ""},
		"limit added":       {podOf("shop", "Deployment", "limits", "app=1/2/256Mi/"), []string{"500m/1/300Mi/400Mi"}, "c6"},
		"changed in git":    {podOf("shop", "Deployment", "cart", "app=300m//256Mi/256Mi"), []string{"300m//256Mi/256Mi"}, ""},
		"limit in git":      {podOf("shop", "Deployment", "cart", "app=200m/1/256Mi/256Mi"), []string{"200m/1/256Mi/256Mi"}, ""},
		"long name":         {podOf("shop", "Deployment", long, "app="+before), []string{after}, "c7"},
		"not active":        {podOf("shop", "Deployment", "inactive", "app="+before), []string{before}, ""},
		"unknown":           {podOf("shop", "Deployment", "unknown", "app="+before), []string{before}, ""},
		"other hash":        {forged, []string{before}, ""},
		"no revision":       {job, []string{before}, ""},
		"by hand":           {named, []string{before}, ""},
		"no labels":         {bare, []string{"///"}, ""},
		"other namespace":   {podOf("other", "Deployment", "cart", "app="+before), []string{before}, ""},
		"limit range":       {podOf("defaults", "Deployment", "cart", "app=///"), []string{"50m//200Mi/200Mi"}, "d1"},
	} {
		t.Run(name, func(t *testing.T) { created(t, c, tt.pod, tt.want, tt.change) })
	}

	t.Run("fake label", func(t *testing.T) {
		// Kubernetes sets the label itself.
		ns := &corev1.Namespace{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "other"}, ns))
		ns.Labels[corev1.LabelMetadataName] = "shop"
		_ = c.Update(t.Context(), ns)
		created(t, c, podOf("other", "Deployment", "cart", "app="+before), []string{before}, "")
	})
	t.Run("stopped", func(t *testing.T) {
		stop := client.RawPatch("application/merge-patch+json", []byte(`{"stopped":true,"stoppedBy":null}`))
		require.NoError(t, c.Patch(t.Context(), record, stop))
		created(t, c, podOf("shop", "Deployment", "cart", "app="+before), []string{before}, "")
	})
}

// Somebody with the right to it writes nonsense into the record. Pods have to start.
func TestPolicy_BrokenRecords(t *testing.T) {
	_, c := apiServer(t)
	install(t, c, "shop")
	namespaceNamed(t, c, "shop")
	const before = "200m//256Mi/256Mi"
	put := func(t *testing.T, e autoscalingv1alpha1.AppliedWorkload) error {
		t.Helper()
		_ = c.DeleteAllOf(t.Context(), &autoscalingv1alpha1.AppliedResources{}, client.InNamespace("shop"))
		return c.Create(t.Context(), &autoscalingv1alpha1.AppliedResources{
			ObjectMeta: metav1.ObjectMeta{Name: "applied", Namespace: "shop"},
			Workloads: map[string]autoscalingv1alpha1.AppliedWorkload{
				"Deployment/cart": e,
				// It says when the policy has read the record.
				"Deployment/probe": entryOf("p", map[string][2]string{"app": {before, "100m//256Mi/256Mi"}}),
			},
		})
	}
	for name, to := range map[string]string{
		"request above limit": "200m//512Mi/256Mi", "cpu above limit": "2/1/256Mi/256Mi", "zero": "0//256Mi/256Mi", "zero limit": "100m/0/256Mi/256Mi",
		"negative": "-1//256Mi/256Mi", "negative memory": "100m//-1/256Mi", "limit left out": "100m//512Mi/", "request left out": "100m///100Mi",
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, put(t, entryOf("c", map[string][2]string{"app": {before, to}})))
			created(t, c, podOf("shop", "Deployment", "probe", "app="+before), []string{"100m//256Mi/256Mi"}, "p")
			created(t, c, podOf("shop", "Deployment", "cart", "app="+before), []string{before}, "")
		})
	}
	t.Run("unreadable", func(t *testing.T) {
		require.NoError(t, put(t, entryOf("c", map[string][2]string{"app": {before, before}})))
		record := &autoscalingv1alpha1.AppliedResources{ObjectMeta: metav1.ObjectMeta{Name: "applied", Namespace: "shop"}}
		bad := `{"workloads":{"Deployment/cart":{"containers":{"app":{"newPods":{"cpuRequest":"a lot"}}}}}}`
		assert.Error(t, c.Patch(t.Context(), record, client.RawPatch("application/merge-patch+json", []byte(bad))))
	})
	t.Run("too many", func(t *testing.T) {
		many := &autoscalingv1alpha1.AppliedResources{ObjectMeta: metav1.ObjectMeta{Name: "applied", Namespace: "default"}, Workloads: map[string]autoscalingv1alpha1.AppliedWorkload{}}
		for i := range 201 {
			many.Workloads[fmt.Sprint("Deployment/a", i)] = entryOf("c", nil)
		}
		assert.Error(t, c.Create(t.Context(), many))
	})
	t.Run("other name", func(t *testing.T) {
		assert.Error(t, c.Create(t.Context(), &autoscalingv1alpha1.AppliedResources{ObjectMeta: metav1.ObjectMeta{Name: "mine", Namespace: "shop"}}))
	})
}

func TestSamePolicy(t *testing.T) {
	_, c := apiServer(t)
	install(t, c, "shop", "blog")
	ours, err := Policy()
	require.NoError(t, err)
	installed, bound := ours.DeepCopy(), Binding(nil)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(installed), installed))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(bound), bound))
	assert.True(t, samePolicy(ours, installed))
	assert.True(t, sameBinding([]string{"blog", "shop"}, bound))
	assert.False(t, sameBinding([]string{"shop"}, bound))
	assert.False(t, sameBinding([]string{"shop", "blog", "news"}, bound))

	fail := installed.DeepCopy()
	*fail.Spec.FailurePolicy = "Fail"
	assert.False(t, samePolicy(ours, fail))
	other := installed.DeepCopy()
	other.Spec.Mutations[0].ApplyConfiguration.Expression = "Object{}"
	assert.False(t, samePolicy(ours, other))
	narrow := installed.DeepCopy()
	narrow.Spec.MatchConstraints.ObjectSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}
	assert.False(t, samePolicy(ours, narrow))
	some := bound.DeepCopy()
	some.Spec.MatchResources.ObjectSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"a": "b"}}
	assert.False(t, sameBinding([]string{"blog", "shop"}, some))
	some = bound.DeepCopy()
	some.Spec.ParamRef.Name = "other"
	assert.False(t, sameBinding([]string{"blog", "shop"}, some))
}

// The file that people install is the one the agent has.
func TestPolicy_File(t *testing.T) {
	data, err := os.ReadFile("../../../config/agent/apply_policy.yaml")
	require.NoError(t, err)
	policy, binding, ok := strings.Cut(string(data), "\n---\n")
	require.True(t, ok)
	assert.Contains(t, policy+"\n", string(admissionYAML))
	want, got := Binding([]string{"shop"}), &admissionv1.MutatingAdmissionPolicyBinding{}
	require.NoError(t, yaml.UnmarshalStrict([]byte(binding), got))
	assert.Equal(t, want, got)
}
