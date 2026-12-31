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
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"text/template"
)

// Presets are the built-in query sets.
const (
	PresetOTel            = "otel"
	PresetPrometheusNames = "prometheus-names"
	PresetSigNoz          = "signoz"
)

// presetDirs are the directories under queries each preset is made of besides
// common: the tables the queries read and the names of the metrics.
var presetDirs = map[string][]string{
	PresetOTel:            {"exporter", "otel"},
	PresetPrometheusNames: {"exporter", "prometheus-names"},
	PresetSigNoz:          {"signoz", "otel"},
}

// Queries by name. Each is a file in one of the preset's directories.
const (
	// The samples of one workload and its usage on a grid of steps.
	queryUsageSamples = "usageSamples"
	queryPodUsage     = "podUsage"
	// The same for the queries over many workloads.
	queryFleetUsageSamples   = "fleetUsageSamples"
	queryFleetRequestSamples = "fleetRequestSamples"
	// The samples of the safety signals of one workload.
	queryThrottlingSamples = "throttlingSamples"
	queryRestartSamples    = "restartSamples"
	// The creation times of one workload's pods.
	queryPodSamples = "podSamples"
	// Why containers of one workload that run to completion ended.
	queryTerminationSamples = "terminationSamples"

	queryContainerUsage = "containerUsage"
	queryPeakPodMemory  = "peakPodMemory"
	queryUsageHistory   = "usageHistory"
	queryUsageSeries    = "usageSeries"
	queryCPULoad        = "cpuLoad"
	querySampledSteps   = "sampledSteps"
	queryReplicas       = "replicas"
	queryScalingSignals = "scalingSignals"
	queryReplicaHistory = "replicaHistory"
	queryPodCounts      = "podCounts"
	queryThrottling     = "throttling"
	queryRestarts       = "restarts"
	queryPodHistory     = "podHistory"
	queryWorkloadState  = "workloadState"
	queryNodeMemory     = "nodeMemory"
	queryFleetUsage     = "fleetUsage"
	queryFleetRequests  = "fleetRequests"

	// The runs of a workload: its Jobs and pods with their usage.
	queryRunJobs     = "runJobs"
	queryRunPods     = "runPods"
	queryRunUsage    = "runUsage"
	queryRunOOMKills = "runOOMKills"
	// usageSeries for pods that end.
	queryRunUsageSeries = "runUsageSeries"

	// The GPUs of a cluster. They read the names of the DCGM exporter and
	// kube-state-metrics with every preset.
	queryGPUSamples        = "gpuSamples"
	queryGPUActivity       = "gpuActivity"
	queryGPUClusters       = "gpuClusters"
	queryGPUUnlabelled     = "gpuUnlabelled"
	queryGPURequests       = "gpuRequests"
	queryGPUDevices        = "gpuDevices"
	queryGPUUsage          = "gpuUsage"
	queryGPUPods           = "gpuPods"
	queryGPUNodes          = "gpuNodes"
	queryGPUNodePods       = "gpuNodePods"
	queryGPURoom           = "gpuRoom"
	queryGPUOwners         = "gpuOwners"
	queryGPUStates         = "gpuStates"
	queryGPURunning        = "gpuRunning"
	queryGPUInitContainers = "gpuInitContainers"
)

// includedQueries are only used inside other queries.
var includedQueries = []string{
	queryUsageSamples, queryPodUsage, queryFleetUsageSamples, queryFleetRequestSamples, queryThrottlingSamples, queryRestartSamples,
	queryPodSamples, queryTerminationSamples, queryGPUSamples, queryGPUActivity,
}

const (
	columnCluster   = "cluster"
	columnPod       = "pod"
	columnContainer = "container"
	columnCPU       = "cpu"
	columnMem       = "mem"
	columnValue     = "value"
	columnLabels    = "labels"
	columnPods      = "pods"

	columnOldestSample = "oldest_sample"
)

// resultColumns are the columns of the queries that are run. An override must
// return them; additional columns are ignored.
var resultColumns = map[string][]string{
	queryContainerUsage: {columnContainer, "cpu_p95", "cpu_p99", "mem_p95", "mem_p99", columnOldestSample},
	queryPeakPodMemory:  {columnContainer, columnValue},
	queryUsageHistory:   {columnContainer, "ts", columnCPU, columnMem},
	queryUsageSeries:    {"ts", columnValue, columnPods},
	queryCPULoad:        {"ts", columnCPU},
	querySampledSteps:   {"ts"},
	queryReplicas:       {columnValue},
	queryScalingSignals: {columnContainer, "cpu_p50", "cpu_max", "cpu_total_p50", "mem_p50", "mem_max", "mem_total_p50"},
	queryReplicaHistory: {"min_replicas", "median_replicas", "max_replicas"},
	queryPodCounts:      {"min_replicas", "median_replicas", "max_replicas"},
	queryThrottling:     {columnContainer, "throttled_percent", "coverage", "cpu_limit", columnOldestSample, "requested"},
	queryRestarts:       {columnContainer, "restarts", "oom_kills", "oom_events", "last_oom", "oom_memory", "terminations"},
	queryPodHistory:     {"last_rollout", "oldest_pod", columnPods, "short_lived_pods"},
	queryWorkloadState:  {"metric", columnLabels, columnValue},
	queryNodeMemory:     {columnValue},
	queryFleetUsage:     {"ts", columnCluster, columnCPU, columnMem},
	queryRunJobs:        {"job", "created", "state"},
	queryRunPods:        {columnPod, "owner_kind", "owner", "created"},
	queryRunUsage:       {columnPod, columnContainer, "first_sample", "last_sample", "samples", columnCPU, columnMem},
	queryRunUsageSeries: {"ts", columnValue, columnPods, "resumed"},
	queryRunOOMKills:    {columnContainer, "oom_kills", "last_oom", "oom_memory", "known"},
	queryFleetRequests: {
		"ts", columnCluster, "cpu_request", "mem_request", "cpu_limit", "mem_limit", "cpu_unlimited", "mem_unlimited",
	},
	queryGPUClusters:       {columnLabels, columnValue},
	queryGPUUnlabelled:     {columnLabels, columnValue},
	queryGPURequests:       {columnLabels, columnValue},
	queryGPUDevices:        {columnLabels, columnValue},
	queryGPUUsage:          {columnLabels, columnValue},
	queryGPUPods:           {columnLabels, columnValue},
	queryGPUNodes:          {columnLabels, columnValue},
	queryGPUNodePods:       {columnLabels, columnValue},
	queryGPURoom:           {columnLabels, columnValue},
	queryGPUOwners:         {columnLabels, columnValue},
	queryGPUStates:         {columnLabels, columnValue},
	queryGPURunning:        {columnLabels, columnValue},
	queryGPUInitContainers: {columnLabels, columnValue},
}

//go:embed queries
var queryFiles embed.FS

var identifierRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// identifiers are the only values rendered into a query. Everything else is
// bound as a ClickHouse query parameter.
type identifiers struct {
	Database        string
	GaugeTable      string
	SumTable        string
	SamplesTable    string
	TimeSeriesTable string
}

func (i identifiers) validate() error {
	for _, id := range []struct{ field, value string }{
		{"database", i.Database},
		{"tables.gauge", i.GaugeTable},
		{"tables.sum", i.SumTable},
		{"tables.samples", i.SamplesTable},
		{"tables.timeSeries", i.TimeSeriesTable},
	} {
		if !identifierRE.MatchString(id.value) {
			return fmt.Errorf("invalid ClickHouse %s %q: must be letters, digits and underscores, not starting with a digit", id.field, id.value)
		}
	}
	return nil
}

// renderQueries returns the queries of the preset by name, with overrides
// replacing built-in ones, also where another query includes them.
func renderQueries(preset string, ids identifiers, overrides map[string]string) (map[string]string, error) {
	if err := ids.validate(); err != nil {
		return nil, err
	}
	dirs, ok := presetDirs[preset]
	if !ok {
		return nil, fmt.Errorf("unknown ClickHouse preset %q", preset)
	}
	set := template.New("queries")
	render := func(name string, data any) (string, error) {
		var sb strings.Builder
		if err := set.ExecuteTemplate(&sb, name, data); err != nil {
			return "", unwrapExec(err)
		}
		return strings.TrimSpace(sb.String()), nil
	}
	set.Funcs(template.FuncMap{
		// points includes the query of that name with the given templates as
		// the list of metrics and the filter.
		"points": func(metrics, filter string) (string, error) {
			data := struct {
				identifiers
				Metrics, Filter string
			}{identifiers: ids}
			var err error
			if data.Metrics, err = render(metrics, ids); err != nil {
				return "", err
			}
			if data.Filter, err = render(filter, ids); err != nil {
				return "", err
			}
			return render("points", data)
		},
	})
	for _, dir := range append([]string{"common"}, dirs...) {
		files, err := fs.Glob(queryFiles, path.Join("queries", dir, "*.sql"))
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			text, err := queryFiles.ReadFile(file)
			if err != nil {
				return nil, err
			}
			if _, err := set.New(strings.TrimSuffix(path.Base(file), ".sql")).Parse(string(text)); err != nil {
				return nil, fmt.Errorf("built-in ClickHouse query %s: %w", file, err)
			}
		}
	}

	for _, name := range slices.Sorted(maps.Keys(overrides)) {
		if !overridable(name) {
			return nil, fmt.Errorf("unknown ClickHouse query %q: must be one of %s", name, strings.Join(overridableQueries(), ", "))
		}
		text := strings.TrimRight(overrides[name], "; \t\r\n")
		if text == "" {
			return nil, fmt.Errorf("ClickHouse query %q is empty", name)
		}
		if _, err := set.New(name).Parse(text); err != nil {
			return nil, fmt.Errorf("invalid ClickHouse query %q: %w", name, err)
		}
	}

	queries := make(map[string]string, len(resultColumns))
	for name := range resultColumns {
		query, err := render(name, ids)
		if err != nil {
			return nil, fmt.Errorf("invalid ClickHouse query %q: %w", name, err)
		}
		queries[name] = query
	}
	return queries, nil
}

// unwrapExec drops the template engine's location prefix, which repeats the
// query name.
func unwrapExec(err error) error {
	var execErr template.ExecError
	if errors.As(err, &execErr) {
		return execErr.Err
	}
	return err
}

func overridable(name string) bool {
	return slices.Contains(includedQueries, name) || resultColumns[name] != nil
}

func overridableQueries() []string {
	return slices.Sorted(slices.Values(append(slices.Collect(maps.Keys(resultColumns)), includedQueries...)))
}
