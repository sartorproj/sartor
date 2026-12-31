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

package collect

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/sartorproj/sartor/internal/agentlink"
)

var began = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

// startCluster feeds the collector for starts like a reflector.
type startCluster struct {
	t *testing.T
	c *Collector
	s *starts
}

func newStartCluster(t *testing.T, targets ...string) startCluster {
	t.Helper()
	all := All(registry(t))
	for _, c := range all {
		if c.Capability != CapabilityScaledObject {
			continue
		}
		for _, target := range targets {
			require.NoError(t, store{c}.Add(parse(t, fmt.Sprintf(`
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata: {name: %[1]s, namespace: shop}
spec: {scaleTargetRef: {name: %[1]s}}`, target))))
		}
	}
	c := StartsOf(all)
	return startCluster{t: t, c: c, s: c.sink.(*starts)}
}

type podOption func(*corev1.Pod)

func readyAfter(d time.Duration) podOption {
	return func(p *corev1.Pod) {
		p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{
			Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(p.CreationTimestamp.Add(d)),
		})
	}
}

func unschedulable(p *corev1.Pod) {
	p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
	})
}

// pod returns one of the Deployment workload, created some time after began.
func pod(workload, version, name string, created time.Duration, options ...podOption) *corev1.Pod {
	p := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "shop", Name: workload + "-" + version + "-" + name, UID: types.UID(name), CreationTimestamp: metav1.NewTime(began.Add(created)),
			Labels: map[string]string{"pod-template-hash": version},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: workload + "-" + version, Controller: new(true),
			}},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Env: []corev1.EnvVar{{Name: "PASSWORD", Value: "secret"}}}}},
	}
	for _, o := range options {
		o(p)
	}
	return p
}

func (k startCluster) raw(p *corev1.Pod) *unstructured.Unstructured {
	k.t.Helper()
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(p)
	require.NoError(k.t, err)
	return &unstructured.Unstructured{Object: u}
}

func (k startCluster) see(pods ...*corev1.Pod) {
	k.t.Helper()
	for _, p := range pods {
		require.NoError(k.t, k.s.Add(k.raw(p)))
	}
}

// starts returns the seconds of the starts of a workload, with a "+" after those that waited.
func (k startCluster) starts(kind, workload string) (out []string) {
	k.t.Helper()
	k.c.Items(func(i *Item) {
		if i.Key != agentlink.PodStartsKey("shop", kind, workload) {
			return
		}
		assert.NotContains(k.t, string(i.Object.GetContent()), "secret")
		var content agentlink.PodStarts
		require.NoError(k.t, json.Unmarshal(i.Object.GetContent(), &content))
		for _, s := range content.Starts {
			text := fmt.Sprint(s.Seconds)
			if s.WaitedForNode {
				text += "+"
			}
			out = append(out, text)
		}
	})
	return out
}

func TestStarts(t *testing.T) {
	const s, m = time.Second, time.Minute
	k := newStartCluster(t, "web")
	old := pod("web", "v1", "a", -time.Hour, readyAfter(m))
	k.see(old)
	assert.Empty(t, k.starts("Deployment", "web"), "nobody saw it start")

	k.see(pod("web", "v1", "b", 0), pod("web", "v1", "b", 0, readyAfter(40*s)))
	k.see(pod("web", "v1", "c", m), pod("web", "v1", "c", m, unschedulable), pod("web", "v1", "c", m), pod("web", "v1", "c", m, readyAfter(200*s)))
	assert.Equal(t, []string{"40", "200+"}, k.starts("Deployment", "web"))

	k.see(pod("web", "v1", "b", 0), pod("web", "v1", "b", 0, readyAfter(20*m)))
	assert.Len(t, k.starts("Deployment", "web"), 2, "a pod that is ready again didn't start")

	k.see(pod("web", "v1", "never", 2*m))
	assert.Len(t, k.starts("Deployment", "web"), 2, "a pod that is never ready has no start")

	// A rollout: neither its pods nor one of the old version during it count.
	k.see(pod("web", "v2", "d", 3*m), pod("web", "v2", "d", 3*m, readyAfter(500*s)))
	k.see(pod("web", "v2", "e", 4*m), pod("web", "v2", "e", 4*m, readyAfter(500*s)))
	k.see(pod("web", "v1", "f", 5*m), pod("web", "v1", "f", 5*m, readyAfter(500*s)))
	assert.Len(t, k.starts("Deployment", "web"), 2)

	// Afterwards the new version counts.
	for _, name := range []string{"a", "b", "c", "f", "never"} {
		require.NoError(t, k.s.Delete(k.raw(pod("web", "v1", name, 0))))
	}
	k.see(pod("web", "v2", "g", 6*m), pod("web", "v2", "g", 6*m, readyAfter(30*s)))
	assert.Equal(t, []string{"40", "200+", "30"}, k.starts("Deployment", "web"))

	// Listing everything again changes nothing, also for a pod that was listed while it started.
	starting := pod("web", "v2", "h", 7*m)
	k.see(starting)
	require.NoError(t, k.s.Replace([]any{k.raw(starting), k.raw(pod("web", "v2", "g", 6*m, readyAfter(30*s)))}, ""))
	k.see(pod("web", "v2", "h", 7*m, readyAfter(35*s)))
	assert.Equal(t, []string{"40", "200+", "30", "35"}, k.starts("Deployment", "web"))
}

func TestStarts_OnlyScaledWorkloads(t *testing.T) {
	k := newStartCluster(t, "web")
	k.see(pod("other", "v1", "a", 0, readyAfter(time.Second)), pod("other", "v1", "b", 0), pod("other", "v1", "b", 0, readyAfter(time.Second)))
	bare := pod("web", "v1", "c", 0)
	bare.OwnerReferences = nil
	k.see(bare)
	assert.Empty(t, k.starts("Deployment", "other"))
	assert.Zero(t, k.c.Status().Count)
	assert.Len(t, k.s.pods, 2, "a pod without a workload isn't kept")
}

func TestStarts_StatefulSetUsesNamesAgain(t *testing.T) {
	k := newStartCluster(t)
	for _, c := range []*Collector{k.s.scaled} {
		require.NoError(t, store{c}.Add(parse(t, `
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata: {name: db, namespace: shop}
spec: {scaleTargetRef: {kind: StatefulSet, name: db}}`)))
	}
	of := func(uid, name string, created time.Duration, options ...podOption) *corev1.Pod {
		p := pod("db", "v1", name, created, options...)
		p.Name, p.UID, p.Labels = "db-"+name, types.UID(uid), map[string]string{"controller-revision-hash": "v1"}
		p.OwnerReferences[0].Kind, p.OwnerReferences[0].Name = "StatefulSet", "db"
		return p
	}
	k.see(of("1", "0", 0, readyAfter(time.Second)), of("2", "1", 0, readyAfter(time.Second)))
	k.see(of("3", "1", time.Hour), of("3", "1", time.Hour, readyAfter(70*time.Second)))
	assert.Equal(t, []string{"70"}, k.starts("StatefulSet", "db"))
}

func TestStarts_KeepsTheLast(t *testing.T) {
	k := newStartCluster(t, "web")
	k.see(pod("web", "v1", "first", 0, readyAfter(time.Second)))
	for i := range maxStarts + 5 {
		name, at := fmt.Sprint("p", i), time.Duration(i)*time.Second
		k.see(pod("web", "v1", name, at), pod("web", "v1", name, at, readyAfter(time.Duration(i)*time.Second)))
	}
	got := k.starts("Deployment", "web")
	require.Len(t, got, maxStarts)
	assert.Equal(t, "5", got[0])
}
