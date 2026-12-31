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

package clickhouse

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

var _ metrics.FleetReader = (*Client)(nil)

// workloadsTable is sent with the fleet queries and holds the selected
// workloads.
const workloadsTable = "workloads"

var workloadsColumns = []string{columnCluster, "namespace", "kind", "name", "container"}

type fleetUsageRow struct {
	TS  number `json:"ts"`
	CPU number `json:"cpu"`
	Mem number `json:"mem"`
}

type fleetRequestsRow struct {
	TS           number `json:"ts"`
	CPURequest   number `json:"cpu_request"`
	MemRequest   number `json:"mem_request"`
	CPULimit     number `json:"cpu_limit"`
	MemLimit     number `json:"mem_limit"`
	CPUUnlimited number `json:"cpu_unlimited"`
	MemUnlimited number `json:"mem_unlimited"`
}

// GetFleetSeries implements metrics.FleetReader with the same totals as the
// Prometheus client. It runs two queries, one after the other; each reads both
// resources, so when one fails, its series are missing for both. With
// RequestedOnly it skips the one for the usage.
func (c *Client) GetFleetSeries(ctx context.Context, q metrics.FleetQuery) (*metrics.FleetSeries, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	p, workloads, err := c.fleetParams(q)
	if err != nil {
		return nil, err
	}

	usage := newFleetTotals(q)
	requests := newFleetTotals(q)
	var usageErr, requestsErr error
	if q.Workloads == nil || len(workloads.rows) > 0 {
		if !q.RequestedOnly {
			p.setInt("lookback", int64(max(q.Step, lookback)/time.Second))
			var rows []fleetUsageRow
			rows, usageErr = run[fleetUsageRow](ctx, c, queryFleetUsage, p, workloads)
			for _, r := range rows {
				usage.add(r.TS, r.CPU, r.Mem)
			}
		}
		p.setInt("lookback", int64(lookback/time.Second))
		var requestRows []fleetRequestsRow
		requestRows, requestsErr = run[fleetRequestsRow](ctx, c, queryFleetRequests, p, workloads)
		for _, r := range requestRows {
			requests.add(r.TS, r.CPURequest, r.MemRequest, r.CPULimit, r.MemLimit, r.CPUUnlimited, r.MemUnlimited)
		}
	}

	out := &metrics.FleetSeries{Timestamps: q.Steps()}
	out.CPU.Requested, out.Memory.Requested = requests.column(0), requests.column(1)
	if !q.RequestedOnly {
		out.CPU.Usage, out.Memory.Usage = usage.column(0), usage.column(1)
		out.CPU.Limits, out.Memory.Limits = requests.column(2), requests.column(3)
	}
	if q.CountWithoutLimit && !q.RequestedOnly {
		out.CPU.ContainersWithoutLimit = lastCount(requests.column(4))
		out.Memory.ContainersWithoutLimit = lastCount(requests.column(5))
	}
	for _, resource := range []string{metrics.ResourceTypeCPU, metrics.ResourceTypeMemory} {
		fail := func(series string, err error) {
			if err != nil {
				out.Errors = append(out.Errors, metrics.FleetSeriesError{Resource: resource, Series: series, Err: err})
			}
		}
		fail(metrics.FleetRequested, requestsErr)
		if q.RequestedOnly {
			continue
		}
		fail(metrics.FleetLimits, requestsErr)
		fail(metrics.FleetUsage, usageErr)
		if q.CountWithoutLimit {
			fail(metrics.FleetContainersWithoutLimit, requestsErr)
		}
	}
	return out, nil
}

// fleetParams returns the parameters of the fleet queries, all but the
// lookback, and the table of the selected workloads.
func (c *Client) fleetParams(q metrics.FleetQuery) (params, externalTable, error) {
	table := externalTable{name: workloadsTable, columns: workloadsColumns}
	if c.config.ClusterAttribute == "" && len(q.Clusters) > 0 {
		return nil, table, errors.New("clusters are given but the Atelier sets no metricsSource.clickhouse.clusterAttribute")
	}
	clusters, namespaces := q.Clusters, q.Namespaces
	if q.Workloads != nil {
		// Only the clusters and namespaces of the workloads need to be read.
		clusters, namespaces = nil, nil
	}
	for _, w := range q.Workloads {
		if err := metrics.ValidateClusterAttribute(c.config.ClusterAttribute, w.Cluster); err != nil {
			return nil, table, err
		}
		if _, err := metrics.PodNameRegex(w.Workload); err != nil {
			return nil, table, err
		}
		if len(q.Clusters) > 0 && !slices.Contains(q.Clusters, w.Cluster) ||
			len(q.Namespaces) > 0 && !slices.Contains(q.Namespaces, w.Namespace) {
			continue
		}
		if c.config.ClusterAttribute != "" {
			clusters = append(clusters, w.Cluster)
		}
		namespaces = append(namespaces, w.Namespace)
		containers := w.Containers
		if len(containers) == 0 {
			containers = []string{""}
		}
		for _, container := range containers {
			for _, name := range w.Names() {
				table.rows = append(table.rows, []string{w.Cluster, w.Namespace, fleetKind(w.Workload), name, container})
			}
		}
	}

	p := params{}
	p.setGrid(grid{start: q.Start.Unix(), end: q.End.Unix(), step: q.Step})
	p.setString("clusterAttribute", c.config.ClusterAttribute)
	p.setStrings("clusters", sortedSet(clusters))
	p.setStrings("namespaces", sortedSet(namespaces))
	p.setBool("allWorkloads", q.Workloads == nil)
	return p, table, nil
}

// fleetKind returns the kind that the fleet queries know a workload by.
func fleetKind(w metrics.Workload) string {
	switch {
	case w.Pods == "", w.Kind == "Job", w.Kind == "CronJob":
		return w.Kind
	case w.Pods == metrics.PodsByItself:
		return "by itself"
	}
	return "by " + string(w.Pods)
}

func sortedSet(values []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(values)))
}

// fleetTotals adds up the rows of the clusters by step.
type fleetTotals struct {
	index map[int64]int
	rows  [][]number
}

func newFleetTotals(q metrics.FleetQuery) fleetTotals {
	steps := q.Steps()
	t := fleetTotals{index: make(map[int64]int, len(steps)), rows: make([][]number, len(steps))}
	for i, ts := range steps {
		t.index[ts] = i
	}
	return t
}

func (t fleetTotals) add(ts number, values ...number) {
	i, ok := t.index[int64(ts.value)]
	if !ok || !ts.valid {
		return
	}
	if t.rows[i] == nil {
		t.rows[i] = make([]number, len(values))
	}
	for column, v := range values {
		if v.valid {
			sum := &t.rows[i][column]
			sum.value, sum.valid = sum.value+v.value, true
		}
	}
}

func (t fleetTotals) column(column int) []*float64 {
	out := make([]*float64, len(t.rows))
	for i, row := range t.rows {
		if row != nil && row[column].valid {
			out[i] = &row[column].value
		}
	}
	return out
}

func lastCount(values []*float64) *int32 {
	last := values[len(values)-1]
	if last == nil {
		return nil
	}
	n := int32(min(*last, math.MaxInt32))
	return &n
}
