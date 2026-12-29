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

package targetkind

import (
	"maps"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	sampleNamespace = "default"
	eventually      = 10 * time.Second
)

func newClient(t *testing.T, cfg *rest.Config) client.Client {
	t.Helper()
	c, err := client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme})
	require.NoError(t, err)
	return c
}

// states returns how many kinds are in each state, and the messages by kind.
func states(list []Availability) (map[State]int, map[string]string) {
	count, messages := map[State]int{}, map[string]string{}
	for _, a := range list {
		count[a.State]++
		if a.NeedsAttention() {
			messages[a.Kind.Kind] = a.Message
		}
	}
	return count, messages
}

// installNewestCRDs installs the CRDs of the newest release of each operator.
func installNewestCRDs(t *testing.T, cfg *rest.Config) {
	t.Helper()
	files := map[string]bool{}
	for _, crds := range upstreamCRDs(t) {
		for _, crd := range crds {
			for _, f := range crd.release.Files {
				if !crd.release.Fixed {
					files[filepath.Join(repositoryRoot, "bin/crds", crd.release.Preset+"-"+crd.release.Ref, path.Base(f.Path))] = true
				}
			}
		}
	}
	options := envtest.CRDInstallOptions{ErrorIfPathMissing: true}
	for file := range files {
		options.Paths = append(options.Paths, file)
	}
	_, err := envtest.InstallCRDs(cfg, options)
	require.NoError(t, err)
}

// TestCluster uses the presets with a Kubernetes API server that has the
// operators' CRDs, but not the operators.
func TestCluster(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("needs the envtest binaries in KUBEBUILDER_ASSETS")
	}
	upstreamCRDs(t) // Skips before the API server starts.
	env := &envtest.Environment{}
	cfg, err := env.Start()
	require.NoError(t, err)
	defer func() { assert.NoError(t, env.Stop()) }()

	registry := newRegistry(t, "")
	admin := newClient(t, cfg)
	kinds := len(registry.Definitions()) + len(registry.intermediates)

	count, messages := states(registry.Check(t.Context(), admin, admin.RESTMapper()))
	assert.Equal(t, map[State]int{StateActive: 2, StateNotInstalled: kinds - 2}, count, "only CronJob and Job")
	assert.Empty(t, messages, "an operator that isn't installed needs no attention")

	installNewestCRDs(t, cfg)
	list := registry.Check(t.Context(), admin, admin.RESTMapper())
	count, messages = states(list)
	assert.Equal(t, map[State]int{StateActive: kinds}, count, "the same client notices new CRDs")
	assert.Empty(t, messages)
	for _, a := range list {
		assert.Contains(t, a.Versions, a.Version)
	}

	t.Run("samples", func(t *testing.T) { testSamples(t, registry, admin) })
	t.Run("disabled and unsupported", func(t *testing.T) {
		r := newRegistry(t, "presets: {rabbitmq: {enabled: false}}\n"+userKafka)
		count, messages := states(r.Check(t.Context(), admin, admin.RESTMapper(), sampleNamespace))
		assert.Equal(t, map[State]int{StateActive: kinds - 2, StateDisabled: 1, StateVersionNotServed: 1}, count)
		assert.Equal(t, map[string]string{
			"Kafka": "the cluster serves kafkas.kafka.strimzi.io in v1, but its definition is for v1beta2",
		}, messages)
	})
	t.Run("permissions", func(t *testing.T) { testPermissions(t, env, registry, admin) })
}

// testSamples creates the samples, which the API server validates, and reads
// them back with its defaults.
func testSamples(t *testing.T, registry *Registry, admin client.Client) {
	strict := client.WithFieldValidation(admin, metav1.FieldValidationStrict)
	want := maps.Clone(wantSamples)
	want["RabbitmqCluster/defaults"] = map[string]wantComponent{
		"server": {"StatefulSet", "defaults-server", 1, "", map[string]string{"rabbitmq": "1 2Gi / 2 2Gi"}},
	}
	want["Pooler/no-template"] = map[string]wantComponent{
		"pooler": {"Deployment", "no-template", 1, "", map[string]string{"pgbouncer": "- - / - -"}},
	}
	for _, obj := range samples(t) {
		id := obj.GetKind() + "/" + obj.GetName()
		obj.SetNamespace(sampleNamespace)
		if !assert.NoError(t, strict.Create(t.Context(), obj), id) {
			continue
		}
		got, err := FromReader(admin)(t.Context(), obj.GroupVersionKind(), client.ObjectKeyFromObject(obj))
		require.NoError(t, err)
		if id == "ClickHouseInstallation/two-templates" {
			continue
		}
		views, err := registry.Lookup(got.GroupVersionKind().GroupKind()).View(got)
		require.NoError(t, err, id)
		assertComponents(t, want[id], views)
	}
}

// testPermissions checks what a user sees who can't read some kinds.
func testPermissions(t *testing.T, env *envtest.Environment, registry *Registry, admin client.Client) {
	user, err := env.AddUser(envtest.User{Name: "sartor"}, nil)
	require.NoError(t, err)
	limited := newClient(t, user.Config())

	kinds := len(registry.Definitions()) + len(registry.intermediates)
	count, messages := states(registry.Check(t.Context(), limited, limited.RESTMapper()))
	assert.Equal(t, map[State]int{StateForbidden: kinds}, count)
	assert.Equal(t, "missing permission to get and list rabbitmqclusters.rabbitmq.com", messages["RabbitmqCluster"])

	// The operator's StatefulSet.
	owner := &unstructured.Unstructured{}
	owner.SetAPIVersion("rabbitmq.com/v1beta1")
	owner.SetKind("RabbitmqCluster")
	require.NoError(t, admin.Get(t.Context(), client.ObjectKey{Namespace: sampleNamespace, Name: "overridden"}, owner))
	labels := map[string]string{"app": "rabbitmq"}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "overridden-server", Namespace: sampleNamespace, OwnerReferences: []metav1.OwnerReference{{
			APIVersion: owner.GetAPIVersion(), Kind: owner.GetKind(), Name: owner.GetName(), UID: owner.GetUID(), Controller: ptr.To(true),
		}}},
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "rabbitmq", Image: "example"}}},
			},
		},
	}
	require.NoError(t, admin.Create(t.Context(), sts))
	generated, err := FromReader(admin)(t.Context(), appsv1.SchemeGroupVersion.WithKind(kindStatefulSet), client.ObjectKeyFromObject(sts))
	require.NoError(t, err)

	o, err := (&Resolver{Registry: registry, Get: FromReader(limited)}).Resolve(t.Context(), generated)
	require.NoError(t, err)
	assert.Equal(t, "RabbitmqCluster/overridden", target(o))
	assert.True(t, apierrors.IsForbidden(o.Unreadable))

	// The permissions that the chart gives, for one kind.
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "sartor"},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{rabbitKind.Group}, Resources: []string{registry.Lookup(rabbitKind).Resource}, Verbs: []string{"get", "list"},
		}},
	}
	require.NoError(t, admin.Create(t.Context(), role))
	require.NoError(t, admin.Create(t.Context(), &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "sartor"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "sartor"}},
	}))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		count, _ := states(registry.Check(t.Context(), limited, limited.RESTMapper()))
		assert.Equal(c, map[State]int{StateActive: 1, StateForbidden: kinds - 1}, count)
	}, eventually, eventually/50)
	o, err = (&Resolver{Registry: registry, Get: FromReader(limited)}).Resolve(t.Context(), generated)
	require.NoError(t, err)
	assert.Equal(t, "server", o.Component)
	assert.NoError(t, o.Unreadable)
}
