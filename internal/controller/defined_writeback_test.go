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
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const rabbitManifest = `apiVersion: rabbitmq.com/v1beta1
kind: RabbitmqCluster
metadata:
  name: queue
spec:
  replicas: 3 # odd
`

// definedTailoring targets a RabbitmqCluster, whose container runs with the
// default resources of its CRD.
func definedTailoring() (*autoscalingv1alpha1.Tailoring, map[string]autoscalingv1alpha1.ResourceRequirements) {
	tl := wbTailoring("500m")
	tl.Spec.Target = autoscalingv1alpha1.TargetRef{APIVersion: "rabbitmq.com/v1beta1", Kind: "RabbitmqCluster", Name: "queue"}
	tl.Spec.WriteBack.Type, tl.Spec.WriteBack.HelmValuePath = autoscalingv1alpha1.WriteBackTypeRaw, ""
	tl.Status.LastAnalysis.Containers[0].Name = "rabbitmq"
	return tl, map[string]autoscalingv1alpha1.ResourceRequirements{"rabbitmq": {
		Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("1"), Memory: q("2Gi")},
		Limits:   &autoscalingv1alpha1.ResourceValues{CPU: q("2"), Memory: q("2Gi")},
	}}
}

func TestWriteBackDefinedKind(t *testing.T) {
	atelier := wbAtelier("http://unused", wbControllerNS)
	f := newWBFixture(t, true, atelier)
	f.git.SetFile("main", wbValuesPath, rabbitManifest)
	tl, live := definedTailoring()

	f.reconciler.reconcileGitOps(context.Background(), tl, atelier, live, logr.Discard())
	assert.Equal(t, reasonWriteBackFailed, reason(tl, ConditionTypeReady), "without definitions nothing is known about it")
	assert.Empty(t, f.git.Calls)

	var err error
	f.reconciler.TargetKinds, err = targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	f.reconciler.reconcileGitOps(context.Background(), tl, atelier, live, logr.Discard())
	require.Equal(t, "Ready", reason(tl, ConditionTypeReady))
	content, _ := f.git.File("sartor/payments/api", wbValuesPath)
	assert.Equal(t, rabbitManifest+"  resources:\n    requests:\n      cpu: 500m\n      memory: 2Gi\n    limits:\n      cpu: 2\n      memory: 2Gi\n", content)
	require.Len(t, tl.Status.Changes, 1)
	assert.Equal(t, "RabbitmqCluster", tl.Status.Changes[0].Target.Kind)
	assert.Contains(t, f.git.PullRequests()[0].Body, "`RabbitmqCluster.rabbitmq.com/queue` in namespace `payments`")
}

// A disabled preset or an unknown group is refused before Git is contacted.
func TestTargetDefinition(t *testing.T) {
	off, err := targetkind.New(targetkind.Config{Presets: map[string]targetkind.PresetConfig{"rabbitmq": {Enabled: ptr.To(false)}}})
	require.NoError(t, err)
	r := &TailoringReconciler{TargetKinds: off}
	for _, tt := range []struct {
		group, kind string
		definition  bool
		wantErr     bool
	}{
		{"apps", "Deployment", false, false},
		{"", "Deployment", false, false}, // apiVersion was never looked at for these.
		{"argoproj.io", "Rollout", true, false},
		{"apps", "Rollout", false, true},
		{"rabbitmq.com", "RabbitmqCluster", false, true},
	} {
		d, err := r.targetDefinition(autoscalingv1alpha1.TargetIdentity{Group: tt.group, Kind: tt.kind})
		assert.Equal(t, tt.wantErr, err != nil, "%s %s", tt.group, tt.kind)
		assert.Equal(t, tt.definition, d != nil, "%s %s", tt.group, tt.kind)
	}
}

func sidecarDeployment() *appsv1.Deployment {
	container := func(name string) corev1.Container {
		return corev1.Container{Name: name, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi"),
		}}}
	}
	agent, setup := container("agent"), container("setup")
	agent.RestartPolicy = ptr.To(corev1.ContainerRestartPolicyAlways)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: wbAppNS},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{setup, agent}, Containers: []corev1.Container{container("api")},
		}}},
	}
}

const sidecarManifest = `kind: Deployment
metadata: {name: api}
spec:
  template:
    spec:
      initContainers:
      - {name: setup}
      - {name: agent, restartPolicy: Always}
      containers:
      - {name: api}
`

// Native sidecars and init containers are always reported. Only sidecars are
// written, and only when the Tailoring asks for it.
func TestReconcileInitContainers(t *testing.T) {
	for _, include := range []bool{false, true} {
		t.Run(map[bool]string{false: "reported", true: "written"}[include], func(t *testing.T) {
			prom := fakeContainerPrometheus("agent")
			defer prom.Close()
			tl := wbTailoring("150m")
			tl.Status = autoscalingv1alpha1.TailoringStatus{}
			tl.Spec.WriteBack.Type, tl.Spec.WriteBack.IncludeInitContainers = autoscalingv1alpha1.WriteBackTypeRaw, include
			f := newWBFixture(t, true, wbAtelier(prom.URL, wbControllerNS), tl, sidecarDeployment())
			f.git.SetFile("main", wbValuesPath, sidecarManifest)

			_, err := f.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tl)})
			require.NoError(t, err)
			got := &autoscalingv1alpha1.Tailoring{}
			require.NoError(t, f.client.Get(context.Background(), client.ObjectKeyFromObject(tl), got))
			require.Equal(t, "Ready", reason(got, ConditionTypeReady))

			roles := containerRoles(got.Status.LastAnalysis)
			assert.Equal(t, map[string]autoscalingv1alpha1.ContainerRole{
				"api": "", "agent": autoscalingv1alpha1.ContainerRoleSidecar, "setup": autoscalingv1alpha1.ContainerRoleInit,
			}, roles)
			for _, c := range got.Status.LastAnalysis.Containers {
				assert.Equal(t, "100m", c.Current.Requests.CPU.String(), c.Name)
			}

			require.Len(t, got.Status.Changes, 1)
			written := make([]string, 0, 2)
			for _, w := range got.Status.Changes[0].Written {
				written = append(written, w.Name)
			}
			content, _ := f.git.File("sartor/payments/api", wbValuesPath)
			assert.Contains(t, content, "- {name: setup}\n")
			if include {
				assert.ElementsMatch(t, []string{"api", "agent"}, written)
				assert.Contains(t, content, "- {name: agent, restartPolicy: Always, resources: {requests: {")
				return
			}
			assert.Equal(t, []string{"api"}, written)
			assert.Contains(t, content, "- {name: agent, restartPolicy: Always}\n")
		})
	}
}

// The write-back of a stored analysis, as MCP does it, follows the same rule.
func TestPrepareWriteBack_Roles(t *testing.T) {
	atelier := wbAtelier("http://unused", wbControllerNS)
	f := newWBFixture(t, true, atelier)
	tl := wbTailoring("150m")
	sidecar := tl.Status.LastAnalysis.Containers[0]
	sidecar.Name, sidecar.Role = "agent", autoscalingv1alpha1.ContainerRoleSidecar
	setup := sidecar
	setup.Name, setup.Role = "setup", autoscalingv1alpha1.ContainerRoleInit
	tl.Status.LastAnalysis.Containers = append(tl.Status.LastAnalysis.Containers, sidecar, setup)
	live := wbLive()
	live["agent"], live["setup"] = live["api"], live["api"]

	names := func(req writeback.Request) []string {
		out := make([]string, 0, len(req.Updates))
		for _, u := range req.Updates {
			out = append(out, u.ContainerName)
		}
		return out
	}
	req, _, err := f.reconciler.PrepareWriteBack(context.Background(), tl, atelier, live, logr.Discard())
	require.NoError(t, err, "a sidecar that is only reported doesn't make the Helm path ambiguous")
	assert.Equal(t, []string{"api"}, names(req))
	assert.Len(t, live, 3, "the caller's map stays")

	tl.Spec.WriteBack.IncludeInitContainers = true
	_, _, err = f.reconciler.PrepareWriteBack(context.Background(), tl, atelier, live, logr.Discard())
	assert.ErrorContains(t, err, "the pods run agent, api")
	tl.Spec.WriteBack.Type = autoscalingv1alpha1.WriteBackTypeRaw
	req, _, err = f.reconciler.PrepareWriteBack(context.Background(), tl, atelier, live, logr.Discard())
	require.NoError(t, err)
	assert.Equal(t, []string{"agent", "api"}, names(req))
	assert.Equal(t, []string{"agent"}, req.InitContainers)
}
