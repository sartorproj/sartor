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

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

const (
	// kubeconfigEnv names the kubeconfig of a cluster that can be thrown away.
	kubeconfigEnv = "SARTOR_TEST_KUBECONFIG"
	// realWait is longer than the agent watches the first pod.
	realWait = 15 * time.Minute
	agentIn  = "sartor-agent"
	// other is a namespace where the agent changes nothing, but records what others do.
	other = "sartor-test-other"
)

// whole is a server and an agent as they are released, in processes of their own, and a cluster
// with everything. Only the usage of the pods is made up.
type whole struct {
	*asking
	kube          client.Client
	binaries, dir string
	server, agent *process
	usage         atomic.Pointer[fleettest.Prometheus]
	started       time.Time
	// agentEnv and agentArgs are what the agent gets besides what it always needs.
	agentEnv, agentArgs []string
}

type process struct {
	stop context.CancelFunc
	done chan struct{}
}

// run starts a program, whose log goes to a file. When it ends by itself, it is started again, as
// Kubernetes does.
func (r *whole) run(name string, env []string, args ...string) *process {
	r.Helper()
	ctx, stop := context.WithCancel(context.WithoutCancel(r.Context()))
	p := &process{stop: stop, done: make(chan struct{})}
	path := filepath.Join(r.dir, name+".log")
	log, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(r, err)
	start := func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, filepath.Join(r.binaries, name), args...) // Kills it when ctx ends.
		cmd.Env, cmd.Stdout, cmd.Stderr = append(os.Environ(), env...), log, log
		return cmd
	}
	cmd := start()
	require.NoError(r, cmd.Start())
	go func() {
		defer close(p.done)
		defer func() { _ = log.Close() }()
		for {
			err := cmd.Wait()
			if ctx.Err() != nil {
				return
			}
			r.say("the %s ended by itself and is started again: %v", name, err)
			if text, _ := os.ReadFile(path); strings.Contains(string(text), "panic: ") {
				r.Errorf("the %s had a panic", name)
			}
			time.Sleep(time.Second)
			cmd = start()
			if err := cmd.Start(); err != nil {
				return
			}
		}
	}()
	r.Cleanup(p.kill)
	return p
}

// kill gives it no time to finish anything.
func (p *process) kill() {
	p.stop()
	<-p.done
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func (r *whole) say(format string, args ...any) {
	r.Helper()
	r.Logf("%4ds  %s", int(time.Since(r.started).Seconds()), fmt.Sprintf(format, args...))
}

// apply creates what is in a file for the agent.
func (r *whole) apply(file string) {
	r.Helper()
	f, err := os.Open(filepath.Join("../../config/agent", file))
	require.NoError(r, err)
	defer func() { _ = f.Close() }()
	for d := yaml.NewYAMLOrJSONDecoder(f, 4096); ; {
		u := &unstructured.Unstructured{}
		if err := d.Decode(u); err == io.EOF {
			return
		} else if err != nil {
			require.NoError(r, err)
		}
		if len(u.Object) == 0 {
			continue
		}
		if mapping, err := r.kube.RESTMapper().RESTMapping(u.GroupVersionKind().GroupKind()); err == nil &&
			mapping.Scope.Name() == "namespace" && u.GetNamespace() == "" {
			u.SetNamespace(agentIn)
		}
		err := r.kube.Apply(r.Context(), client.ApplyConfigurationFromUnstructured(u),
			client.ForceOwnership, client.FieldOwner("test"))
		require.NoError(r, err, u.GetName())
	}
}

func (r *whole) clean() {
	r.Helper()
	for _, name := range []string{"shop", other, agentIn} {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		require.NoError(r, client.IgnoreNotFound(r.kube.Delete(r.Context(), ns)))
		require.Eventually(r, func() bool {
			err := r.kube.Get(r.Context(), client.ObjectKeyFromObject(ns), ns)
			return err != nil && client.IgnoreNotFound(err) == nil
		}, 3*time.Minute, time.Second, name)
	}
}

// kubeconfigOfAgent lets the agent have nothing but its own permissions.
func (r *whole) kubeconfigOfAgent(kube *kubernetes.Clientset, host string, ca []byte) string {
	r.Helper()
	request := &authenticationv1.TokenRequest{}
	request.Spec.ExpirationSeconds = new(int64(4 * 3600))
	token, err := kube.CoreV1().ServiceAccounts(agentIn).CreateToken(r.Context(), agentIn, request, metav1.CreateOptions{})
	require.NoError(r, err)
	c := clientcmdapi.NewConfig()
	c.Clusters["a"] = &clientcmdapi.Cluster{Server: host, CertificateAuthorityData: ca}
	c.AuthInfos["a"] = &clientcmdapi.AuthInfo{Token: token.Status.Token}
	c.Contexts["a"], c.CurrentContext = &clientcmdapi.Context{Cluster: "a", AuthInfo: "a"}, "a"
	path := filepath.Join(r.dir, "agent.kubeconfig")
	require.NoError(r, clientcmd.WriteToFile(*c, path))
	return path
}

func newWhole(t *testing.T) (r *whole, startServer, startAgent func()) {
	t.Helper()
	path := os.Getenv(kubeconfigEnv)
	if path == "" {
		t.Skip(kubeconfigEnv + " not set; there is no cluster to test with")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	require.NoError(t, err)
	crds := envtest.CRDInstallOptions{Paths: []string{"../../config/crd/bases"}, ErrorIfPathMissing: true}
	_, err = envtest.InstallCRDs(cfg, crds)
	require.NoError(t, err)
	kube, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)

	r = &whole{asking: &asking{signedIn: &signedIn{guarded: &guarded{T: t}}}, kube: kube, binaries: t.TempDir(), started: time.Now()}
	for name, pkg := range map[string]string{"server": ".", "agent": "../agent"} {
		build := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(r.binaries, name), pkg)
		out, err := build.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	r.clean()
	for _, name := range []string{"shop", other, agentIn} {
		require.NoError(t, kube.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	}
	for _, file := range []string{"rbac.yaml", "apply_policy.yaml", "apply_role.yaml", "nodes_role.yaml", "recorder_role.yaml"} {
		r.apply(file)
	}
	// There is no Git: the Secret doesn't exist.
	atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	atelier.Spec.Prometheus = autoscalingv1alpha1.PrometheusConfig{URL: "http://127.0.0.1:1"}
	atelier.Spec.GitProvider.Type = autoscalingv1alpha1.GitProviderGitHub
	atelier.Spec.GitProvider.SecretRef = corev1.SecretReference{Name: "none", Namespace: "none"}
	require.NoError(t, client.IgnoreAlreadyExists(kube.Create(t.Context(), atelier)))
	startServer, startAgent = r.programs(cfg, path, "sartor-agent-token")
	return r, startServer, startAgent
}

// programs sets up a server with a database of its own, and an agent for it, whose token goes into
// the Secret.
func (r *whole) programs(cfg *rest.Config, path, tokenSecret string) (startServer, startAgent func()) {
	t := r.T
	t.Helper()
	databaseURL := databasetest.URL(t)
	provider := signintest.NewProvider(t, "main")
	settings := signintest.NewSettings(t, provider)
	r.dir, r.main, r.settings = t.TempDir(), provider, settings
	r.usage.Store(&fleettest.Prometheus{Containers: []string{"app"}, CPU: 0.06, Memory: 60 << 20})
	t.Cleanup(func() {
		if t.Failed() {
			for _, name := range []string{"server", "agent"} {
				data, _ := os.ReadFile(filepath.Join(r.dir, name+".log"))
				t.Logf("%s:\n%s", name, data)
			}
		}
	})

	ca := filepath.Join(r.dir, "ca")
	require.NoError(t, os.Mkdir(ca, 0o700))
	command := func(args ...string) {
		c := exec.CommandContext(t.Context(), filepath.Join(r.binaries, "server"), args...)
		c.Env = append(os.Environ(), "KUBECONFIG="+path, "SARTOR_DATABASE_URL="+databaseURL)
		out, err := c.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	command("agent-ca", "create", "--dir", ca)
	command("clusters", "setup", "east", "--ca-dir", ca, "--token-secret", agentIn+"/"+tokenSecret)
	var secret corev1.Secret
	require.NoError(t, r.kube.Get(t.Context(), client.ObjectKey{Namespace: agentIn, Name: tokenSecret}, &secret))
	for name, data := range secret.Data {
		require.NoError(t, os.WriteFile(filepath.Join(r.dir, name), data, 0o600))
	}
	r.db = databasetest.Connect(t, databaseURL)
	r.log = audit.NewLog(r.db, "test", setupLog)

	api, agents := freePort(t), freePort(t)
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: api})
	r.Handler = proxy
	startServer = func() {
		env := []string{"KUBECONFIG=" + path, "SARTOR_DATABASE_URL=" + databaseURL, "POD_NAMESPACE=sartor-system"}
		r.server = r.run("server", env,
			"--addr="+api, "--agent-addr="+agents, "--agent-ca-dir="+ca, "--enable-analysis", "--enable-git-writeback",
			"--analysis-interval=20s", "--cluster-name=home",
			"--sign-in-config="+settings.File, "--sign-in-secrets="+settings.Dir)
		require.Eventually(t, func() bool {
			resp, err := http.Get("http://" + api + "/readyz") //nolint:noctx
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			return resp.StatusCode == http.StatusOK
		}, time.Minute, 200*time.Millisecond, "the server isn't ready")
	}
	prometheus := httpServer(t, func(w http.ResponseWriter, req *http.Request) { r.usage.Load().ServeHTTP(w, req) })
	own := r.kubeconfigOfAgent(kubernetes.NewForConfigOrDie(cfg), cfg.Host, cfg.CAData)
	startAgent = func() {
		r.agent = r.run("agent", append([]string{"KUBECONFIG=" + own, "POD_NAMESPACE=" + agentIn}, r.agentEnv...),
			append([]string{"--server=grpcs://" + agents, "--token-file=" + filepath.Join(r.dir, "token"),
				"--server-ca-hash-file=" + filepath.Join(r.dir, "ca-hash"), "--prometheus-url=" + prometheus,
				"--apply-namespaces=shop", "--collect-nodes", "--record-changes", "--health-probe-bind-address=0"}, r.agentArgs...)...)
	}
	return startServer, startAgent
}

func httpServer(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { _ = s.Close() })
	return "http://" + l.Addr().String()
}

// pods returns those of the workload that run, by name, with their requests and limits.
func (r *whole) pods() map[string]string {
	r.Helper()
	var list corev1.PodList
	require.NoError(r, r.kube.List(r.Context(), &list, client.InNamespace("shop"), client.MatchingLabels{"app": "web"}))
	out := map[string]string{}
	for _, p := range list.Items {
		if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning || len(p.Status.ContainerStatuses) != 1 {
			continue
		}
		s := p.Status.ContainerStatuses[0]
		if s.RestartCount > 0 {
			r.Errorf("%s was restarted", p.Name)
		}
		if s.Ready && s.Resources != nil {
			out[p.Name] = short(*s.Resources) // What the kubelet gives it, and not what it should.
		}
	}
	return out
}

func short(v corev1.ResourceRequirements) string {
	return v.Requests.Cpu().String() + " " + v.Requests.Memory().String() + "/" + v.Limits.Memory().String()
}

func count(pods map[string]string, v string) (n int) {
	for _, have := range pods {
		if have == v {
			n++
		}
	}
	return n
}

// reaches waits until so many of the three pods have v.
func (r *whole) reaches(n int, v string) {
	r.Helper()
	r.waits(fmt.Sprintf("%d of 3 pods should have %s", n, v), func() bool {
		p := r.pods()
		return len(p) == 3 && count(p, v) == n
	})
	r.say("%d of 3 pods have %s", n, v)
}

// replace deletes a pod that has v, and returns what the new one has.
func (r *whole) replace(v string) string {
	r.Helper()
	before := r.pods()
	for name, have := range before {
		if have != v {
			continue
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}}
		require.NoError(r, r.kube.Delete(r.Context(), pod))
		var after map[string]string
		r.waits("there is no new pod", func() bool { after = r.pods(); return len(after) == 3 && after[name] == "" })
		for name, have := range after {
			if before[name] == "" {
				r.say("a pod with %s was deleted, the new one has %s", v, have)
				return have
			}
		}
	}
	r.Fatalf("no pod has %s: %v", v, before)
	return ""
}

// tried waits until one pod has other values than before, and returns them.
func (r *whole) tried(before string) (want string) {
	r.Helper()
	r.waits("no pod has other values", func() bool {
		for _, have := range r.pods() {
			if have != before {
				want = have
			}
		}
		return want != ""
	})
	r.reaches(1, want)
	return want
}

// active waits until new pods get the values of a change.
func (r *whole) active(id string) {
	r.Helper()
	r.waits("new pods don't get the values", func() bool {
		for _, n := range r.applying().Namespaces {
			for _, c := range n.Changes {
				if c.ID == id && c.Active {
					r.say("new pods get the values, the phase is %s", c.Phase)
					return true
				}
			}
		}
		return false
	})
}

func (r *whole) waits(what string, check func() bool) {
	r.Helper()
	for until := time.Now().Add(realWait); !check(); time.Sleep(time.Second) {
		if time.Now().After(until) {
			r.Fatal(what)
		}
	}
}

// asked waits for a request that isn't one of these, and returns it.
func (r *whole) asked(not ...string) (c apiv2.ChangeDetail) {
	r.Helper()
	r.waits("nobody was asked", func() bool {
		rec := r.approver.Send(http.MethodGet, "/api/v2/changes?approval=pending", "")
		var list apiv2.ChangeList
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Items) != 1 {
			return false
		}
		for _, id := range not {
			if id == list.Items[0].ID {
				return false
			}
		}
		c = r.read(r.approver, list.Items[0].ID)
		return true
	})
	return c
}

func briefly(c apiv2.ChangeDetail) string {
	data, _ := json.Marshal([]any{c.Before, c.Written})
	return string(data)
}

// recorded returns what the agent has recorded in a namespace, and when it couldn't.
func (r *whole) recorded(namespace string) (list apiv2.ClusterChangeList) {
	r.Helper()
	rec := r.alice.Send(http.MethodGet, "/api/v2/cluster-changes?cluster=east&type=spec&type=rollout&namespace="+namespace, "")
	require.Equal(r, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(r, json.Unmarshal(rec.Body.Bytes(), &list))
	return list
}

// recordsSince waits until the agent records changes, which it didn't at that time. A change before
// that is in a gap.
func (r *whole) recordsSince(start time.Time) {
	r.Helper()
	r.waits("the agent records nothing", func() bool {
		return slices.ContainsFunc(r.recorded(other).Gaps, func(g apiv2.RecorderGap) bool {
			return g.Types == nil && g.To != nil && g.To.After(start)
		})
	})
}

// changed returns the workloads in a namespace of which the agent has recorded another spec.
func (r *whole) changed(namespace string) (names []string) {
	r.Helper()
	for _, c := range r.recorded(namespace).Items {
		if c.Type == apiv2.ClusterChangeSpec {
			names = append(names, c.Object.Name)
		}
	}
	return names
}

// records changes a workload that the agent doesn't apply anything to, and waits until it has
// recorded that.
func (r *whole) records(when string) {
	r.Helper()
	before := len(r.changed(other))
	d := &appsv1.Deployment{}
	require.NoError(r, r.kube.Get(r.Context(), client.ObjectKey{Namespace: other, Name: "queue"}, d))
	scaled := d.DeepCopy()
	*scaled.Spec.Replicas++
	require.NoError(r, r.kube.Patch(r.Context(), scaled, client.MergeFrom(d)))
	r.waits("another change isn't recorded "+when, func() bool { return len(r.changed(other)) > before })
	assert.Len(r, r.changed(other), before+1, when)
	r.say("another change was recorded %s", when)
}

func (r *whole) applying() (out apiv2.Applying) {
	r.Helper()
	rec := r.alice.Send(http.MethodGet, "/api/v2/clusters/east/applying", "")
	if rec.Code == http.StatusNotFound {
		return out // The agent was never connected.
	}
	require.Equal(r, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(r, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

// TestReal_StartToEnd asks, approves, applies, undoes and stops with the released programs, their
// usual times and the permissions in config/agent. Both are killed on the way. The agent also records
// the changes of others all the time.
func TestReal_StartToEnd(t *testing.T) {
	r, startServer, startAgent := newWhole(t)
	replicas, memory := int32(3), resource.MustParse("64Mi")
	labels := map[string]string{"app": "web"}
	seconds := int64(1)
	web := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web"}, Spec: appsv1.DeploymentSpec{
		Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels},
		Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: &seconds,
			Containers: []corev1.Container{{
				Name: "app", Image: "docker.io/library/busybox:1.36", Command: []string{"sleep", "100000"},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: memory},
				},
			}},
		}},
	}}
	// The limit isn't in the workload, but the agent sets it too, so it has to be in the approval.
	require.NoError(t, r.kube.Create(t.Context(), &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "rules"},
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type: corev1.LimitTypeContainer, Default: corev1.ResourceList{corev1.ResourceMemory: memory},
		}}},
	}))
	queue := web.DeepCopy()
	queue.Namespace, queue.Name, queue.Spec.Replicas = other, "queue", new(int32(1))
	require.NoError(t, r.kube.Create(t.Context(), queue))
	require.NoError(t, r.kube.Create(t.Context(), web))
	const before = "100m 64Mi/64Mi"
	r.reaches(3, before)
	require.NoError(t, r.kube.Get(t.Context(), client.ObjectKeyFromObject(web), web))
	generation := web.Generation

	startServer()
	startAgent()
	r.alice = r.as(admins)
	r.approver = r.member("shop", "approver", "shop")
	r.waits("the agent can't apply changes", func() bool { return r.applying().CanApply })
	r.say("the agent is connected and can apply changes")
	r.recordsSince(r.started)
	r.records("before the first change")
	const policy = `{"priority": 9, "scope": {"include": [{"clusters": ["east"], "namespaces": ["shop"]}]},
		"settings": {"applyWith": "agent", "cooldownPeriod": "0s", "minChangePercent": 5}}`
	rec := r.alice.Send(http.MethodPut, "/api/v2/policies/agent", policy)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	c := r.asked()
	r.say("somebody has to approve %s: %s", c.ID, briefly(c))
	assert.Equal(t, apiv2.ApplyWithAgent, c.ApplyWith)
	approved := func(c apiv2.ChangeDetail) string {
		w := c.Written[0]
		require.NotNil(t, w.Requests)
		require.NotNil(t, w.Limits)
		return w.Requests.CPU.String() + " " + w.Requests.Memory.String() + "/" + w.Limits.Memory.String()
	}
	assert.Equal(t, auth.CodeChangeDiffers, codeOf(decide(r.approver, c.ID, "approve", "another")))
	r.agent.kill()
	r.say("the agent was killed")
	rec = decide(r.approver, c.ID, "approve", c.Approval.Digest)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	r.say("the change was approved")
	time.Sleep(15 * time.Second)
	assert.Equal(t, 3, count(r.pods(), before))
	startAgent()
	r.say("the agent was started again")

	want := r.tried(before)
	assert.Equal(t, approved(c), want, "the approver saw all values")
	assert.Equal(t, before, r.replace(before), "new pods get the values once the first pod has done well")
	r.active(c.ID)
	assert.Equal(t, want, r.replace(before), "new pods get the values too")
	r.waits("the server doesn't know", func() bool { return r.read(r.approver, c.ID).Phase == apiv2.PhaseApplying })
	r.records("while a change is applied")
	r.server.kill()
	r.agent.kill()
	killed := time.Now()
	r.say("both were killed")
	assert.Equal(t, want, r.replace(want), "also while both are away")
	startServer()
	startAgent()
	r.say("both were started again")
	r.recordsSince(killed)
	r.records("after both were killed")
	r.reaches(3, want)
	r.waits("the server doesn't know that all pods have it", func() bool {
		return r.read(r.approver, c.ID).Phase == apiv2.PhaseRolledOut
	})
	r.say("the change is %s", r.read(r.approver, c.ID).Phase)
	assert.Len(t, r.events(audit.Query{Action: string(audit.ApprovalRequested)}), 1, "nobody was asked again meanwhile")

	rec = send(r.approver, c.ID, "undo", `{"message": "It is slow"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	r.say("somebody undid the change")
	// Less memory needs another pod.
	undone := "100m " + strings.SplitN(want, " ", 2)[1]
	r.reaches(3, undone)
	for range 3 {
		assert.Equal(t, before, r.replace(undone))
	}
	r.waits("it isn't undone", func() bool {
		return r.read(r.approver, c.ID).Phase == apiv2.PhaseUndone &&
			len(r.events(audit.Query{Action: string(audit.ChangeUndone)})) == 1
	})

	// Another change, which is stopped while not all pods have it.
	r.usage.Store(&fleettest.Prometheus{Containers: []string{"app"}, CPU: 0.2, Memory: 60 << 20})
	var second apiv2.ChangeDetail
	r.waits("nobody could approve the second change", func() bool {
		second = r.asked(c.ID)
		// It can still be the one with the old usage, which the next analysis replaces.
		return second.Written[0].Requests.CPU.MilliValue() > 100 &&
			decide(r.approver, second.ID, "approve", second.Approval.Digest).Code == http.StatusOK
	})
	r.say("the second change was approved: %s", briefly(second))
	want = r.tried(before)
	assert.Equal(t, approved(second), want)
	r.active(second.ID)
	const brake = "/api/v2/clusters/east/brake?namespace=shop"
	rec = r.approver.Send(http.MethodPut, brake, `{"level": "stop", "reason": "a test"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	r.waits("it isn't stopped", func() bool {
		a := r.applying()
		return len(a.Namespaces) == 1 && a.Namespaces[0].Stopped
	})
	r.say("the changes are stopped")
	r.records("while the changes are stopped")
	have := count(r.pods(), want)
	assert.Equal(t, before, r.replace(want), "new pods get the values of the workload")
	assert.Equal(t, auth.CodeForbidden, codeOf(endBrake(t, r.approver, "shop")))
	time.Sleep(15 * time.Second)
	assert.Equal(t, have-1, count(r.pods(), want), "running pods stay as they are")
	rec = endBrake(t, r.alice, "shop")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	r.waits("it is still stopped", func() bool { return !r.applying().Namespaces[0].Stopped })
	r.say("an admin ended the stop")
	assert.Equal(t, want, r.replace(before))
	require.Equal(t, http.StatusOK, send(r.approver, second.ID, "undo", `{}`).Code)
	r.waits("it isn't undone", func() bool {
		for _, have := range r.pods() {
			if !strings.HasPrefix(have, "100m ") {
				return false
			}
		}
		return r.read(r.approver, second.ID).Phase == apiv2.PhaseUndone
	})
	r.say("the second change is undone: %v", r.pods())

	require.NoError(t, r.kube.Get(t.Context(), client.ObjectKeyFromObject(web), web))
	assert.Equal(t, generation, web.Generation, "the workload is as it was")
	assert.Empty(t, r.changed("shop"), "nothing but the pods was changed")
	var actions []string
	for _, e := range r.events(audit.Query{}) {
		if a := string(e.Action); strings.HasPrefix(a, "change") || strings.HasPrefix(a, "approval") {
			actions = append(actions, a+" by "+e.Actor.Name)
		}
	}
	r.say("audit log, the newest first: %s", strings.Join(actions, ", "))
}
