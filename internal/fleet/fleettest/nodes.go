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

package fleettest

import (
	"fmt"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
)

// NodesAt is a time at which the nodes of KarpenterNodes are three days old. It is
// recent, because the server forgets what was long ago.
var NodesAt = time.Now().UTC().Truncate(time.Hour)

// KarpenterNodes is a cluster where Karpenter manages the nodes node-0, node-1 and so
// on, but not the last one, so that the pods of all others have a place to go. Each has
// a pod of its own Deployment app-0, app-1 and so on. Those in held have do-not-disrupt.
func KarpenterNodes(t testing.TB, count int, held ...int) *collecttest.API {
	t.Helper()
	created := metav1.NewTime(NodesAt.Add(-72 * time.Hour))
	nodes, pods := make([]corev1.Node, count), make([]corev1.Pod, count)
	for i := range count {
		node := fmt.Sprintf("node-%d", i)
		nodes[i] = corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: node, CreationTimestamp: created, Labels: map[string]string{
				corev1.LabelHostname: node, corev1.LabelInstanceTypeStable: "m7i.xlarge", corev1.LabelTopologyRegion: "us-east-1",
				corev1.LabelTopologyZone: "us-east-1a", "karpenter.sh/nodepool": "general", "karpenter.sh/capacity-type": "on-demand",
			}},
			Spec: corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-" + node},
			Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{"cpu": resource.MustParse("4"), "memory": resource.MustParse("16Gi"), "pods": resource.MustParse("58")},
				Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		}
		app := fmt.Sprintf("app-%d", i)
		pods[i] = corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "shop", Name: app + "-6d4cf56db6-x", CreationTimestamp: created, Annotations: map[string]string{},
				Labels:          map[string]string{"app": app, "pod-template-hash": "6d4cf56db6"},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: app + "-6d4cf56db6", Controller: ptr.To(true)}},
			},
			Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("1Gi")},
			}}}},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning, StartTime: &created, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			},
		}
	}
	delete(nodes[count-1].Labels, "karpenter.sh/nodepool")
	for _, i := range held {
		pods[i].Annotations["karpenter.sh/do-not-disrupt"] = "true"
	}
	api := collecttest.New(t)
	api.Nodes(nodes...)
	api.Pods(pods...)
	api.NodePools(KarpenterPool("WhenEmptyOrUnderutilized"))
	karpenter := appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "karpenter"}}
	karpenter.Spec.Template.Spec.Containers = []corev1.Container{{Name: "controller", Image: "public.ecr.aws/karpenter/controller:1.14.0"}}
	api.Serve("deployments", collecttest.Of(func(l []appsv1.Deployment) runtime.Object { return &appsv1.DeploymentList{Items: l} }, karpenter))
	return api
}

// KarpenterPool is the NodePool of KarpenterNodes with this policy.
func KarpenterPool(policy string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "karpenter.sh/v1", "kind": "NodePool", "metadata": map[string]any{"name": "general"},
		"spec": map[string]any{"disruption": map[string]any{"consolidationPolicy": policy, "consolidateAfter": "0s"}},
	}}
}
