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

package gpu

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
)

// randomAssessment assesses a random snapshot with random recommendations. The
// same seed always gives the same one.
func randomAssessment(seed uint64) Assessment {
	r := rand.New(rand.NewPCG(seed, 7))
	nodes := make([]metrics.GPUNode, 1+r.IntN(6))
	for i := range nodes {
		n := node(fmt.Sprintf("n%d", i))
		if r.IntN(3) == 0 {
			n = azureNode(n.Name)
		}
		free := n.GPUs
		for j := range r.IntN(12) {
			cpu, gibs := r.Float64()*12, int64(1+r.IntN(90))
			switch gpus := int32(1 + r.IntN(4)); {
			case r.IntN(6) == 0:
				n.Pods = append(n.Pods, daemonPod(fmt.Sprintf("d%d", j), cpu/8, gibs/8))
			case r.IntN(2) == 0 && gpus <= free:
				free -= gpus
				p := gpuPod(fmt.Sprintf("w%d-%d", r.IntN(5), gpus), gpus)
				p.Name, p.Requests = fmt.Sprintf("p%d-%d", i, j), resources(cpu, gibs)
				n.Pods = append(n.Pods, p)
			default:
				n.Pods = append(n.Pods, otherPod(fmt.Sprintf("o%d-%d", i, j), cpu, gibs))
			}
		}
		n.UnclaimedBusy = r.IntN(12) == 0
		nodes[i] = n
	}
	s := snapshot(nodes...)
	for i := range r.IntN(5) {
		s.Room = append(s.Room, metrics.NodeRoom{Node: fmt.Sprintf("room%d", i), Free: resources(r.Float64()*30, int64(r.IntN(200)))})
	}
	kinds := []Kind{KindIdle, KindIdle, KindIdle, KindFewerGPUs, KindSmallerGPU, KindTimeSlicing, KindMIG, KindMostlyIdle}
	var recs []Recommendation
	for i := range s.Workloads {
		w := &s.Workloads[i]
		w.Completes = r.IntN(15) == 0
		if r.IntN(12) == 0 {
			w.Pending = 1
		}
		if r.IntN(6) == 0 {
			continue
		}
		rec := recommendation(w.Name, kinds[r.IntN(len(kinds))])
		switch rec.Kind {
		case KindSmallerGPU:
			rec.Model, rec.PerPod = "l4", w.PerPod
		case KindTimeSlicing, KindMIG:
			rec.PodsPerGPU = int32(2 + r.IntN(4))
		}
		if r.IntN(3) == 0 {
			rec.Confidence = &autoscalingv1alpha1.AnalysisConfidence{Level: autoscalingv1alpha1.ConfidenceLow}
		}
		recs = append(recs, rec)
	}
	return Assess(s, recs, Prices{Provider: "aws", Region: "us-east-1"})
}

// The results of 5,000 random clusters, as they were before the node check
// was shared with the consolidation report. A change of the GPU rules changes
// the sum; a change of the shared code must not.
func TestAssess_Golden(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("other architectures round some sums of floating-point numbers differently")
	}
	sum := sha256.New()
	outcomes := map[Outcome]int{}
	blocked := map[string]int{}
	for seed := range uint64(5000) {
		a := randomAssessment(seed)
		data, err := json.Marshal(a)
		require.NoError(t, err)
		sum.Write(data)
		for _, n := range a.WithLow.Nodes {
			outcomes[n.Outcome]++
			for _, b := range n.Blocked {
				blocked[b]++
			}
		}
	}
	for _, o := range []Outcome{OutcomeFreed, OutcomeSmaller, OutcomeStays} {
		assert.Greater(t, outcomes[o], 300, o)
	}
	assert.Greater(t, blocked[BlockedNoRoom], 300)
	assert.Equal(t, "94e852e2d72d742e6b52c1b412c8a37c94aef8e34980b3848ff97b97932f8cfd", hex.EncodeToString(sum.Sum(nil)), "%v %v", outcomes, blocked)
}
