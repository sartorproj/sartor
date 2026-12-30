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

// Package gpu decides what to recommend for workloads with GPUs, and which of
// it lowers the bill. It has no I/O: it works on the snapshots of
// internal/metrics.
package gpu

import (
	"cmp"
	"math"
	"strings"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/pricing"
)

// Kind is what a Recommendation proposes.
type Kind string

const (
	// KindNeverRan: no pod ran in the window, and one waits for a GPU.
	KindNeverRan Kind = "neverRan"
	// KindNotMeasured: the data is missing or can't be trusted; see Reason.
	KindNotMeasured Kind = "notMeasured"
	KindIdle        Kind = "idle"
	KindMostlyIdle  Kind = "mostlyIdle"
	KindFewerGPUs   Kind = "fewerGPUs"
	KindSmallerGPU  Kind = "smallerGPU"
	// KindMIG is a MIG instance instead of a whole GPU, or a smaller instance.
	KindMIG         Kind = "mig"
	KindTimeSlicing Kind = "timeSlicing"
	KindFits        Kind = "fits"
)

// Values of Recommendation.Reason for KindNotMeasured.
const (
	ReasonNoSamples    = "noSamples"
	ReasonShortHistory = "shortHistory"
	ReasonLowCoverage  = "lowCoverage"
	ReasonSharedGPU    = "sharedGPU"
	// ReasonMIGWithoutEngineMetric: GPU utilization doesn't exist for MIG
	// instances.
	ReasonMIGWithoutEngineMetric = "migWithoutEngineMetric"
	// ReasonPending: a pod waits for a GPU, but not for long yet.
	ReasonPending = "pending"
	// ReasonNotRunning: a workload without pods holds no GPU.
	ReasonNotRunning = "notRunning"
)

// Values of Recommendation.Reason for KindFits: why a smaller GPU and sharing
// were not looked at.
const (
	ReasonUnknownModel = "unknownModel"
	ReasonMixedModels  = "mixedModels"
)

// Values of Recommendation.Notes.
const (
	NoteStandby        = "A GPU that is kept ready on purpose looks the same as one that is not needed."
	NoteTestFirst      = "Test it first: requests take longer on a slower GPU, which metrics can't predict."
	NoteNotIsolated    = "GPU memory is not isolated: one pod that uses too much can make the others fail. The setting changes every GPU of the node."
	NoteMIGMode        = "MIG has to be turned on for the GPU, which must be idle for that."
	NoteReservedMemory = "Most GPU memory is in use. Frameworks such as vLLM and JAX reserve it at start, so the need may be lower; that can't be measured."
)

// The thresholds of the rules.
const (
	// idleShare and mostlyIdleShare are the largest busy shares.
	idleShare, mostlyIdleShare = 0.01, 0.10
	minHistory                 = 7 * 24 * time.Hour
	minCoverage                = 0.9
	// minGPUHours is how long the pods must have run in the window, per GPU of
	// a pod. Jobs need minRuns instead.
	minGPUHours = 24
	minRuns     = 3
	// maxPending is how long a pod may wait for a GPU, for example until a node
	// is added.
	maxPending = time.Hour
	// memoryHeadroom is what the memory peak is multiplied with.
	memoryHeadroom = 1.2
	// maxActivity is the highest P99 activity on the new GPU.
	maxActivity = 0.8
	// usableMemory and usableMIGMemory are the shares of the nominal memory that
	// can be used. A T4 of 16 GB reports 15 GiB.
	usableMemory, usableMIGMemory = 0.93, 0.9
	// maxPriceShare is the highest price of a replacement, relative to now.
	maxPriceShare = 0.8
	// maxSlices is the most pods that share a GPU by time-slicing.
	maxSlices = 4
	// reservedShare is the memory use from which NoteReservedMemory is given.
	reservedShare = 0.8

	bytesPerGiB = 1 << 30
)

// Recommendation is the result for one workload.
type Recommendation struct {
	Workload metrics.GPUWorkloadRef
	Kind     Kind
	// Reason is a code for KindNotMeasured, for example shortHistory, and for
	// KindFits when not every rule could be applied.
	Reason string
	// Confidence is nil when nothing is recommended.
	Confidence *autoscalingv1alpha1.AnalysisConfidence
	// PerPod is the number of GPUs a pod needs afterwards; zero when idle.
	PerPod int32
	// Model is the key of the GPU model afterwards; empty when it is unknown.
	Model string
	// MIGProfile is set for KindMIG, and PodsPerGPU for KindMIG and
	// KindTimeSlicing.
	MIGProfile string
	PodsPerGPU int32
	// Notes warn about the recommendation, for example that GPU memory is not
	// isolated.
	Notes []string
	// Alternatives are the other rules that apply. They replace the
	// recommendation, they don't add to it.
	Alternatives []Recommendation
}

// Input is what Recommend needs besides the workload.
type Input struct {
	// Now and Window are those of the snapshot.
	Now    time.Time
	Window time.Duration
	// Own are the prices of spec.pricing.gpus. When both models have one, they
	// decide whether a smaller GPU is cheaper, instead of the machines.
	Own pricing.GPUPrices
	// Requests are the CPU and memory requests of the largest pod; zero when
	// unknown. A machine with a smaller GPU must have room for them.
	Requests metrics.CPUMemory
}

// Recommend decides about one workload. market are the GPU machines it could
// move to, in the region it runs in; without any, no smaller GPU is recommended.
func Recommend(w metrics.GPUWorkload, market []pricing.Machine, in Input) Recommendation {
	result := Recommendation{Workload: w.GPUWorkloadRef, PerPod: w.PerPod}
	if w.Usage != nil && len(w.Usage.Models) == 1 {
		result.Model = ModelKey(w.Usage.Models[0])
	}
	if kind, reason := unmeasured(&w, in); kind != "" {
		result.Kind, result.Reason = kind, reason
		return result
	}

	e := evaluation{w: &w, usage: w.Usage, in: in, market: market, base: result}
	e.model, e.known = ModelOf(result.Model)
	var matches []Recommendation
	for _, rule := range []func() (Recommendation, bool){
		e.idle, e.fewerGPUs, e.smallerGPU, e.mig, e.timeSlicing,
	} {
		r, ok := rule()
		if !ok {
			continue
		}
		r.Confidence = e.confidence(r.Kind)
		matches = append(matches, r)
		if r.Kind == KindIdle {
			break
		}
	}
	if len(matches) > 0 {
		result = matches[0]
		result.Alternatives = matches[1:]
		if len(result.Alternatives) == 0 {
			result.Alternatives = nil
		}
		return result
	}

	result.Kind = KindFits
	switch {
	case len(w.Usage.Models) > 1:
		result.Reason = ReasonMixedModels
	case !e.known:
		result.Reason = ReasonUnknownModel
	}
	if u := w.Usage; float64(u.MemoryPeakBytes) >= reservedShare*float64(u.MemoryTotalBytes) && u.MemoryTotalBytes > 0 {
		result.Notes = []string{NoteReservedMemory}
	}
	return result
}

// unmeasured returns KindNeverRan or KindNotMeasured with its reason, or
// nothing when the usage can be judged.
func unmeasured(w *metrics.GPUWorkload, in Input) (Kind, string) {
	u := w.Usage
	ran := w.Running > 0 || w.Finished > 0 || u != nil && u.GPUHours > 0
	switch {
	case !ran && w.Pending > 0:
		if w.PendingSince == nil || w.PendingSince.IsZero() || in.Now.Sub(*w.PendingSince) <= maxPending {
			return KindNotMeasured, ReasonPending
		}
		return KindNeverRan, ""
	case w.Running <= 0 && w.Pending <= 0 && !w.Completes:
		return KindNotMeasured, ReasonNotRunning
	case u == nil || !plausible(u):
		return KindNotMeasured, ReasonNoSamples
	case u.Shared || strings.HasSuffix(w.Resource, ".shared"):
		return KindNotMeasured, ReasonSharedGPU
	case onMIG(w) && !u.EngineMetric:
		return KindNotMeasured, ReasonMIGWithoutEngineMetric
	case shortHistory(w, in):
		return KindNotMeasured, ReasonShortHistory
	case u.Coverage < minCoverage:
		return KindNotMeasured, ReasonLowCoverage
	}
	return "", ""
}

// plausible rejects usage that is not a number or out of range, and usage
// without any time.
func plausible(u *metrics.GPUUsage) bool {
	for _, share := range []float64{u.Coverage, u.BusyShare, u.ActivityP99} {
		// Rounding can put a share a little above 1.
		if !(share >= 0 && share <= 1.01) {
			return false
		}
	}
	return u.GPUHours > 0 && !math.IsInf(u.GPUHours, 0) && u.MemoryPeakBytes >= 0 && u.MemoryTotalBytes >= 0
}

func onMIG(w *metrics.GPUWorkload) bool {
	return w.Usage != nil && len(w.Usage.MIGProfiles) > 0 || strings.Contains(w.Resource, "/mig-")
}

func shortHistory(w *metrics.GPUWorkload, in Input) bool {
	if w.Completes {
		return w.Finished < minRuns
	}
	first := w.Usage.First
	// The oldest sample can be up to two steps after the start of the window.
	return in.Window < minHistory || first.IsZero() || in.Now.Sub(first) < minHistory-2*metrics.GPUStep ||
		w.Usage.GPUHours < minGPUHours*float64(max(w.PerPod, 1))
}

// evaluation is the state of one call of Recommend.
type evaluation struct {
	w      *metrics.GPUWorkload
	usage  *metrics.GPUUsage
	in     Input
	market []pricing.Machine
	// base is the recommendation with what doesn't change.
	base Recommendation
	// model is that of all GPUs of the workload, when known.
	model Model
	known bool
}

func (e *evaluation) idle() (Recommendation, bool) {
	r := e.base
	r.Notes = []string{NoteStandby}
	switch {
	case e.usage.BusyShare <= idleShare:
		r.Kind, r.PerPod = KindIdle, 0
	case e.usage.BusyShare <= mostlyIdleShare:
		r.Kind = KindMostlyIdle
	default:
		return r, false
	}
	return r, true
}

func (e *evaluation) fewerGPUs() (Recommendation, bool) {
	r := e.base
	r.Kind, r.PerPod = KindFewerGPUs, e.usage.UsedPerPod
	return r, !onMIG(e.w) && e.usage.UsedPerPod >= 1 && e.usage.UsedPerPod < e.w.PerPod
}

// comparable tells whether the usage says enough to put the pod on another GPU:
// it has one GPU of a known model, and its memory and activity were measured.
func (e *evaluation) comparable() bool {
	return e.known && len(e.usage.Models) == 1 && e.w.PerPod == 1 && e.usage.MemoryPeakBytes > 0 && e.usage.ActivityP99 > 0
}

// fits tells whether pods with the usage of this workload fit in the memory, on
// a GPU on which their work takes ratio times as long.
func (e *evaluation) fits(pods int32, usableGiB, ratio float64) bool {
	n := float64(pods)
	return n*float64(e.usage.MemoryPeakBytes)*memoryHeadroom <= usableGiB*bytesPerGiB &&
		n*e.usage.ActivityP99*ratio <= maxActivity
}

func (e *evaluation) smallerGPU() (Recommendation, bool) {
	r := e.base
	if !e.comparable() || onMIG(e.w) {
		return r, false
	}
	keys := map[string]bool{}
	for key := range e.in.Own {
		keys[key] = true
	}
	for i := range e.market {
		keys[e.market[i].Model] = true
	}
	best := math.Inf(1)
	for key := range keys {
		target, ok := ModelOf(key)
		if !ok || key == e.model.Key {
			continue
		}
		ratio, ok := e.model.speedRatio(target)
		if !ok || !e.fits(1, usableMemory*target.MemoryGiB, ratio) {
			continue
		}
		share, ok := e.priceShare(target.Key)
		if !ok || share > maxPriceShare || share > best || share == best && target.Key > r.Model {
			continue
		}
		best, r.Model = share, target.Key
	}
	r.Kind, r.Notes = KindSmallerGPU, []string{NoteTestFirst}
	return r, !math.IsInf(best, 1)
}

// priceShare is the price of a GPU of the other model relative to the current
// one. Own prices are only compared with own prices.
func (e *evaluation) priceShare(model string) (float64, bool) {
	now, ok := e.in.Own.Of(e.model.Key)
	then, both := e.in.Own.Of(model)
	if ok && both {
		return then / now, true
	}
	now, ok = e.perGPU(e.model.Key)
	then, both = e.perGPU(model)
	return then / now, ok && both
}

// perGPU is the lowest price per GPU of a machine with the model on which the
// share of one GPU has room for the pod.
func (e *evaluation) perGPU(model string) (float64, bool) {
	best := math.Inf(1)
	for i := range e.market {
		m := &e.market[i]
		gpus := float64(m.GPUs)
		if m.Model != model || gpus <= 0 || !(m.PerHour > 0) ||
			e.in.Requests.CPUCores > m.VCPU/gpus ||
			float64(e.in.Requests.MemoryBytes) > machineMemory*m.MemoryGiB*bytesPerGiB/gpus {
			continue
		}
		best = min(best, m.PerHour/gpus)
	}
	return best, !math.IsInf(best, 1)
}

func (e *evaluation) mig() (Recommendation, bool) {
	r := e.base
	r.Kind, r.Notes = KindMIG, []string{NoteTestFirst}
	if !e.comparable() || e.w.Completes {
		return r, false
	}
	// now is the instance or whole GPU the usage was measured on.
	now := MIGProfile{MemoryGiB: e.model.MemoryGiB, ComputeShare: 1, PerGPU: 1}
	if onMIG(e.w) {
		if len(e.usage.MIGProfiles) != 1 {
			return r, false
		}
		var ok bool
		if now, ok = e.model.profile(e.usage.MIGProfiles[0]); !ok {
			return r, false
		}
	} else {
		r.Notes = append(r.Notes, NoteMIGMode)
	}
	for _, p := range e.model.MIG {
		if p.PerGPU <= now.PerGPU || p.MemoryGiB > now.MemoryGiB ||
			!e.fits(1, usableMIGMemory*p.MemoryGiB, e.speedShare(now)/e.speedShare(p)) {
			continue
		}
		if !onMIG(e.w) && gpusFor(e.pods(), p.PerGPU) >= e.pods() {
			return r, false
		}
		r.MIGProfile, r.PodsPerGPU = p.Name, p.PerGPU
		return r, true
	}
	return r, false
}

// speedShare is the part of the GPU's speed an instance has: of its compute or
// its memory bandwidth, whichever is less.
func (e *evaluation) speedShare(p MIGProfile) float64 {
	return min(p.ComputeShare, p.MemoryGiB/e.model.MemoryGiB)
}

func (e *evaluation) timeSlicing() (Recommendation, bool) {
	r := e.base
	r.Kind, r.Notes = KindTimeSlicing, []string{NoteNotIsolated}
	if !e.comparable() || e.w.Completes || onMIG(e.w) || len(e.model.MIG) > 0 {
		return r, false
	}
	for n := min(e.pods(), maxSlices); n >= 2; n-- {
		if e.fits(n, usableMemory*e.model.MemoryGiB, 1) {
			r.PodsPerGPU = n
			return r, true
		}
	}
	return r, false
}

func (e *evaluation) pods() int32 { return e.w.Running + e.w.Pending }

// gpusFor is the number of GPUs for the pods.
func gpusFor(pods, perGPU int32) int32 { return (pods + perGPU - 1) / perGPU }

// compareRefs sorts workloads.
func compareRefs(a, b metrics.GPUWorkloadRef) int {
	return cmp.Or(
		strings.Compare(a.Cluster, b.Cluster), strings.Compare(a.Namespace, b.Namespace),
		strings.Compare(a.Name, b.Name), strings.Compare(a.Kind, b.Kind),
	)
}
