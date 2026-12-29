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

package metrics

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

// MaxFleetPoints bounds the steps of one FleetQuery.
const MaxFleetPoints = 1000

// FleetReader is implemented by sources that can total the requests, limits
// and usage of many workloads over time. It is optional: callers check for it
// with a type assertion.
type FleetReader interface {
	// GetFleetSeries returns the totals of the pods selected by q, one point
	// per step from q.Start to q.End inclusive.
	//
	// Only an invalid query returns an error. A series that cannot be read,
	// for example because it exceeds a limit of the backend, has no values
	// and is listed in FleetSeries.Errors; the others are still returned.
	GetFleetSeries(ctx context.Context, q FleetQuery) (*FleetSeries, error)
}

// WorkloadRef is a workload in a namespace.
type WorkloadRef struct {
	Namespace string
	Workload
	// Containers restricts the totals to these containers; empty means all.
	Containers []string
}

// FleetQuery selects the pods and the time range of a FleetSeries.
type FleetQuery struct {
	// Workloads restricts the totals to the pods of these workloads. Nil
	// selects every pod; empty but not nil selects none.
	Workloads []WorkloadRef
	// Clusters and Namespaces restrict the totals further; empty means all.
	// Clusters needs a source with a cluster label.
	Clusters   []string
	Namespaces []string
	// Start and End are the first and last step, both multiples of Step
	// since the Unix epoch.
	Start, End time.Time
	Step       time.Duration
	// CountWithoutLimit also counts the containers without a limit at End.
	CountWithoutLimit bool
	// RequestedOnly tells that only Requested is needed. A source may ignore
	// it and return everything.
	RequestedOnly bool
}

// FleetSeries holds the totals of a FleetQuery. CPU is in cores, memory in
// bytes.
type FleetSeries struct {
	// Timestamps are the steps in Unix seconds.
	Timestamps  []int64
	CPU, Memory FleetResource
	// Errors lists the series that could not be read.
	Errors []FleetSeriesError
}

// FleetResource holds the totals of one resource. The slices have one entry
// per timestamp; nil means there is no data at that step.
type FleetResource struct {
	// Requested and Limits total the pending and running pods at each step.
	// Containers without a limit add nothing to Limits.
	Requested, Limits []*float64
	// Usage is the average total usage over the step that ends at the
	// timestamp.
	Usage []*float64
	// ContainersWithoutLimit is nil unless asked for and known.
	ContainersWithoutLimit *int32
}

// Names of the fleet series, as used in FleetSeriesError.
const (
	FleetRequested              = "requested"
	FleetLimits                 = "limits"
	FleetUsage                  = "usage"
	FleetContainersWithoutLimit = "containersWithoutLimit"
)

// FleetSeriesError tells why one series of a FleetSeries is missing.
type FleetSeriesError struct {
	// Resource is ResourceTypeCPU or ResourceTypeMemory.
	Resource string
	// Series is one of the Fleet* names.
	Series string
	Err    error
}

func (e FleetSeriesError) Error() string {
	return fmt.Sprintf("%s %s: %v", e.Resource, e.Series, e.Err)
}

func (e FleetSeriesError) Unwrap() error { return e.Err }

// Validate checks the range and that every name is a valid Kubernetes name,
// so none can carry query text. Cluster values are free-form and must be
// quoted by the source.
func (q FleetQuery) Validate() error {
	switch {
	case q.Step < time.Second || q.Step%time.Second != 0:
		return fmt.Errorf("step %s must be a positive number of whole seconds", q.Step)
	case q.End.Before(q.Start):
		return fmt.Errorf("end is before start")
	case !alignedTo(q.Start, q.Step) || !alignedTo(q.End, q.Step):
		return fmt.Errorf("start and end must be multiples of the step %s", q.Step)
	case q.End.Sub(q.Start)/q.Step >= MaxFleetPoints:
		return fmt.Errorf("step %s yields more than %d points", q.Step, MaxFleetPoints)
	}
	for _, ns := range q.Namespaces {
		if len(validation.IsDNS1123Label(ns)) > 0 {
			return fmt.Errorf("invalid namespace %q", ns)
		}
	}
	for _, w := range q.Workloads {
		if err := ValidateQueryTarget(w.Namespace, w.Workload, ""); err != nil {
			return err
		}
		for _, c := range w.Containers {
			if err := ValidateQueryTarget(w.Namespace, w.Workload, c); err != nil {
				return err
			}
		}
	}
	return nil
}

// Steps returns the timestamps of the query in Unix seconds.
func (q FleetQuery) Steps() []int64 {
	step := int64(q.Step / time.Second)
	out := make([]int64, 0, (q.End.Unix()-q.Start.Unix())/step+1)
	for ts := q.Start.Unix(); ts <= q.End.Unix(); ts += step {
		out = append(out, ts)
	}
	return out
}

func alignedTo(t time.Time, step time.Duration) bool {
	return t.Nanosecond() == 0 && t.Unix()%int64(step/time.Second) == 0
}
