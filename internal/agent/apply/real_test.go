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
	"io"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/podvalues"
)

// kubeconfigEnv names the kubeconfig of a cluster that can be thrown away. The tests
// delete namespaces in it.
const kubeconfigEnv = "SARTOR_TEST_KUBECONFIG"

// slower gives a real kubelet its time.
var slower = timing{
	first: 5 * time.Second, firstMost: 3 * time.Minute, batch: time.Second, watch: 15 * time.Second, deferred: 10 * time.Second,
	blocked: 10 * time.Second, unready: 30 * time.Second, starting: time.Minute, stuck: 20 * time.Second, missing: 30 * time.Second, healthy: 0, keep: time.Hour,
	busy: 200 * time.Millisecond, idle: 500 * time.Millisecond, check: time.Second,
}

// real is a cluster with everything that envtest doesn't have: controllers, a scheduler
// and a kubelet.
type real struct {
	*world
	version string
	// api is what the cluster has, as the agent finds out itself.
	api  Support
	disc Discovery
	kube *kubernetes.Clientset
	// agent is the one that runs.
	agent *Applier
}

func realCluster(t *testing.T) *real {
	t.Helper()
	path := os.Getenv(kubeconfigEnv)
	if path == "" {
		t.Skip(kubeconfigEnv + " not set; there is no cluster to test with")
	}
	ctrllog.SetLogger(logr.Discard())
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	require.NoError(t, err)
	_, err = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{Paths: []string{"../../../config/crd/bases"}, ErrorIfPathMissing: true})
	require.NoError(t, err)
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	r := &real{world: &world{t: t, admin: admin, cfg: cfg}, kube: kubernetes.NewForConfigOrDie(cfg)}
	disc := discovery.NewDiscoveryClientForConfigOrDie(cfg)
	version, err := disc.ServerVersion()
	require.NoError(t, err)
	r.version, r.disc = version.GitVersion, disc
	r.api, err = Discover(t.Context(), disc)
	require.NoError(t, err)
	t.Logf("Kubernetes %s: %+v", r.version, r.api)

	r.clean()
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(&r.logs)
			var events corev1.EventList
			_ = admin.List(context.Background(), &events, client.InNamespace("shop"))
			for _, e := range events.Items {
				t.Log(e.LastTimestamp.Time, e.InvolvedObject.Name, e.Reason, e.Message)
			}
		}
	})
	require.NoError(t, admin.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}))
	files := []string{"namespace.yaml", "rbac.yaml", "apply_role.yaml"}
	if r.api.NewPods {
		files = append(files, "apply_policy.yaml")
	}
	for _, file := range files {
		r.apply(file)
	}
	return r
}

// needs skips a test that the cluster can't do.
func (r *real) needs(newPods bool) {
	r.t.Helper()
	switch {
	case !r.api.Resize:
		r.t.Skip("the cluster can't resize running pods")
	case newPods && !r.api.NewPods:
		r.t.Skip("the cluster can't give new pods other values")
	}
}

// clean removes what an earlier test has left.
func (r *real) clean() {
	r.t.Helper()
	policy, err := Policy()
	require.NoError(r.t, err)
	space := func(name string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	role := func(kind, namespace, name string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion("rbac.authorization.k8s.io/v1")
		u.SetKind(kind)
		u.SetNamespace(namespace)
		u.SetName(name)
		return u
	}
	objects := []client.Object{
		space("shop"), space(agentNamespace),
		role("ClusterRole", "", "sartor-agent"), role("ClusterRoleBinding", "", "sartor-agent"),
		role("ClusterRole", "", "sartor-agent-apply"),
		role("ClusterRole", "", "sartor-agent-apply-read"), role("ClusterRoleBinding", "", "sartor-agent-apply-read"),
		role("ClusterRole", "", "sartor-agent-nodes"), role("ClusterRoleBinding", "", "sartor-agent-nodes"),
		role("Role", "kube-system", "sartor-agent-nodes"), role("RoleBinding", "kube-system", "sartor-agent-nodes"),
	}
	if r.api.NewPods {
		objects = append(objects, policy, Binding([]string{"shop"}))
	}
	for _, o := range objects {
		require.NoError(r.t, client.IgnoreNotFound(r.admin.Delete(r.t.Context(), o)))
	}
	for _, o := range objects {
		require.Eventually(r.t, func() bool {
			err := r.admin.Get(r.t.Context(), client.ObjectKeyFromObject(o), o)
			return err != nil && client.IgnoreNotFound(err) == nil
		}, 3*time.Minute, 500*time.Millisecond, o.GetName())
	}
}

// runAgent starts an agent. The function that it returns stops it.
func (r *real) runAgent() (stop func()) {
	r.t.Helper()
	return r.runAgentWith(func(*timing) {})
}

func (r *real) runAgentWith(change func(*timing)) (stop func()) {
	r.t.Helper()
	floor, _ := podvalues.ParseResources("cpu=10m,memory=32Mi")
	a := New(Options{
		Client: r.client(), ClusterUID: uidOfCluster, KubernetesVersion: r.version, Namespaces: []string{"shop"},
		Limits: podvalues.Limits{MaxDecreasePercent: 50, Floor: floor}, Log: funcr.New(r.logs.add, funcr.Options{}),
		Discovery: r.disc,
	})
	a.timing, r.agent = slower, a
	change(&a.timing)
	return r.run(a)
}

// says prints the memory limit that the kernel knows. eats needs 90 MiB.
var (
	says = []string{"sh", "-c", "trap exit TERM; while :; do cat /sys/fs/cgroup/memory.max; sleep 1 & wait; done"}
	eats = []string{"python3", "-c", "import signal\nx = b'x' * (90 << 20)\nsignal.signal(signal.SIGTERM, lambda *a: exit())\nwhile 1: signal.pause()"}
)

// start creates a workload and waits for its pods.
func (r *real) start(kind, name string, replicas int32, v string, command []string) client.Object {
	r.t.Helper()
	labels := map[string]string{"app": name}
	image := "docker.io/library/busybox:1.36"
	if command[0] == "python3" {
		image = "docker.io/library/python:3.13-alpine"
	}
	meta := metav1.ObjectMeta{Namespace: "shop", Name: name}
	selector := &metav1.LabelSelector{MatchLabels: labels}
	template := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
		TerminationGracePeriodSeconds: ptr.To(int64(1)),
		Containers:                    []corev1.Container{{Name: "app", Image: image, Command: command, Resources: resourcesOf(v)}},
	}}
	var o client.Object
	switch kind {
	case "Deployment":
		o = &appsv1.Deployment{ObjectMeta: meta, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: selector, Template: template}}
	case "StatefulSet":
		o = &appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{Replicas: &replicas, Selector: selector, Template: template}}
	case "DaemonSet":
		o = &appsv1.DaemonSet{ObjectMeta: meta, Spec: appsv1.DaemonSetSpec{Selector: selector, Template: template}}
	}
	require.NoError(r.t, r.admin.Create(r.t.Context(), o))
	r.running(name, int(replicas))
	return o
}

// running waits until a workload has so many pods, all ready.
func (r *real) running(name string, count int) []corev1.Pod {
	r.t.Helper()
	var pods []corev1.Pod
	require.Eventually(r.t, func() bool {
		pods = nil
		for _, p := range r.pods("shop", name) {
			if p.DeletionTimestamp == nil && ready(&p) {
				pods = append(pods, p)
			}
		}
		return len(pods) == count
	}, 3*time.Minute, 200*time.Millisecond, name)
	return pods
}

func (r *real) change(kind string, o client.Object, id, from, to string) *agentv1.ApplyChange {
	d := &appsv1.Deployment{ObjectMeta: *metaOf(o)}
	d.Spec.Template.Spec.Containers = []corev1.Container{{Resources: resourcesOf(from)}}
	m := change(d, 1, from, to)
	m.Change, m.Workload.Kind = id, kind
	return m
}

func metaOf(o client.Object) *metav1.ObjectMeta {
	return &metav1.ObjectMeta{Namespace: o.GetNamespace(), Name: o.GetName(), UID: o.GetUID()}
}

func (r *real) reaches(key string, phase autoscalingv1alpha1.AppliedPhase) {
	r.t.Helper()
	if !assert.Eventually(r.t, func() bool { return r.record("shop").Workloads[key].Phase == phase }, 3*time.Minute, 100*time.Millisecond) {
		r.t.Fatalf("%s: %s: %+v", key, phase, r.record("shop").Workloads[key])
	}
}

// have waits until the kubelet has given all pods the values, and returns the pods.
func (r *real) have(name string, count int, want string) []corev1.Pod {
	r.t.Helper()
	var pods []corev1.Pod
	require.Eventually(r.t, func() bool {
		pods = r.running(name, count)
		for i := range pods {
			if brief(valuesOf(pods[i].Spec.Containers[0].Resources)) != want || busyWith(&pods[i]) ||
				r.api.Resize && given(&pods[i], pods[i].Spec.Containers[0].Name) != want {
				return false
			}
		}
		return true
	}, 2*time.Minute, 200*time.Millisecond, "%s: %s: %v", name, want, r.values(name))
	return pods
}

// lastLine is the newest line in the log of a pod.
func (r *real) lastLine(p *corev1.Pod) string {
	s, err := r.kube.CoreV1().Pods(p.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{TailLines: ptr.To(int64(1))}).Stream(r.t.Context())
	if err != nil {
		return err.Error()
	}
	defer func() { _ = s.Close() }()
	data, _ := io.ReadAll(s)
	return strings.TrimSpace(string(data))
}

func busyWith(p *corev1.Pod) bool {
	state, _ := resizing(p)
	return state != resizeDone
}

func restarted(pods []corev1.Pod) (n int32) {
	for i := range pods {
		n += pods[i].Status.ContainerStatuses[0].RestartCount
	}
	return n
}

func TestReal(t *testing.T) {
	r := realCluster(t)
	r.needs(true)
	if New(Options{KubernetesVersion: r.version}).evicts {
		r.apply("nodes_role.yaml") // Without it, running pods don't get more here.
	}
	stop := r.runAgent()
	const small, large = "50m//64Mi/64Mi", "30m//96Mi/96Mi"

	for kind, replicas := range map[string]int32{"Deployment": 3, "StatefulSet": 2, "DaemonSet": 1} {
		t.Run(kind, func(t *testing.T) {
			name := "all-" + strings.ToLower(kind)
			o := r.start(kind, name, replicas, small, says)
			require.NoError(t, r.admin.Get(t.Context(), client.ObjectKeyFromObject(o), o))
			generation := o.GetGeneration()
			require.NoError(t, r.agent.Apply(t.Context(), r.change(kind, o, name, small, large)))
			r.reaches(kind+"/"+name, autoscalingv1alpha1.AppliedDone)
			pods := r.have(name, int(replicas), large)
			assert.Zero(t, restarted(pods), "no container was restarted")
			assert.Eventually(t, func() bool { return r.lastLine(&pods[0]) == fmt.Sprint(96<<20) }, 20*time.Second, 500*time.Millisecond, "the kernel has it")
			require.NoError(t, r.admin.Get(t.Context(), client.ObjectKeyFromObject(o), o))
			assert.Equal(t, generation, o.GetGeneration(), "the workload is as it was")

			old := pods[0].UID
			require.NoError(t, r.admin.Delete(t.Context(), &pods[0]))
			require.Eventually(t, func() bool {
				pods = r.running(name, int(replicas))
				for _, p := range pods {
					if p.UID == old {
						return false
					}
				}
				return true
			}, time.Minute, 200*time.Millisecond)
			r.have(name, int(replicas), large)

			require.NoError(t, r.agent.Undo(t.Context(), &agentv1.UndoChange{
				ClusterUid: uidOfCluster, Change: name,
				Workload: &agentv1.WorkloadRef{Kind: kind, Namespace: "shop", Name: name, Uid: string(o.GetUID())},
			}))
			r.reaches(kind+"/"+name, autoscalingv1alpha1.AppliedUndone)
			// Less memory only comes with a new pod.
			pods = r.running(name, int(replicas))
			assert.Zero(t, restarted(pods))
			for _, p := range pods {
				assert.Equal(t, "50m//96Mi/96Mi", brief(valuesOf(p.Spec.Containers[0].Resources)))
			}
		})
	}

	// A pod that needs 90 MiB is created with a limit of 80 MiB, and is killed.
	t.Run("out of memory", func(t *testing.T) {
		const enough, tooLittle = "50m//160Mi/160Mi", "50m//80Mi/80Mi"
		o := r.start("Deployment", "eats", 2, enough, eats)
		require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "eats", enough, tooLittle)))
		r.reaches("Deployment/eats", autoscalingv1alpha1.AppliedWaiting)
		pods := r.have("eats", 2, enough)
		assert.Zero(t, restarted(pods), "running pods keep their memory")

		require.NoError(t, r.admin.Delete(t.Context(), &pods[0]))
		began := time.Now()
		r.reaches("Deployment/eats", autoscalingv1alpha1.AppliedUndone)
		t.Log("taken back", time.Since(began).Round(time.Millisecond), "after the deletion:", r.record("shop").Workloads["Deployment/eats"].Reason)
		pods = r.have("eats", 2, enough)
		t.Log("all pods work", time.Since(began).Round(time.Millisecond), "after the deletion, restarts:", restarted(pods))
		assert.NotZero(t, restarted(pods), "it was really killed")
	})

	// The command of the documentation works without the agent. Afterwards nothing changes any
	// more, also when the agent is back.
	t.Run("stopped while the agent is away", func(t *testing.T) {
		const from, to = "50m//64Mi/64Mi", "30m//64Mi/64Mi"
		o := r.start("Deployment", "stops", 2, from, says)
		require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "stops", from, to)))
		r.reaches("Deployment/stops", autoscalingv1alpha1.AppliedDone)
		pods := r.have("stops", 2, to)
		stop()
		r.stop()
		time.Sleep(2 * time.Second)
		require.NoError(t, r.admin.Delete(t.Context(), &pods[0]))
		mixed := func() bool {
			got := map[string]bool{}
			for _, p := range r.running("stops", 2) {
				got[brief(valuesOf(p.Spec.Containers[0].Resources))] = p.UID == pods[1].UID
			}
			return maps.Equal(got, map[string]bool{from: false, to: true})
		}
		require.Eventually(t, mixed, time.Minute, 200*time.Millisecond, "the new pod is as the workload says")
		stop = r.runAgent()
		time.Sleep(5 * time.Second)
		assert.True(t, mixed())
		assert.Zero(t, restarted(r.running("stops", 2)))
		require.Error(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "again", from, to)))
	})
}

// Things that happen while the values of a change that is long over are still in use.
func TestReal_Later(t *testing.T) {
	r := realCluster(t)
	r.needs(true)
	if New(Options{KubernetesVersion: r.version}).evicts {
		r.apply("nodes_role.yaml")
	}
	r.runAgent()
	replace := func(name string) {
		t.Helper()
		pods := r.pods("shop", name)
		require.NoError(t, r.admin.Delete(t.Context(), &pods[0]))
	}
	entry := func(name string) autoscalingv1alpha1.AppliedWorkload {
		return r.record("shop").Workloads["Deployment/"+name]
	}

	// It needs 90 MiB. The first change gives new pods 80, and the second one only takes cpu.
	t.Run("out of memory after another change", func(t *testing.T) {
		const git, one, two = "50m//160Mi/160Mi", "50m//80Mi/80Mi", "40m//80Mi/80Mi"
		o := r.start("Deployment", "eats", 2, git, eats)
		require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "c1", git, one)))
		r.reaches("Deployment/eats", autoscalingv1alpha1.AppliedWaiting)
		m := r.change("Deployment", o, "c2", one, two)
		m.Revision, m.Containers[0].Template = 2, message(git)
		require.NoError(t, r.agent.Apply(t.Context(), m))
		require.Eventually(t, func() bool { e := entry("eats"); return e.Change == "c2" && e.Phase == waiting }, time.Minute, 200*time.Millisecond)
		began := time.Now()
		replace("eats")
		r.reaches("Deployment/eats", autoscalingv1alpha1.AppliedUndone)
		t.Log("taken back", time.Since(began).Round(time.Millisecond), "after the deletion:", entry("eats").Reason)
		pods := r.have("eats", 2, git)
		assert.NotZero(t, restarted(pods), "it was really killed")
	})
	t.Run("a new LimitRange", func(t *testing.T) {
		const git, to = "100m//64Mi/64Mi", "50m//64Mi/64Mi"
		o := r.start("Deployment", "rules", 2, git, says)
		require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "c1", git, to)))
		r.reaches("Deployment/rules", autoscalingv1alpha1.AppliedDone)
		rule := &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "least"},
			Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{Type: corev1.LimitTypeContainer, Min: resourcesOf("80m//0/0").Requests}}}}
		require.NoError(t, r.admin.Create(t.Context(), rule))
		replace("rules")
		r.reaches("Deployment/rules", autoscalingv1alpha1.AppliedUndone)
		assert.Equal(t, reasonLimitRange, entry("rules").Reason)
		r.have("rules", 2, git)
		require.NoError(t, r.admin.Delete(t.Context(), rule))
	})
	// What Kubernetes says about it is only in the status of the workload.
	t.Run("a new admission policy", func(t *testing.T) {
		const git, to = "100m//64Mi/64Mi", "50m//64Mi/64Mi"
		o := r.start("Deployment", "policed", 2, git, says)
		require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "c1", git, to)))
		r.reaches("Deployment/policed", autoscalingv1alpha1.AppliedDone)
		meta := metav1.ObjectMeta{Name: "sartor-test-least"}
		policy := &admissionv1.ValidatingAdmissionPolicy{ObjectMeta: meta, Spec: admissionv1.ValidatingAdmissionPolicySpec{
			MatchConstraints: &admissionv1.MatchResources{ResourceRules: []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
				Operations: []admissionv1.OperationType{admissionv1.Create}, Rule: admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
			}}}},
			Validations: []admissionv1.Validation{{Expression: "!object.metadata.name.startsWith('policed') || quantity(object.spec.containers[0].resources.requests.cpu).compareTo(quantity('80m')) >= 0", Message: "at least 80m"}},
		}}
		binding := &admissionv1.ValidatingAdmissionPolicyBinding{ObjectMeta: meta, Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName: meta.Name, ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		}}
		t.Cleanup(func() {
			_ = r.admin.Delete(context.Background(), binding)
			_ = r.admin.Delete(context.Background(), policy)
		})
		require.NoError(t, r.admin.Create(t.Context(), policy))
		require.NoError(t, r.admin.Create(t.Context(), binding))
		time.Sleep(10 * time.Second) // Until Kubernetes uses it.
		replace("policed")
		r.reaches("Deployment/policed", autoscalingv1alpha1.AppliedUndone)
		assert.Equal(t, reasonRejected, entry("policed").Reason)
		assert.Contains(t, entry("policed").Message, "at least 80m")
		r.have("policed", 2, git)
	})
	t.Run("resources for the pod in Git", func(t *testing.T) {
		const git, to = "100m//64Mi/64Mi", "150m//96Mi/96Mi"
		require.NoError(t, r.agent.Brake(t.Context(), brake(agentv1.Brake_BRAKE_NONE, "b")), "the third change that did harm has paused all of them")
		o := r.start("Deployment", "podwide", 2, git, says)
		require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "c1", git, to)))
		r.reaches("Deployment/podwide", autoscalingv1alpha1.AppliedDone)
		d := &appsv1.Deployment{}
		require.NoError(t, r.admin.Get(t.Context(), client.ObjectKeyFromObject(o), d))
		d.Spec.Template.Spec.Resources = new(resourcesOf("120m//80Mi/80Mi"))
		require.NoError(t, r.admin.Update(t.Context(), d))
		r.reaches("Deployment/podwide", autoscalingv1alpha1.AppliedSuperseded)
		r.have("podwide", 2, git)
	})
}

// Others fill the quota, so a pod can't come back. That isn't because of less than before, and the
// values stay.
func TestReal_QuotaOfOthers(t *testing.T) {
	for kind, replicas := range map[string]int32{"Deployment": 2, "StatefulSet": 2, "DaemonSet": 1} {
		t.Run(kind, func(t *testing.T) {
			r := realCluster(t)
			r.needs(true)
			r.runAgent()
			const git, to = "100m//64Mi/64Mi", "50m//64Mi/64Mi"
			entry := func() autoscalingv1alpha1.AppliedWorkload { return r.record("shop").Workloads[kind+"/cart"] }
			o := r.start(kind, "cart", replicas, git, says)
			require.NoError(t, r.agent.Apply(t.Context(), r.change(kind, o, "c1", git, to)))
			r.reaches(kind+"/cart", done)

			full := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "full"},
				Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{corev1.ResourcePods: *resource.NewQuantity(int64(replicas)-1, resource.DecimalSI)}}}
			require.NoError(t, r.admin.Create(t.Context(), full))
			require.Eventually(t, func() bool {
				return r.admin.Get(t.Context(), client.ObjectKeyFromObject(full), full) == nil && len(full.Status.Used) > 0
			}, time.Minute, 200*time.Millisecond)
			replace := func() {
				t.Helper()
				require.NoError(t, r.admin.Delete(t.Context(), &r.pods("shop", "cart")[0]))
			}
			replace()
			time.Sleep(slower.missing + 45*time.Second)
			assert.Len(t, r.pods("shop", "cart"), int(replicas)-1)
			assert.Equal(t, done, entry().Phase, entry().Message)
			assert.True(t, entry().Active)
			require.NoError(t, r.admin.Delete(t.Context(), full))
			r.have("cart", int(replicas), to)
		})
	}
}

// The node has no room for more. No pod may be evicted for it, which Kubernetes does from
// version 1.38.
func TestReal_FullNode(t *testing.T) {
	r := realCluster(t)
	r.needs(false)
	var nodes corev1.NodeList
	require.NoError(t, r.admin.List(t.Context(), &nodes))
	require.Len(t, nodes.Items, 1, "the test needs a cluster with one node")
	const from, to = "100m//64Mi/64Mi", "600m//64Mi/64Mi"
	o := r.start("Deployment", "cart", 1, from, says)
	free := nodes.Items[0].Status.Allocatable.Cpu().MilliValue()
	var all corev1.PodList
	require.NoError(t, r.admin.List(t.Context(), &all))
	for _, p := range all.Items {
		for _, c := range p.Spec.Containers {
			free -= c.Resources.Requests.Cpu().MilliValue()
		}
	}
	fill := resource.NewMilliQuantity(free-200, resource.DecimalSI).String()
	r.start("Deployment", "fills", 1, fill+"//32Mi/32Mi", says)
	same := func(name string, before []corev1.Pod) {
		t.Helper()
		after := r.running(name, 1)
		assert.Equal(t, before[0].UID, after[0].UID)
		assert.Zero(t, restarted(after))
	}
	filling, cart := r.running("fills", 1), r.running("cart", 1)
	stop := r.runAgent()
	require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "c1", from, to)))
	notice := func() string {
		w := r.record("shop").Workloads["Deployment/cart"]
		var out string
		for _, n := range w.Notices {
			out += n.Reason + ": " + n.Message + "\n"
		}
		return out
	}
	require.Eventually(t, func() bool { return notice() != "" }, time.Minute, 200*time.Millisecond)
	t.Log("without the permission for nodes:", notice())
	time.Sleep(15 * time.Second)
	r.have("cart", 1, from)
	same("fills", filling)
	same("cart", cart)
	stop()

	r.apply("nodes_role.yaml")
	r.runAgent()
	require.Eventually(t, func() bool { return strings.HasPrefix(notice(), reasonNoRoom) }, time.Minute, 200*time.Millisecond)
	t.Log("with it:", notice())
	assert.False(t, r.record("shop").Workloads["Deployment/cart"].Active)
	same("fills", filling)
	r.have("cart", 1, from)

	require.NoError(t, r.admin.Delete(t.Context(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "fills"}}))
	r.have("cart", 1, to)
	same("cart", cart)
	r.reaches("Deployment/cart", autoscalingv1alpha1.AppliedDone)
}

// No new pod gets values before one has run with them for long enough and is ready.
func TestReal_FirstPodTrial(t *testing.T) {
	const key = "Deployment/cart"
	const from, to = "100m//64Mi/64Mi", "200m//64Mi/64Mi"
	entry := func(r *real) autoscalingv1alpha1.AppliedWorkload { return r.record("shop").Workloads[key] }
	// untried makes sure that the change doesn't reach new pods for longer than a trial takes.
	untried := func(r *real) {
		r.t.Helper()
		assert.Never(r.t, func() bool { e := entry(r); return e.Active || e.ActiveAt != nil || e.TriedAt != nil }, 15*time.Second, 200*time.Millisecond)
		assert.Equal(r.t, autoscalingv1alpha1.AppliedFirst, entry(r).Phase)
	}

	// drain evicts the first pod from a node that takes no new ones.
	for name, tt := range map[string]struct{ from, to string }{
		"more":           {from, to},
		"less processor": {to, from},
	} {
		t.Run("drain/"+name, func(t *testing.T) {
			r := realCluster(t)
			r.needs(true)
			r.apply("nodes_role.yaml")
			o := r.start("Deployment", "cart", 1, tt.from, says)
			before := r.running("cart", 1)
			cordon := func(on bool) {
				t.Helper()
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: before[0].Spec.NodeName}}
				require.NoError(t, r.admin.Patch(context.Background(), node, client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"spec":{"unschedulable":%t}}`, on))))
			}
			r.runAgentWith(func(t *timing) { t.first = 10 * time.Second })
			require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "c1", tt.from, tt.to)))
			r.have("cart", 1, tt.to)
			t.Cleanup(func() { cordon(false) })
			cordon(true)
			require.NoError(t, r.kube.CoreV1().Pods("shop").EvictV1(t.Context(), &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: before[0].Name}}))
			require.Eventually(t, func() bool {
				pods := r.pods("shop", "cart")
				return len(pods) == 1 && pods[0].UID != before[0].UID && pods[0].Status.Phase == corev1.PodPending && entry(r).Phase == autoscalingv1alpha1.AppliedFirst
			}, time.Minute, 200*time.Millisecond)
			untried(r)
			assert.Equal(t, tt.from, brief(valuesOf(r.pods("shop", "cart")[0].Spec.Containers[0].Resources)))

			cordon(false)
			after := r.have("cart", 1, tt.to)
			assert.NotEqual(t, before[0].UID, after[0].UID)
			r.reaches(key, autoscalingv1alpha1.AppliedDone)
			assert.Zero(t, restarted(r.running("cart", 1)))
			assert.NotNil(t, entry(r).TriedAt)
		})
	}

	t.Run("full node", func(t *testing.T) {
		r := realCluster(t)
		r.needs(true)
		r.apply("nodes_role.yaml")
		var nodes corev1.NodeList
		require.NoError(t, r.admin.List(t.Context(), &nodes))
		most := fmt.Sprintf("%dm//64Mi/64Mi", nodes.Items[0].Status.Allocatable.Cpu().MilliValue()-10)
		o := r.start("Deployment", "cart", 1, from, says)
		r.runAgentWith(func(t *timing) { t.firstMost = 30 * time.Second })
		require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "c1", from, most)))
		r.reaches(key, autoscalingv1alpha1.AppliedFirst)
		untried(r)
		r.reaches(key, autoscalingv1alpha1.AppliedFailed)
		assert.Equal(t, notPossibleP, entry(r).Reason)
		assert.Contains(t, entry(r).Message, "no room")
		assert.Nil(t, entry(r).ActiveAt)
		require.NoError(t, r.admin.Delete(t.Context(), &r.running("cart", 1)[0]))
		r.have("cart", 1, from)
	})

	t.Run("not ready at the end", func(t *testing.T) {
		r := realCluster(t)
		r.needs(true)
		r.apply("nodes_role.yaml")
		const gate = "example.com/works"
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "cart"}, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "cart"}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "cart"}}, Spec: corev1.PodSpec{
				TerminationGracePeriodSeconds: ptr.To(int64(1)), ReadinessGates: []corev1.PodReadinessGate{{ConditionType: gate}},
				Containers: []corev1.Container{{Name: "app", Image: "docker.io/library/busybox:1.36", Command: says, Resources: resourcesOf(from)}},
			}},
		}}
		require.NoError(t, r.admin.Create(t.Context(), d))
		works := func(status corev1.ConditionStatus) {
			t.Helper()
			require.Eventually(t, func() bool {
				pods := r.pods("shop", "cart")
				if len(pods) != 1 || pods[0].Status.Phase != corev1.PodRunning {
					return false
				}
				_, err := r.kube.CoreV1().Pods("shop").Patch(t.Context(), pods[0].Name, types.StrategicMergePatchType,
					fmt.Appendf(nil, `{"status":{"conditions":[{"type":%q,"status":%q}]}}`, gate, status), metav1.PatchOptions{}, "status")
				return err == nil
			}, time.Minute, 200*time.Millisecond)
		}
		works(corev1.ConditionTrue)
		r.running("cart", 1)
		r.runAgentWith(func(t *timing) { t.first = 10 * time.Second })
		require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", d, "c1", from, to)))
		r.have("cart", 1, to)
		works(corev1.ConditionFalse)
		untried(r)
		works(corev1.ConditionTrue)
		r.reaches(key, autoscalingv1alpha1.AppliedDone)
		assert.NotNil(t, entry(r).TriedAt)
	})

	t.Run("less memory", func(t *testing.T) {
		r := realCluster(t)
		r.needs(true)
		const less = "100m//48Mi/48Mi"
		o := r.start("Deployment", "cart", 1, from, says)
		r.runAgent()
		require.NoError(t, r.agent.Apply(t.Context(), r.change("Deployment", o, "c1", from, less)))
		r.reaches(key, autoscalingv1alpha1.AppliedWaiting)
		assert.True(t, entry(r).Active)
		assert.Never(t, func() bool { return entry(r).TriedAt != nil }, 10*time.Second, 200*time.Millisecond)
		require.NoError(t, r.admin.Delete(t.Context(), &r.running("cart", 1)[0]))
		r.have("cart", 1, less)
		require.Eventually(t, func() bool { return entry(r).TriedAt != nil }, time.Minute, 200*time.Millisecond)
	})
}
