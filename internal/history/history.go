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

// Package history keeps the daily recommendations and the pull requests of
// workloads for longer than the status of a Tailoring has room for.
package history

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"time"

	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/store"
)

// Workload identifies a workload. Its cluster is always set.
type Workload autoscalingv1alpha1.TargetIdentity

// In returns the workload i in its cluster: the one it names, or cluster, the one
// its Tailoring is in.
func In(cluster string, i autoscalingv1alpha1.TargetIdentity) Workload {
	i.Cluster = cmp.Or(i.Cluster, cluster)
	return Workload(i)
}

// Point is the recommendation of one UTC day.
type Point = autoscalingv1alpha1.RecommendationPoint

// Change is a pull request that Sartor opened, or wants to open.
type Change struct {
	ID       string
	Workload Workload
	// Tailoring is the Tailoring it was opened for.
	Tailoring types.NamespacedName
	// TailoringCluster is the cluster the Tailoring is in. It is empty for that
	// of Sartor when it was saved before there were agents.
	TailoringCluster string
	Record           autoscalingv1alpha1.ChangeRecord
	// Ignored is true when it was closed with the label sartor-ignore.
	Ignored bool

	// RequestedBy is who asked for it, or nil if that isn't known.
	RequestedBy *actor.Actor
	// Proposed is true before there is a pull request, and WaitingFor says then what
	// it waits for, if anything.
	Proposed bool
	// Held is true when somebody has to approve it before it is written.
	Held       bool
	WaitingFor *Wait
	// Withdrawn is set when it was given up before there was a pull request.
	Withdrawn *Withdrawal

	// left is true when a controller has left it some time ago.
	left bool
}

// Withdrawal is when a change was given up, and why.
type Withdrawal struct {
	Time   time.Time
	Reason string
	// Rejected is true when somebody decided against it.
	Rejected bool
}

// Phase returns how far c is.
func (c *Change) Phase() Phase {
	switch {
	case c.Withdrawn != nil && c.Withdrawn.Rejected:
		return Rejected
	case c.Withdrawn != nil:
		return Withdrawn
	case c.Proposed:
		return Proposed
	}
	if c.Ignored && c.Record.State == provider.StateClosed {
		return Ignored
	}
	return PhaseOf(&c.Record)
}

// PointsOf returns the points in the status of t, which is in cluster, and the
// workload they are about. It returns none when that workload isn't known.
func PointsOf(t *autoscalingv1alpha1.Tailoring, cluster string) (Workload, []Point) {
	if engine.AnalysisTargetUnknown(t) {
		return Workload{}, nil
	}
	return In(cluster, observedTarget(t)), t.Status.RecommendationHistory
}

// ChangesOf returns the pull requests in the status of t, which is in cluster.
func ChangesOf(t *autoscalingv1alpha1.Tailoring, cluster string) []Change {
	changes := make([]Change, 0, len(t.Status.Changes))
	var tailoring types.NamespacedName
	if !store.WithoutTailoring(t) {
		tailoring = types.NamespacedName{Namespace: t.Namespace, Name: t.Name}
	}
	for _, record := range t.Status.Changes {
		target := observedTarget(t)
		if record.Target != nil {
			target = *record.Target
		}
		changes = append(changes, Change{
			ID: changeID(tailoring, &record, cluster), Workload: In(cluster, target), Record: record,
			Tailoring: tailoring, TailoringCluster: cluster,
			Ignored: t.Status.Ignored && record.Applied == nil && record.PRNumber == t.Status.PRNumber && record.PRUrl == t.Status.PRUrl,
		})
	}
	return changes
}

func observedTarget(t *autoscalingv1alpha1.Tailoring) autoscalingv1alpha1.TargetIdentity {
	if t.Status.ObservedTarget != nil {
		return *t.Status.ObservedTarget
	}
	return t.TargetIdentity()
}

// changeID is the same wherever the record is read from.
func changeID(tailoring types.NamespacedName, record *autoscalingv1alpha1.ChangeRecord, cluster string) string {
	if record.ID != "" {
		return record.ID
	}
	pullRequest := record.PRUrl
	if pullRequest == "" {
		pullRequest = cluster + "#" + strconv.Itoa(record.PRNumber)
	}
	sum := sha256.Sum256([]byte(tailoring.String() + "\n" + pullRequest))
	return hex.EncodeToString(sum[:16])
}

// MergePoints returns one point for each day, oldest first. When two are of the
// same day, the later analysis counts.
func MergePoints(points ...[]Point) []Point {
	days := map[time.Time]Point{}
	for _, p := range slices.Concat(points...) {
		if last, ok := days[day(p)]; !ok || last.Time.Before(&p.Time) {
			days[day(p)] = p
		}
	}
	merged := make([]Point, 0, len(days))
	for _, p := range days {
		merged = append(merged, p)
	}
	slices.SortFunc(merged, func(a, b Point) int { return a.Time.Compare(b.Time.Time) })
	return merged
}

func day(p Point) time.Time { return p.Time.UTC().Truncate(24 * time.Hour) }

// CompareChanges sorts the newest first.
func CompareChanges(a, b Change) int {
	return cmp.Or(b.Record.CreatedAt.Compare(a.Record.CreatedAt.Time), cmp.Compare(a.ID, b.ID))
}
