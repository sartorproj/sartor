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

package forecast

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// TestKEDAForecastTrigger runs against a real cluster with KEDA installed in the
// keda namespace (see .github/workflows/keda.yml). A small responder stands in for
// the agent's endpoint —
// the handler itself is covered by TestStore_Handler — and answers by a mode in a
// ConfigMap, so that one ScaledObject can go through every answer KEDA can get:
// pods, zero, too many, errors, and a service that is gone, with a fallback.
func TestKEDAForecastTrigger(t *testing.T) {
	if os.Getenv("SARTOR_KEDA_TEST") == "" {
		t.Skip("set SARTOR_KEDA_TEST=1 with a cluster that has KEDA installed")
	}
	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		kubeconfig = clientcmd.RecommendedHomeFile
	}
	if _, err := os.Stat(kubeconfig); err != nil {
		if os.Getenv("SARTOR_REQUIRE_KEDA") != "" {
			t.Fatalf("no kubeconfig at %s: %v", kubeconfig, err)
		}
		t.Skipf("no kubeconfig at %s", kubeconfig)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	require.NoError(t, err)
	kube, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	dyn, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)
	_, resources, err := kube.Discovery().ServerGroupsAndResources()
	require.NoError(t, err)
	hasKeda := false
	for _, list := range resources {
		if list.GroupVersion != "keda.sh/v1alpha1" {
			continue
		}
		for _, r := range list.APIResources {
			hasKeda = hasKeda || r.Name == "scaledobjects"
		}
	}
	if !hasKeda {
		if os.Getenv("SARTOR_REQUIRE_KEDA") != "" {
			t.Fatal("KEDA isn't installed: no scaledobjects.keda.sh")
		}
		t.Skip("KEDA isn't installed: no scaledobjects.keda.sh")
	}
	w := &kedaWorld{t: t, kube: kube, dyn: dyn, agentNS: "forecast-agent", shopNS: "forecast-shop"}
	w.setup()
	w.waitResponder()

	w.setMode("pods", 4)
	w.wantReplicas(4, "the forecast asks for 4 pods")

	w.setMode("pods", 0)
	w.wantReplicas(1, "0 pods leave the decision to the minimum")

	w.setMode("pods", 99)
	w.wantReplicas(5, "not more than the maximum of the ScaledObject")

	// Each outage starts from 4 pods. The fallback has 2, so it can't be mistaken for
	// the minimum or for a scaling that stopped.
	for _, outage := range []string{"status500", "invalid", "wrongshape"} {
		w.setMode("pods", 4)
		w.wantReplicas(4, "a usable forecast before "+outage)
		w.setMode(outage, 0)
		w.wantReplicas(2, outage+" leads to the fallback")
	}

	w.setMode("pods", 3)
	w.wantReplicas(3, "a usable forecast scales again")

	w.deleteService()
	w.wantReplicas(2, "a service that is gone leads to the fallback")

	w.createService()
	w.wantReplicas(3, "and scales from the forecast again")

	w.pause(true)
	time.Sleep(20 * time.Second)
	assert.EqualValues(t, 3, w.replicas(), "a paused ScaledObject doesn't scale")
	w.pause(false)
	w.wantReplicas(3, "unpausing keeps the forecast")
}

var scaledObjectGVR = schema.GroupVersionResource{Group: "keda.sh", Version: "v1alpha1", Resource: "scaledobjects"}

// responderScript answers by the mode and pods in /mode, as the agent's endpoint does:
// always a JSON body with the pods, or an error for the outage modes.
const responderScript = `
import http.server
import json
import time

def value(name, default=""):
    try:
        with open("/mode/" + name) as f:
            return f.read().strip()
    except OSError:
        return default

class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path == "/healthz":
            body, code = b"ok", 200
        elif value("mode") == "status500":
            body, code = b"broken", 500
        elif value("mode") == "invalid":
            body, code = b"not json", 200
        elif value("mode") == "wrongshape":
            body, code = b'{"value": 3}', 200
        else:
            pods = int(value("pods", "0") or 0)
            body, code = json.dumps({"pods": pods, "reason": "Forecast"}).encode(), 200
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

http.server.ThreadingHTTPServer(("0.0.0.0", 8082), Handler).serve_forever()
`

type kedaWorld struct {
	t               *testing.T
	kube            kubernetes.Interface
	dyn             dynamic.Interface
	agentNS, shopNS string
	service         *corev1.Service
	scaledObject    *unstructured.Unstructured
	passed          bool
}

func (w *kedaWorld) setup() {
	w.t.Helper()
	// Runs first of the cleanups, so a failed test leaves the cluster for the logs.
	w.t.Cleanup(func() {
		if w.passed {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_ = w.kube.CoreV1().Namespaces().Delete(ctx, w.agentNS, metav1.DeleteOptions{})
			_ = w.kube.CoreV1().Namespaces().Delete(ctx, w.shopNS, metav1.DeleteOptions{})
		}
	})
	w.t.Cleanup(func() { w.passed = !w.t.Failed() })
	for _, ns := range []string{w.agentNS, w.shopNS} {
		w.deleteNamespace(ns)
		_, err := w.kube.CoreV1().Namespaces().Create(w.t.Context(), &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}, metav1.CreateOptions{})
		require.NoError(w.t, err, "namespace %s", ns)
	}
	ctx := w.t.Context()
	configMap := func(name string, data map[string]string) {
		_, err := w.kube.CoreV1().ConfigMaps(w.agentNS).Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name}, Data: data,
		}, metav1.CreateOptions{})
		require.NoError(w.t, err, "configmap %s", name)
	}
	configMap("forecast-responder-script", map[string]string{"server.py": responderScript})
	configMap("forecast-responder-mode", map[string]string{"mode": "pods", "pods": "1"})

	probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
		Path: "/healthz", Port: intstr.FromInt(Port),
	}}, InitialDelaySeconds: 1, PeriodSeconds: 2, FailureThreshold: 30}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "forecast-responder", Namespace: w.agentNS,
			Labels: map[string]string{"app": "forecast-responder"}},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "forecast-responder"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "forecast-responder"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "responder", Image: "python:3-alpine", Command: []string{"python3", "-u", "/script/server.py"},
					Ports:          []corev1.ContainerPort{{Name: "forecast", ContainerPort: Port}},
					ReadinessProbe: probe,
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")}},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "script", MountPath: "/script", ReadOnly: true},
						{Name: "mode", MountPath: "/mode", ReadOnly: true},
					},
				}}, Volumes: []corev1.Volume{
					{Name: "script", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "forecast-responder-script"}}}},
					{Name: "mode", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "forecast-responder-mode"}}}},
				}},
			},
		},
	}
	_, err := w.kube.AppsV1().Deployments(w.agentNS).Create(ctx, deployment, metav1.CreateOptions{})
	require.NoError(w.t, err)
	w.createService()

	web := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: w.shopNS, Labels: map[string]string{"app": "web"}},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "web", Image: "registry.k8s.io/pause:3.10",
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("16Mi")}},
				}}},
			},
		},
	}
	_, err = w.kube.AppsV1().Deployments(w.shopNS).Create(ctx, web, metav1.CreateOptions{})
	require.NoError(w.t, err)

	url := fmt.Sprintf("http://%s.%s.svc:%d/v1/%s/web", ServiceName, w.agentNS, Port, w.shopNS)
	w.scaledObject = &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "keda.sh/v1alpha1", "kind": "ScaledObject",
		"metadata": map[string]any{"namespace": w.shopNS, "name": "web"},
		"spec": map[string]any{
			"scaleTargetRef":  map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": "web"},
			"minReplicaCount": int64(1), "maxReplicaCount": int64(5),
			"pollingInterval": int64(5), "cooldownPeriod": int64(10),
			// Without a behavior the HPA holds a scale-down for 300 seconds, which
			// would make every step as slow as that.
			"advanced": map[string]any{"horizontalPodAutoscalerConfig": map[string]any{"behavior": map[string]any{
				"scaleDown": map[string]any{"stabilizationWindowSeconds": int64(0), "selectPolicy": "Max",
					"policies": []any{map[string]any{"type": "Percent", "value": int32(100), "periodSeconds": int64(5)}}},
				"scaleUp": map[string]any{"stabilizationWindowSeconds": int64(0), "selectPolicy": "Max",
					"policies": []any{map[string]any{"type": "Percent", "value": int32(100), "periodSeconds": int64(5)}}},
			}}},
			"fallback": map[string]any{"failureThreshold": int64(3), "replicas": int64(2)},
			"triggers": []any{map[string]any{
				"type": "metrics-api", "name": "sartor-forecast", "metricType": "AverageValue",
				"metadata": map[string]any{"url": url, "valueLocation": "pods", "targetValue": "1"},
			}},
		},
	}}
	_, err = w.dyn.Resource(scaledObjectGVR).Namespace(w.shopNS).Create(ctx, w.scaledObject, metav1.CreateOptions{})
	require.NoError(w.t, err)
}

func (w *kedaWorld) deleteNamespace(ns string) {
	w.t.Helper()
	ctx := w.t.Context()
	err := w.kube.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return
	}
	require.NoError(w.t, err)
	require.EventuallyWithT(w.t, func(c *assert.CollectT) {
		_, err := w.kube.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
		assert.True(c, apierrors.IsNotFound(err), "namespace %s is still there: %v", ns, err)
	}, 3*time.Minute, 2*time.Second)
}

func (w *kedaWorld) createService() {
	w.t.Helper()
	w.service = &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: ServiceName, Namespace: w.agentNS,
			Labels: map[string]string{"app": "forecast-responder"}},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "forecast-responder"},
			Ports:    []corev1.ServicePort{{Name: "forecast", Port: Port, TargetPort: intstr.FromInt(Port)}},
		},
	}
	_, err := w.kube.CoreV1().Services(w.agentNS).Create(w.t.Context(), w.service, metav1.CreateOptions{})
	require.NoError(w.t, err)
}

func (w *kedaWorld) deleteService() {
	w.t.Helper()
	require.NoError(w.t, w.kube.CoreV1().Services(w.agentNS).Delete(w.t.Context(), ServiceName, metav1.DeleteOptions{}))
	require.EventuallyWithT(w.t, func(c *assert.CollectT) {
		_, err := w.kube.CoreV1().Services(w.agentNS).Get(w.t.Context(), ServiceName, metav1.GetOptions{})
		assert.True(c, apierrors.IsNotFound(err))
	}, time.Minute, time.Second)
}

func (w *kedaWorld) waitResponder() {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(w.t.Context(), 3*time.Minute)
	defer cancel()
	require.EventuallyWithT(w.t, func(c *assert.CollectT) {
		deployment, err := w.kube.AppsV1().Deployments(w.agentNS).Get(ctx, "forecast-responder", metav1.GetOptions{})
		assert.NoError(c, err)
		if err == nil {
			assert.EqualValues(c, 1, deployment.Status.ReadyReplicas)
		}
	}, 3*time.Minute, 2*time.Second, "the responder doesn't come up")
}

func (w *kedaWorld) setMode(mode string, pods int) {
	w.t.Helper()
	ctx := w.t.Context()
	cm, err := w.kube.CoreV1().ConfigMaps(w.agentNS).Get(ctx, "forecast-responder-mode", metav1.GetOptions{})
	require.NoError(w.t, err)
	cm.Data["mode"], cm.Data["pods"] = mode, fmt.Sprint(pods)
	_, err = w.kube.CoreV1().ConfigMaps(w.agentNS).Update(ctx, cm, metav1.UpdateOptions{})
	require.NoError(w.t, err)
	podsList, err := w.kube.CoreV1().Pods(w.agentNS).List(ctx, metav1.ListOptions{
		LabelSelector: "app=forecast-responder",
	})
	require.NoError(w.t, err)
	for _, pod := range podsList.Items {
		require.NoError(w.t, w.kube.CoreV1().Pods(w.agentNS).Delete(ctx, pod.Name, metav1.DeleteOptions{}))
	}
	w.waitResponder()
}

func (w *kedaWorld) replicas() int32 {
	w.t.Helper()
	deployment, err := w.kube.AppsV1().Deployments(w.shopNS).Get(w.t.Context(), "web", metav1.GetOptions{})
	require.NoError(w.t, err)
	if deployment.Spec.Replicas == nil {
		return 0
	}
	return *deployment.Spec.Replicas
}

func (w *kedaWorld) wantReplicas(want int32, why string) {
	w.t.Helper()
	require.EventuallyWithT(w.t, func(c *assert.CollectT) {
		assert.Equal(c, want, w.replicas(), why)
	}, 3*time.Minute, 2*time.Second, why)
}

func (w *kedaWorld) pause(paused bool) {
	w.t.Helper()
	ctx := w.t.Context()
	current, err := w.dyn.Resource(scaledObjectGVR).Namespace(w.shopNS).Get(ctx, "web", metav1.GetOptions{})
	require.NoError(w.t, err)
	annotations := current.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	if paused {
		annotations["autoscaling.keda.sh/paused"] = "true"
	} else {
		delete(annotations, "autoscaling.keda.sh/paused")
	}
	current.SetAnnotations(annotations)
	_, err = w.dyn.Resource(scaledObjectGVR).Namespace(w.shopNS).Update(ctx, current, metav1.UpdateOptions{})
	require.NoError(w.t, err)
}
