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
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agent/drain"
	"github.com/sartorproj/sartor/internal/agent/forecast"
	"github.com/sartorproj/sartor/internal/agent/record"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/nodes"
	nodescollect "github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/pki"
	"github.com/sartorproj/sartor/internal/secretref"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	configDir = "../../config/agent"
	namespace = "sartor-agent"
	account   = "system:serviceaccount:" + namespace + ":sartor-agent"
)

func parse(t *testing.T, args ...string) *flags {
	t.Helper()
	f := &flags{}
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f.bind(fs)
	require.NoError(t, fs.Parse(args))
	return f
}

func measuresStarts(c *collect.Collector) bool { return c.Capability == collect.CapabilityPodStart }

func TestFlags(t *testing.T) {
	const server = "--server=grpcs://sartor.example.com:8443,wss://sartor.example.com"
	pin := "sha256:" + strings.Repeat("ab", 32)
	certificate, _, err := pki.NewAuthority()
	require.NoError(t, err)
	dir := t.TempDir()
	ca, broken := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "broken")
	require.NoError(t, os.WriteFile(ca, certificate, 0o600))
	require.NoError(t, os.WriteFile(broken, []byte("no: [certificate"), 0o600))

	o, err := parse(t, server).options()
	require.NoError(t, err)
	require.Len(t, o.Servers, 2)
	assert.Empty(t, o.Pin, "a registered cluster doesn't need it")
	assert.Equal(t, "/var/run/secrets/sartor-agent/token", o.TokenFile)
	assert.Equal(t, "/var/run/secrets/sartor-agent/ca-hash", o.PinFile)
	assert.Nil(t, o.Queries)
	assert.Nil(t, o.OuterCAs)
	assert.False(t, o.OOMPatching)
	assert.NotEmpty(t, o.Collectors)
	assert.False(t, slices.ContainsFunc(o.Collectors, measuresStarts))
	o, err = parse(t, server, "--measure-pod-starts").options()
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(o.Collectors, measuresStarts))
	assert.False(t, parse(t, server).servesForecasts())
	_, err = parse(t, server, "--forecast-bind-address=:8082",
		"--forecast-address=http://sartor-forecast.other.svc:8082").options()
	require.NoError(t, err)
	assert.False(t, parse(t, server).collectNodes)
	assert.True(t, parse(t, server, "--collect-nodes").collectNodes)
	without, err := parse(t, server).options()
	require.NoError(t, err)
	with, err := parse(t, server, "--collect-kargo").options()
	require.NoError(t, err)
	assert.Len(t, with.Collectors, len(without.Collectors)+2)

	o, err = parse(t, server, "--server-ca-hash="+pin, "--server-ca-file="+ca, "--enable-oom-patching",
		"--prometheus-url=http://prometheus:9090").options()
	require.NoError(t, err)
	assert.Equal(t, pin, o.Pin)
	assert.NotNil(t, o.Queries)
	assert.NotNil(t, o.OuterCAs)
	assert.True(t, o.OOMPatching)

	f := parse(t, server, "--allow-pod-logs", "--pod-log-namespaces=shop,bank")
	_, err = f.options()
	require.NoError(t, err)
	assert.Equal(t, []string{"shop", "bank"}, f.logNamespaces)
	assert.False(t, parse(t, server).podLogs)

	clickhouse := filepath.Join(dir, "clickhouse.yaml")
	require.NoError(t, os.WriteFile(clickhouse, []byte("url: http://clickhouse:8123"), 0o600))
	o, err = parse(t, server, "--clickhouse-config="+clickhouse, "--clickhouse-credentials-dir="+dir).options()
	require.NoError(t, err)
	assert.Equal(t, agentlink.CapabilityClickHouse, o.Queries.Capability())

	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"no server":           {nil, "--server: there is no address"},
		"wrong server":        {[]string{"--server=https://sartor.example.com"}, "must begin with grpcs://"},
		"wrong hash":          {[]string{server, "--server-ca-hash=abc"}, "--server-ca-hash: "},
		"missing authorities": {[]string{server, "--server-ca-file=" + filepath.Join(dir, "none")}, "no such file"},
		"no authorities":      {[]string{server, "--server-ca-file=" + broken}, "has no certificates"},
		"only ConfigMaps":     {[]string{server, "--record-config"}, "--record-config needs --record-changes"},
		"only draining":       {[]string{server, "--drain-nodes"}, "--drain-nodes needs --collect-nodes"},
		"no identity":         {[]string{server, "--identity-secret="}, "--identity-secret is empty"},
		"target kinds":        {[]string{server, "--" + targetkind.ConfigFlag + "=" + broken}, "--" + targetkind.ConfigFlag},
		"prometheus":          {[]string{server, "--prometheus-url=prometheus:9090"}, "--prometheus-url: "},
		"only namespaces":     {[]string{server, "--pod-log-namespaces=shop"}, "needs --allow-pod-logs"},
		"no namespaces":       {[]string{server, "--allow-pod-logs", "--pod-log-namespaces=,"}, "it names no namespace"},
		"clickhouse":          {[]string{server, "--clickhouse-config=" + broken}, "--clickhouse-config: "},
		"address of nothing": {
			[]string{server, "--forecast-address=http://a:8082"}, "--forecast-address needs --forecast-bind-address",
		},
		"forecast address": {
			[]string{server, "--forecast-bind-address=:8082", "--forecast-address=sartor-forecast:8082"},
			"--forecast-address must look like",
		},
		"both": {
			[]string{server, "--clickhouse-config=" + clickhouse, "--prometheus-url=http://prometheus:9090"},
			"can't both be set",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse(t, tt.args...).options()
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestFlags_Apply(t *testing.T) {
	const server = "--server=grpcs://sartor.example.com:8443"
	f := parse(t, server)
	_, enabled, err := f.apply(namespace)
	require.NoError(t, err)
	assert.False(t, enabled, "it is off by default")
	o, err := f.options()
	require.NoError(t, err)
	without := len(o.Collectors)

	f = parse(t, server, "--apply-namespaces=shop, pay", "--apply-ceiling=cpu=8")
	applied, enabled, err := f.apply(namespace)
	require.NoError(t, err)
	assert.True(t, enabled)
	assert.Equal(t, []string{"shop", "pay"}, applied.Namespaces)
	assert.Equal(t, 50, applied.Limits.MaxDecreasePercent)
	assert.Equal(t, "32Mi", applied.Limits.Floor.Memory().String())
	assert.Equal(t, "8", applied.Limits.Ceiling.Cpu().String())
	assert.Equal(t, "8", applied.Limits.Message().GetCpuCeiling(), "the server gets to know it")
	o, err = f.options()
	require.NoError(t, err)
	assert.Len(t, o.Collectors, without+1)

	for want, args := range map[string][]string{
		`"*" is no namespace`:                    {"--apply-namespaces=*"},
		`"" is no namespace`:                     {"--apply-namespaces=shop,"},
		`"Shop" is no namespace`:                 {"--apply-namespaces=Shop"},
		"pods in kube-system can't be changed":   {"--apply-namespaces=shop,kube-system"},
		"pods in sartor-agent can't be changed":  {"--apply-namespaces=" + namespace},
		"--apply-max-decrease-percent has to be": {"--apply-namespaces=shop", "--apply-max-decrease-percent=91"},
		"--apply-floor: ":                        {"--apply-namespaces=shop", "--apply-floor=cpu=much"},
		"--apply-ceiling: ":                      {"--apply-namespaces=shop", "--apply-ceiling=disk=1Gi"},
	} {
		_, enabled, err := parse(t, args...).apply(namespace)
		require.ErrorContains(t, err, want)
		assert.False(t, enabled)
	}
}

// manifests reads the objects of a file in config/agent.
func manifests(t *testing.T, name string) []*unstructured.Unstructured {
	t.Helper()
	f, err := os.Open(filepath.Join(configDir, name))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	var out []*unstructured.Unstructured
	for d := yaml.NewYAMLOrJSONDecoder(f, 4096); ; {
		u := &unstructured.Unstructured{}
		err := d.Decode(u)
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		out = append(out, u)
	}
}

// rulesOf returns the rules of the roles in a file.
func rulesOf(t *testing.T, file, kind string) []rbacv1.PolicyRule {
	t.Helper()
	var out []rbacv1.PolicyRule
	for _, u := range manifests(t, file) {
		if u.GetKind() != kind {
			continue
		}
		var role struct {
			Rules []rbacv1.PolicyRule `json:"rules"`
		}
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(
			map[string]any{"rules": u.Object["rules"]}, &role))
		out = append(out, role.Rules...)
	}
	require.NotEmpty(t, out)
	return out
}

// The agent may read every kind it collects, and nothing in the whole cluster
// lets it change a workload or read a Secret.
func TestPermissions(t *testing.T) {
	rules := rulesOf(t, "rbac.yaml", "ClusterRole")
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	for _, c := range collect.All(kinds) {
		for _, verb := range []string{"list", "watch"} {
			assert.True(t, slices.ContainsFunc(rules, func(r rbacv1.PolicyRule) bool {
				return slices.Contains(r.APIGroups, c.Group) && slices.Contains(r.Resources, c.Resource) &&
					slices.Contains(r.Verbs, verb) && len(r.ResourceNames) == 0
			}), "%s %s.%s", verb, c.Resource, c.Group)
		}
	}
	writes := map[string]string{
		"tailorings/status": "patch", "tokenreviews": "create", "subjectaccessreviews": "create",
	}
	for _, r := range rules {
		for _, resource := range r.Resources {
			assert.NotContains(t, []string{"*", "secrets", "configmaps", "pods"}, resource)
			for _, verb := range r.Verbs {
				if !slices.Contains([]string{"get", "list", "watch"}, verb) {
					assert.Equal(t, writes[resource], verb, resource)
				}
			}
		}
	}
	for _, r := range rulesOf(t, "rbac.yaml", "Role") {
		if slices.Contains(r.Resources, "secrets") && len(r.ResourceNames) == 0 {
			assert.Equal(t, []string{"create"}, r.Verbs, "it can't read other Secrets")
		}
	}
}

// With --collect-kargo, the agent can only read, and nothing about it is needed without.
func TestPermissions_Kargo(t *testing.T) {
	assert.Equal(t, []rbacv1.PolicyRule{{
		APIGroups: []string{"kargo.akuity.io"}, Resources: []string{"stages", "promotions"},
		Verbs: []string{"list", "watch"},
	}}, rulesOf(t, "kargo_role.yaml", "ClusterRole"))
	for _, r := range rulesOf(t, "rbac.yaml", "ClusterRole") {
		assert.NotContains(t, r.APIGroups, "kargo.akuity.io")
	}
}

// With --collect-nodes, the agent can only list, and get a single ConfigMap.
func TestPermissions_Nodes(t *testing.T) {
	for _, r := range rulesOf(t, "nodes_role.yaml", "ClusterRole") {
		assert.Equal(t, []string{"list"}, r.Verbs)
		for _, resource := range r.Resources {
			assert.NotContains(t, []string{"*", "secrets", "configmaps"}, resource)
		}
	}
	assert.Equal(t, []rbacv1.PolicyRule{{
		APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"},
		ResourceNames: []string{"cluster-autoscaler-status"},
	}}, rulesOf(t, "nodes_role.yaml", "Role"))
}

// With --apply-namespaces, the agent can change pods where a RoleBinding lets it, and
// nothing else. In the whole cluster it can only read.
func TestPermissions_Apply(t *testing.T) {
	var bindings []string
	for _, u := range manifests(t, "apply_role.yaml") {
		if strings.HasSuffix(u.GetKind(), "Binding") {
			role, _, err := unstructured.NestedString(u.Object, "roleRef", "name")
			require.NoError(t, err)
			bindings = append(bindings, u.GetKind()+" "+u.GetNamespace()+" "+role)
		}
	}
	assert.Equal(t, []string{
		"ClusterRoleBinding  sartor-agent-apply-read", "RoleBinding shop sartor-agent-apply",
	}, bindings)
	const named = "sartor-applied-resources"
	policies, applied := []string{"admissionregistration.k8s.io"}, []string{"autoscaling.sartorproj.io"}
	assert.Equal(t, []rbacv1.PolicyRule{
		{
			APIGroups: policies, Resources: []string{"mutatingadmissionpolicies", "mutatingadmissionpolicybindings"},
			ResourceNames: []string{named}, Verbs: []string{"get"},
		},
		{APIGroups: applied, Resources: []string{"appliedresources"}, Verbs: []string{"list", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list"}},
		{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"list"}},
		{APIGroups: []string{""}, Resources: []string{"pods/resize"}, Verbs: []string{"patch"}},
		{
			APIGroups: applied, Resources: []string{"appliedresources"},
			ResourceNames: []string{"applied"}, Verbs: []string{"get", "update"},
		},
		{APIGroups: applied, Resources: []string{"appliedresources"}, Verbs: []string{"create"}},
	}, rulesOf(t, "apply_role.yaml", "ClusterRole"))
}

// With --drain-nodes, the agent can cordon nodes and ask for evictions. It can't delete
// anything.
func TestPermissions_Drain(t *testing.T) {
	assert.Equal(t, []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"patch"}},
		{APIGroups: []string{""}, Resources: []string{"pods/eviction"}, Verbs: []string{"create"}},
	}, rulesOf(t, "drain_role.yaml", "ClusterRole"))
	leases := []string{"leases"}
	assert.Equal(t, []rbacv1.PolicyRule{
		{APIGroups: []string{"coordination.k8s.io"}, Resources: leases, Verbs: []string{"get", "update"}, ResourceNames: []string{drain.LeaseName}},
		{APIGroups: []string{"coordination.k8s.io"}, Resources: leases, Verbs: []string{"create"}},
	}, rulesOf(t, "drain_role.yaml", "Role"))
	for _, file := range []string{"rbac.yaml", "nodes_role.yaml", "apply_role.yaml", "oom_role.yaml"} {
		for _, r := range rulesOf(t, file, "ClusterRole") {
			assert.NotContains(t, r.Resources, "pods/eviction", file)
			if slices.Contains(r.Resources, "nodes") {
				assert.NotContains(t, r.Verbs, "patch", file)
			}
		}
	}
}

// With --allow-pod-logs, the agent can read logs, and nothing else of a pod.
func TestPermissions_Logs(t *testing.T) {
	assert.Equal(t, []rbacv1.PolicyRule{{
		APIGroups: []string{""}, Resources: []string{"pods/log"}, Verbs: []string{"get"},
	}}, rulesOf(t, "logs_role.yaml", "ClusterRole"))
}

// With --measure-pod-starts, the agent can only read pods.
func TestPermissions_PodStarts(t *testing.T) {
	assert.Equal(t, []rbacv1.PolicyRule{{
		APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list", "watch"},
	}}, rulesOf(t, "pod_starts_role.yaml", "ClusterRole"))
}

// With --forecast-bind-address, the agent can only read and change its own ConfigMaps.
func TestPermissions_Forecasts(t *testing.T) {
	rules := rulesOf(t, "forecast.yaml", "Role")
	assert.Equal(t, []rbacv1.PolicyRule{
		{
			APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "update"},
			ResourceNames: forecast.ConfigMaps(),
		},
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"create"}},
	}, rules)
	service := manifests(t, "forecast.yaml")[2]
	assert.Equal(t, forecast.ServiceName, service.GetName())
	ports, _, err := unstructured.NestedSlice(service.Object, "spec", "ports")
	require.NoError(t, err)
	assert.EqualValues(t, forecast.Port, ports[0].(map[string]any)["port"])
}

// testNodes reads the nodes without and then with the permissions for it.
func testNodes(t *testing.T, admin client.Client, restricted *rest.Config) {
	t.Helper()
	require.NoError(t, admin.Create(t.Context(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a"}}))
	pool := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "nodepools.karpenter.sh"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "karpenter.sh", Scope: apiextensionsv1.ClusterScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: "nodepools", Singular: "nodepool", Kind: "NodePool", ListKind: "NodePoolList",
			},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object"},
				},
			}},
		},
	}
	definition, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pool)
	require.NoError(t, err)
	u := &unstructured.Unstructured{Object: definition}
	u.SetAPIVersion("apiextensions.k8s.io/v1")
	u.SetKind("CustomResourceDefinition")
	require.NoError(t, admin.Create(t.Context(), u))

	reader, err := nodescollect.NewReader(restricted)
	require.NoError(t, err)
	states := func() map[agentv1.CollectorState]int {
		out := map[agentv1.CollectorState]int{}
		for _, k := range reader.Check(t.Context()) {
			out[k.State]++
		}
		return out
	}
	const all = 8
	assert.Eventually(t, func() bool {
		return states()[agentv1.CollectorState_COLLECTOR_STATE_FORBIDDEN] == all
	}, 20*time.Second, 200*time.Millisecond, "rbac.yaml has none of them")
	for _, u := range manifests(t, "nodes_role.yaml") {
		require.NoError(t, admin.Create(t.Context(), u))
	}
	assert.Eventually(t, func() bool {
		return states()[agentv1.CollectorState_COLLECTOR_STATE_ACTIVE] == all
	}, 20*time.Second, 200*time.Millisecond)
	snapshot, err := reader.Read(t.Context(), reader.Check(t.Context()))
	require.NoError(t, err)
	require.NotNil(t, snapshot)
	facts, err := nodes.Decode(snapshot.Data)
	require.NoError(t, err)
	assert.Empty(t, facts.GetMissing())
	require.Len(t, facts.GetNodes(), 1)
	assert.Equal(t, "a", facts.GetNodes()[0].GetName())
}

// testApply runs the agent with changes turned on and what it needs for them.
func testApply(t *testing.T, admin client.Client, restricted *rest.Config, f *flags) {
	t.Helper()
	require.NoError(t, admin.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}))
	with := *f
	with.applyNamespaces = "kube-system"
	o, err := with.options()
	require.NoError(t, err)
	require.ErrorContains(t, run(t.Context(), restricted, with, o), "--apply-namespaces")

	for _, file := range []string{"apply_policy.yaml", "apply_role.yaml"} {
		for _, u := range manifests(t, file) {
			require.NoError(t, admin.Create(t.Context(), u))
		}
	}
	with.applyNamespaces = "shop"
	o, err = with.options()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, restricted, with, o) }()
	applied := o.Collectors[len(o.Collectors)-1]
	assert.Eventually(t, func() bool {
		return applied.Status().State == agentv1.CollectorState_COLLECTOR_STATE_ACTIVE
	}, 30*time.Second, 100*time.Millisecond, "%+v", applied.Status())
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("it doesn't stop")
	}
}

// With --record-changes, the agent can only read, and no ConfigMaps without --record-config.
func TestPermissions_Recorder(t *testing.T) {
	o, err := parse(t, "--server=grpcs://sartor.example.com:8443").options()
	require.NoError(t, err)
	rules := rulesOf(t, "recorder_role.yaml", "ClusterRole")
	for _, r := range rules {
		assert.Subset(t, []string{"list", "watch"}, r.Verbs)
		for _, resource := range r.Resources {
			assert.NotContains(t, []string{"*", "secrets", "configmaps", "pods"}, resource)
		}
	}
	config := rulesOf(t, "config_role.yaml", "ClusterRole")
	assert.Equal(t, []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"list", "watch"}}}, config)
	for _, c := range record.New(nil, o.Collectors, true, logr.Discard()).Collectors() {
		assert.True(t, slices.ContainsFunc(append(rules, config...), func(r rbacv1.PolicyRule) bool {
			return slices.Contains(r.APIGroups, c.Group) && slices.Contains(r.Resources, c.Resource) && len(r.Verbs) == 2
		}), c.Resource)
	}
}

// recordedChanges returns how many changes of a kind the agent recorded.
func recordedChanges(t require.TestingT, kind string) (n float64) {
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != "sartor_agent_recorded_changes_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			if m.GetLabel()[0].GetValue() == kind {
				n += m.GetCounter().GetValue()
			}
		}
	}
	return n
}

// TestRun starts the agent as the account of config/agent against a real API
// server. The server for the agent is missing, so it gets as far as it can.
func TestRun(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; envtest binaries unavailable")
	}
	ctrl.SetLogger(logr.Discard())
	env := &envtest.Environment{CRDDirectoryPaths: []string{"../../config/crd/bases"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	for _, file := range []string{"namespace.yaml", "rbac.yaml", "forecast.yaml", "recorder_role.yaml", "config_role.yaml"} {
		for _, u := range manifests(t, file) {
			if slices.Contains([]string{"ServiceAccount", "Role", "RoleBinding", "Service"}, u.GetKind()) {
				u.SetNamespace(namespace)
			}
			require.NoError(t, admin.Create(t.Context(), u))
		}
	}
	restricted := rest.CopyConfig(cfg)
	restricted.Impersonate = rest.ImpersonationConfig{UserName: account}

	dir := t.TempDir()
	token, hash := filepath.Join(dir, "token"), filepath.Join(dir, "ca-hash")
	require.NoError(t, os.WriteFile(token, []byte("sbt_a_b"), 0o600))
	require.NoError(t, os.WriteFile(hash, []byte("sha256:"+strings.Repeat("ab", 32)), 0o600))
	f := parse(t, "--server=grpcs://127.0.0.1:1", "--token-file="+token, "--server-ca-hash-file="+hash,
		"--health-probe-bind-address=0", "--metrics-bind-address=127.0.0.1:0", "--collect-nodes", "--drain-nodes", "--record-changes", "--record-config",
		"--forecast-bind-address=127.0.0.1:0")
	o, err := f.options()
	require.NoError(t, err)
	assert.Nil(t, o.Drains)

	t.Setenv(secretref.PodNamespaceEnv, "")
	require.ErrorContains(t, run(t.Context(), restricted, *f, o), "namespace of the agent is unknown")

	t.Setenv(secretref.PodNamespaceEnv, namespace)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, restricted, *f, o) }()
	assert.EventuallyWithT(t, func(t *assert.CollectT) {
		for _, c := range o.Collectors {
			s := c.Status()
			if !assert.True(t, s.Settled, c.Resource) {
				continue
			}
			want := agentv1.CollectorState_COLLECTOR_STATE_NOT_INSTALLED
			if slices.Contains([]string{"", "apps", "batch", "autoscaling", "autoscaling.sartorproj.io"}, c.Group) {
				want = agentv1.CollectorState_COLLECTOR_STATE_ACTIVE
			}
			assert.Equal(t, want, s.State, "%s.%s: %s", c.Resource, c.Group, s.Message)
		}
		var identity corev1.Secret
		name := types.NamespacedName{Namespace: namespace, Name: f.identitySecret}
		if assert.NoError(t, admin.Get(ctx, name, &identity), "it has stored its key") {
			assert.NotEmpty(t, identity.Data["next.key"])
		}
	}, 30*time.Second, 200*time.Millisecond)
	// Until it has listed all of them, one that is new isn't a change.
	assert.EventuallyWithT(t, func(t *assert.CollectT) {
		require.NoError(t, admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{GenerateName: "settings-", Namespace: namespace}}))
		assert.Positive(t, recordedChanges(t, "config"))
	}, 30*time.Second, 200*time.Millisecond)
	settled := func() float64 {
		last := -1.0
		require.Eventually(t, func() bool {
			now := recordedChanges(t, "config")
			same := now == last
			last = now
			return same
		}, 30*time.Second, time.Second)
		return last
	}
	before := settled()
	for _, name := range append(forecast.ConfigMaps(), "after-them") {
		require.NoError(t, admin.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}))
	}
	require.Eventually(t, func() bool { return recordedChanges(t, "config") > before }, 30*time.Second, 200*time.Millisecond)
	assert.InDelta(t, before+1, settled(), 0, "the agent's own ConfigMaps aren't changes in the cluster")
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("it doesn't stop")
	}

	require.NoError(t, admin.Delete(t.Context(), &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "sartor-agent-recorder"}}))
	testApply(t, admin, restricted, f)
	testNodes(t, admin, restricted)
	limited, err := client.New(restricted, client.Options{Scheme: scheme})
	require.NoError(t, err)
	err = limited.List(t.Context(), &corev1.SecretList{})
	assert.True(t, apierrors.IsForbidden(err), err)
	err = limited.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: "other"}, &corev1.Secret{})
	assert.True(t, apierrors.IsForbidden(err), err)
}

func TestStart_Fails(t *testing.T) {
	const system = `{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"kube-system","uid":"u1"}}`
	answers := map[string]string{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		answer, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusForbidden)
		}
		_, _ = io.WriteString(w, answer)
	}))
	defer s.Close()
	kubeconfig := filepath.Join(t.TempDir(), "config")
	require.NoError(t, clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:  map[string]*clientcmdapi.Cluster{"a": {Server: s.URL}},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{"a": {}},
		Contexts:  map[string]*clientcmdapi.Context{"a": {Cluster: "a", AuthInfo: "a"}}, CurrentContext: "a",
	}, kubeconfig))
	t.Setenv(clientcmd.RecommendedConfigPathEnvVar, kubeconfig)
	t.Setenv(secretref.PodNamespaceEnv, namespace)
	const server = "--server=grpcs://127.0.0.1:1"
	require.ErrorContains(t, start(t.Context(), parse(t)), "--server: ")
	require.ErrorContains(t, start(t.Context(), parse(t, server, "--health-probe-bind-address=nowhere:x")), "nowhere")
	f := parse(t, server, "--health-probe-bind-address=0")
	require.ErrorContains(t, start(t.Context(), f), "reading the namespace kube-system")
	answers["/api"] = `{"kind":"APIVersions","versions":["v1"]}`
	answers["/apis"] = `{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`
	answers["/api/v1"] = `{"kind":"APIResourceList","groupVersion":"v1",` +
		`"resources":[{"name":"namespaces","kind":"Namespace"}]}`
	answers["/api/v1/namespaces/kube-system"] = system
	require.ErrorContains(t, start(t.Context(), f), "reading the version of Kubernetes")

	t.Setenv(clientcmd.RecommendedConfigPathEnvVar, filepath.Join(t.TempDir(), "none"))
	require.ErrorContains(t, start(t.Context(), f), "unable to get kubeconfig")
}
