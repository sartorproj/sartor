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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/sartorproj/sartor/internal/scan"
)

func runCommand(args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = run(context.Background(), args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestRun_Commands(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{name: "none", wantCode: exitUsage, wantStderr: "Usage: sartor"},
		{name: "help", args: []string{"help"}, wantStdout: "Usage: sartor"},
		{name: "version", args: []string{"version"}, wantStdout: "sartor dev"},
		{name: "unknown", args: []string{"apply"}, wantCode: exitUsage, wantStderr: `unknown command "apply"`},
		{name: "scan help", args: []string{"scan", "--help"}, wantStdout: "-metrics-url"},
		{name: "unknown flag", args: []string{"scan", "--nope"}, wantCode: exitUsage, wantStderr: "-nope"},
		{name: "argument", args: []string{"scan", "apps"}, wantCode: exitUsage, wantStderr: `unexpected argument "apps"`},
		{name: "output", args: []string{"scan", "-o", "yaml"}, wantCode: exitUsage, wantStderr: "--output"},
		{name: "window", args: []string{"scan", "--window", "week"}, wantCode: exitUsage, wantStderr: "--window"},
		{name: "zero window", args: []string{"scan", "--window", "0"}, wantCode: exitUsage, wantStderr: "--window"},
		{name: "concurrency", args: []string{"scan", "--concurrency", "0"}, wantCode: exitUsage, wantStderr: "--concurrency"},
		{name: "timeout", args: []string{"scan", "--timeout", "0s"}, wantCode: exitUsage, wantStderr: "--timeout"},
		{name: "metrics URL", args: []string{"scan", "--metrics-url", "localhost:9090"},
			wantCode: exitUsage, wantStderr: "--metrics-url"},
		{name: "cluster label only", args: []string{"scan", "--cluster-label", "cluster"},
			wantCode: exitUsage, wantStderr: "need each other"},
		{name: "cluster only", args: []string{"scan", "--cluster", "east"},
			wantCode: exitUsage, wantStderr: "need each other"},
		{name: "cluster label", args: []string{"scan", "--cluster-label", "a-b", "--cluster", "east"},
			wantCode: exitUsage, wantStderr: "not a label name"},
		{name: "region only", args: []string{"scan", "--pricing-region", "us-east-1"},
			wantCode: exitUsage, wantStderr: "needs --pricing-provider"},
		{name: "unknown region", args: []string{"scan", "--pricing-provider", "aws", "--pricing-region", "x"},
			wantCode: exitUsage, wantStderr: "no built-in aws price"},
		{name: "missing kubeconfig", args: []string{"scan", "--kubeconfig", "/does/not/exist"},
			wantCode: exitFailure, wantStderr: "load kubeconfig"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := runCommand(tt.args...)
			assert.Equal(t, tt.wantCode, code)
			assert.Contains(t, stdout, tt.wantStdout)
			assert.Contains(t, stderr, tt.wantStderr)
		})
	}
}

func TestParseScanFlags(t *testing.T) {
	args := []string{"--namespace", "apps, other,", "--window", "14d", "--pricing-provider", "aws"}
	o, err := parseScanFlags(args, &bytes.Buffer{}, &bytes.Buffer{})
	require.NoError(t, err)
	assert.Equal(t, []string{"apps", "other"}, o.namespaces)
	assert.Equal(t, 14*24*time.Hour, o.window)
	assert.Equal(t, "us-east-1", o.prices.Region)
	assert.True(t, o.prices.Priced())
	assert.False(t, o.compare)
	assert.False(t, o.noGPU)

	args = []string{"--no-gpu", "--cluster-label=cluster", "--cluster=east"}
	o, err = parseScanFlags(args, &bytes.Buffer{}, &bytes.Buffer{})
	require.NoError(t, err)
	assert.True(t, o.noGPU)
	assert.Equal(t, []string{"cluster", "east"}, []string{o.clusterLabel, o.cluster})

	o, err = parseScanFlags([]string{"--compare-30d"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.NoError(t, err)
	assert.True(t, o.compare)
	assert.NotNil(t, o.targetKinds.Lookup(schema.GroupKind{Group: "argoproj.io", Kind: "Rollout"}))

	file := filepath.Join(t.TempDir(), "kinds.yaml")
	require.NoError(t, os.WriteFile(file, []byte("presets: {argo-rollouts: {enabled: false}}"), 0o600))
	o, err = parseScanFlags([]string{"--target-kinds-config", file}, &bytes.Buffer{}, &bytes.Buffer{})
	require.NoError(t, err)
	assert.Nil(t, o.targetKinds.Lookup(schema.GroupKind{Group: "argoproj.io", Kind: "Rollout"}))
	_, err = parseScanFlags([]string{"--target-kinds-config", file + ".missing"}, &bytes.Buffer{}, &bytes.Buffer{})
	assert.ErrorContains(t, err, "kinds.yaml.missing")
}

func TestRestConfig_ClusterName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(path, []byte(`
apiVersion: v1
kind: Config
current-context: one
clusters:
- {name: "arn:aws:eks:eu-west-1:000000000000:cluster/example", cluster: {server: "https://one.example.com"}}
- {name: two-cluster, cluster: {server: "https://two.example.com"}}
contexts:
- {name: one, context: {cluster: "arn:aws:eks:eu-west-1:000000000000:cluster/example"}}
- {name: two, context: {cluster: two-cluster}}
`), 0o600))
	cfg, cluster, err := (&scanOptions{kubeconfig: path}).restConfig()
	require.NoError(t, err)
	assert.Equal(t, "example", cluster)
	assert.Equal(t, "https://one.example.com", cfg.Host)
	cfg, cluster, err = (&scanOptions{kubeconfig: path, context: "two"}).restConfig()
	require.NoError(t, err)
	assert.Equal(t, "two-cluster", cluster)
	assert.Equal(t, "https://two.example.com", cfg.Host)
	_, _, err = (&scanOptions{kubeconfig: path, context: "three"}).restConfig()
	assert.Error(t, err)
}

// fakePrometheus answers every query with one container and records the
// methods it was called with.
type fakePrometheus struct {
	mu      sync.Mutex
	methods map[string]int
}

func (f *fakePrometheus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.methods[r.Method]++
	f.mu.Unlock()
	value := "0.1"
	if strings.Contains(r.FormValue("query"), "memory") {
		value = "100000000"
	}
	_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[
		{"metric":{"container":"app"},"value":[0,%q]}]}}`, value)
}

// hostIP returns an address of this machine a Kubernetes endpoint may have.
func hostIP(t *testing.T) string {
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() {
			return n.IP.String()
		}
	}
	t.Skip("this machine has no address a Kubernetes endpoint may have")
	return ""
}

// readRules are the permissions docs/scan.md lists.
func readRules() []rbacv1.PolicyRule {
	rule := func(verb, group string, resources ...string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: resources, Verbs: []string{verb}}
	}
	return []rbacv1.PolicyRule{
		rule("list", "apps", "deployments", "statefulsets", "daemonsets"),
		rule("list", "", "nodes", "services", "resourcequotas", "limitranges"),
		rule("list", "autoscaling", "horizontalpodautoscalers"),
		rule("list", "autoscaling.k8s.io", "verticalpodautoscalers"),
		rule("list", "batch", "cronjobs", "jobs"),
		rule("list", "keda.sh", "scaledobjects", "scaledjobs"),
		rule("get", "", "services/proxy"),
		rule("list", "", "pods", "persistentvolumeclaims", "persistentvolumes"),
		rule("list", "policy", "poddisruptionbudgets"),
		rule("list", "storage.k8s.io", "csinodes"),
		rule("list", "karpenter.sh", "nodepools"),
		{
			APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"cluster-autoscaler-status"},
			Verbs: []string{"get"},
		},
	}
}

// TestScan_ReadOnly scans a real API server, with Prometheus behind its
// service proxy, and checks in the audit log of the API server that the scan
// only sent GET requests.
func TestScan_ReadOnly(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("needs the envtest binaries in KUBEBUILDER_ASSETS")
	}
	ip := hostIP(t)
	prom := &fakePrometheus{methods: map[string]int{}}
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(prom)
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.Start()
	defer server.Close()
	port := int32(listener.Addr().(*net.TCPAddr).Port)

	dir := t.TempDir()
	auditPolicy, auditLog := filepath.Join(dir, "policy.yaml"), filepath.Join(dir, "audit.log")
	policy := []byte("apiVersion: audit.k8s.io/v1\nkind: Policy\nrules:\n- level: Metadata\n")
	require.NoError(t, os.WriteFile(auditPolicy, policy, 0o600))
	env := &envtest.Environment{}
	env.ControlPlane.GetAPIServer().Configure().Set("audit-policy-file", auditPolicy).Set("audit-log-path", auditLog)
	cfg, err := env.Start()
	require.NoError(t, err)
	defer func() { assert.NoError(t, env.Stop()) }()
	admin, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	require.NoError(t, err)

	user, err := env.AddUser(envtest.User{Name: "scanner"}, nil)
	require.NoError(t, err)
	kubeconfig := filepath.Join(dir, "kubeconfig")
	data, err := user.KubeConfig()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(kubeconfig, data, 0o600))
	createCluster(t, admin, ip, port)

	code, stdout, stderr := runCommand("scan", "--kubeconfig", kubeconfig, "--output", "json")
	require.Equal(t, exitOK, code, stderr)
	var report scan.Report
	require.NoError(t, json.Unmarshal([]byte(stdout), &report))
	assert.Equal(t, 1, report.Totals.Analyzed)
	assert.Equal(t, "service monitoring/prometheus:9090", report.MetricsSource)
	assert.Equal(t, "eu-west-1", report.Pricing.Region)
	assert.Empty(t, report.Warnings)
	assert.Positive(t, report.Totals.Cost.NetPerMonth)
	require.NotNil(t, report.Consolidation)
	assert.Empty(t, report.Consolidation.Unavailable)
	assert.False(t, report.Consolidation.Partial)
	assert.Equal(t, 1, report.Consolidation.Totals.Nodes)

	metricsURL := "http://user:secret@" + listener.Addr().String() + "?token=secret"
	code, stdout, stderr = runCommand("scan", "--kubeconfig", kubeconfig, "--metrics-url", metricsURL)
	require.Equal(t, exitOK, code, stderr)
	assert.Contains(t, stdout, "http://"+listener.Addr().String())
	assert.NotContains(t, stdout+stderr, "secret")

	prom.mu.Lock()
	assert.Len(t, prom.methods, 1)
	assert.Positive(t, prom.methods[http.MethodGet])
	prom.mu.Unlock()

	// Without the permission for the service proxy, the error names it.
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "scanner"}, Rules: readRules()[:3]}
	require.NoError(t, admin.Update(t.Context(), role))
	require.Eventually(t, func() bool {
		code, _, stderr = runCommand("scan", "--kubeconfig", kubeconfig)
		return code == exitFailure
	}, 10*time.Second, 100*time.Millisecond)
	assert.Contains(t, stderr, "services/proxy")

	verbs := scannerVerbs(t, auditLog)
	assert.Positive(t, verbs["list poddisruptionbudgets"])
	assert.Positive(t, verbs["get services/proxy"])
	assert.Positive(t, verbs["list deployments"])
	for verb := range verbs {
		assert.True(t, strings.HasPrefix(verb, "get ") || strings.HasPrefix(verb, "list "), "a scan must not send %q", verb)
	}
}

// TestScan_Redirects scans with the token of a service account, while the
// metrics service in the cluster redirects.
func TestScan_Redirects(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("needs the envtest binaries in KUBEBUILDER_ASSETS")
	}
	ip := hostIP(t)
	var mu sync.Mutex
	var received []string
	prom := &fakePrometheus{methods: map[string]int{}}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		received = append(received, r.Header.Get("Authorization"))
		mu.Unlock()
		prom.ServeHTTP(w, r)
	}))
	defer other.Close()
	target := other.URL
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path, moved := strings.CutPrefix(r.URL.Path, "/moved"); moved {
			r.URL.Path = path
			prom.ServeHTTP(w, r)
			return
		}
		http.Redirect(w, r, target+r.URL.RequestURI(), http.StatusFound)
	}))
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.Start()
	defer server.Close()

	env := &envtest.Environment{}
	cfg, err := env.Start()
	require.NoError(t, err)
	defer func() { assert.NoError(t, env.Stop()) }()
	admin, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	require.NoError(t, err)
	createCluster(t, admin, ip, int32(listener.Addr().(*net.TCPAddr).Port))
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "scanner"}}
	require.NoError(t, admin.Create(t.Context(), account))
	require.NoError(t, admin.Create(t.Context(), &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "scanner-account"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "scanner"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: "default", Name: "scanner"}},
	}))
	token := &authenticationv1.TokenRequest{}
	require.NoError(t, admin.SubResource("token").Create(t.Context(), account, token))
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"c": {Server: cfg.Host, CertificateAuthorityData: cfg.CAData}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"u": {Token: token.Status.Token}},
		Contexts:       map[string]*clientcmdapi.Context{"c": {Cluster: "c", AuthInfo: "u"}},
		CurrentContext: "c",
	}, kubeconfig))

	code, _, stderr := runCommand("scan", "--kubeconfig", kubeconfig)
	assert.Equal(t, exitFailure, code)
	assert.Contains(t, stderr, " redirects to "+other.URL+", which is not followed")
	assert.NotContains(t, stderr, token.Status.Token)
	assert.Empty(t, received)

	withPassword := "http://user:example-password@" + listener.Addr().String()
	code, _, stderr = runCommand("scan", "--kubeconfig", kubeconfig, "--metrics-url", withPassword)
	assert.Equal(t, exitFailure, code)
	assert.Contains(t, stderr, server.URL+" redirects to "+other.URL+", which is not followed")
	assert.NotContains(t, stderr, "example-password")
	assert.Empty(t, received)

	// Without credentials, the redirect is followed.
	code, _, stderr = runCommand("scan", "--kubeconfig", kubeconfig, "--metrics-url", server.URL)
	assert.Equal(t, exitOK, code, stderr)
	assert.NotEmpty(t, received)
	assert.Empty(t, strings.Join(received, ""))

	target = "/moved"
	for _, args := range [][]string{{}, {"--metrics-url", withPassword}} {
		code, _, stderr = runCommand(append([]string{"scan", "--kubeconfig", kubeconfig}, args...)...)
		assert.Equal(t, exitOK, code, stderr)
	}
}

func createCluster(t *testing.T, c client.Client, ip string, port int32) {
	t.Helper()
	labels := map[string]string{"app": "example-api"}
	requests := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("2"),
		corev1.ResourceMemory: resource.MustParse("4Gi"),
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: "prometheus-0"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "prometheus", Image: "example.com/prometheus"}}}}
	portName, ready := "http", true
	create := func(o client.Object) {
		t.Helper()
		require.NoError(t, c.Create(t.Context(), o))
	}
	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "monitoring"}})
	create(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: map[string]string{corev1.LabelTopologyRegion: "eu-west-1"}},
		Spec:       corev1.NodeSpec{ProviderID: "aws:///eu-west-1a/i-0"},
	})
	create(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "example-api"},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/app",
				Resources: corev1.ResourceRequirements{Requests: requests}}}},
		}},
	})
	// The API server only proxies to endpoints that belong to a pod.
	create(pod)
	pod.Status.Phase, pod.Status.PodIP, pod.Status.PodIPs = corev1.PodRunning, ip, []corev1.PodIP{{IP: ip}}
	require.NoError(t, c.Status().Update(t.Context(), pod))
	create(&corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: "prometheus"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: portName, Port: 9090}}},
	})
	create(&discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "monitoring", Name: "prometheus-1",
			Labels: map[string]string{discoveryv1.LabelServiceName: "prometheus"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{ip}, Conditions: discoveryv1.EndpointConditions{Ready: &ready},
			TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: "monitoring", Name: pod.Name, UID: pod.UID}}},
		Ports: []discoveryv1.EndpointPort{{Name: &portName, Port: &port}},
	})
	create(&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "scanner"}, Rules: readRules()})
	create(&rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "scanner"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "scanner"},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "scanner"}},
	})
}

// scannerVerbs counts the audited requests of the user scanner by verb and
// resource.
func scannerVerbs(t *testing.T, path string) map[string]int {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	out := map[string]int{}
	lines := bufio.NewScanner(f)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var event struct {
			Verb      string
			User      struct{ Username string }
			ObjectRef struct{ Resource, Subresource string }
		}
		require.NoError(t, json.Unmarshal(lines.Bytes(), &event))
		if event.User.Username != "scanner" {
			continue
		}
		name := event.ObjectRef.Resource
		if event.ObjectRef.Subresource != "" {
			name += "/" + event.ObjectRef.Subresource
		}
		out[event.Verb+" "+name]++
	}
	require.NoError(t, lines.Err())
	return out
}
