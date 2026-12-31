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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"

	"github.com/sartorproj/sartor/internal/nodes"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
)

// random returns a part of a name as Kubernetes makes them, which can't be
// compressed well.
func random(seed, length int) string {
	sum := sha256.Sum256([]byte(strconv.Itoa(seed)))
	return hex.EncodeToString(sum[:])[:length]
}

// serveCluster serves a cluster with this many pods, which are made when they are
// asked for. Ten pods are alike, and each has as much in it as usual.
func serveCluster(api *collecttest.API, podCount, nodeCount int) {
	api.Serve("nodes", func(offset, limit int) (k8sruntime.Object, int) {
		l := &corev1.NodeList{}
		for i := offset; i < min(offset+limit, nodeCount); i++ {
			l.Items = append(l.Items, node(fmt.Sprintf("ip-10-%d-%d.eu-west-1.compute.internal", i/250, i%250)))
		}
		return l, nodeCount
	})
	api.Serve("pods", func(offset, limit int) (k8sruntime.Object, int) {
		l := &corev1.PodList{}
		for i := offset; i < min(offset+limit, podCount); i++ {
			workload := i / 10
			l.Items = append(l.Items, pod(fmt.Sprintf("web-%d-%s-%s", workload, random(workload, 10), random(i, 5)), func(p *corev1.Pod) {
				at := i * 31 % nodeCount
				p.Namespace = fmt.Sprintf("team-%d", workload%200)
				p.Spec.NodeName = fmt.Sprintf("ip-10-%d-%d.eu-west-1.compute.internal", at/250, at%250)
				p.Labels["app"] = fmt.Sprintf("web-%d", workload)
				p.CreationTimestamp = metav1.NewTime(created.Add(time.Duration(i*7919%1_000_000) * time.Second))
				p.OwnerReferences[0].Name = fmt.Sprintf("web-%d-%s", workload, random(workload, 10))
				p.Labels["pod-template-hash"] = random(workload, 10)
				p.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
					MaxSkew: 1, TopologyKey: corev1.LabelTopologyZone, WhenUnsatisfiable: corev1.DoNotSchedule,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": p.Labels["app"]}},
				}}
				for j := range 40 {
					p.Spec.Containers[0].Env = append(p.Spec.Containers[0].Env, corev1.EnvVar{Name: fmt.Sprintf("VARIABLE_%d", j), Value: "some value of a variable"})
				}
			}))
		}
		return l, podCount
	})
}

// A larger cluster can be measured with SARTOR_TEST_PODS and SARTOR_TEST_NODES.
func TestRead_Size(t *testing.T) {
	number := func(name string, or int) int {
		if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
			return n
		}
		return or
	}
	podCount, nodeCount := number("SARTOR_TEST_PODS", 10_000), number("SARTOR_TEST_NODES", 500)
	api := collecttest.New(t)
	serveCluster(api, podCount, nodeCount)
	r := reader(t, api)

	defer debug.SetGCPercent(debug.SetGCPercent(20))
	runtime.GC()
	var before, now runtime.MemStats
	runtime.ReadMemStats(&before)
	peak, stop, done := uint64(0), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				runtime.ReadMemStats(&now)
				peak = max(peak, now.HeapAlloc)
			}
		}
	}()
	began := time.Now()
	s, err := r.Read(t.Context(), r.Check(t.Context()))
	took := time.Since(began)
	close(stop)
	<-done
	require.NoError(t, err)
	require.NotNil(t, s)
	used := (int64(peak) - int64(before.HeapAlloc)) >> 20 //nolint:gosec // it is small
	t.Logf("%d pods on %d nodes: %d KiB in %s, with up to %d MiB of memory for the reader and the API of the test",
		podCount, nodeCount, len(s.Data)>>10, took.Round(time.Millisecond), used)
	assert.Less(t, len(s.Data), podCount*100+nodeCount*200)

	f, err := nodes.Decode(s.Data)
	require.NoError(t, err)
	assert.Len(t, f.GetPods(), podCount)
	assert.Len(t, f.GetNodes(), nodeCount)
	assert.Less(t, len(s.Data), nodes.MaxSize)
}
