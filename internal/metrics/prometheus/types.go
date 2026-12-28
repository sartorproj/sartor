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

package prometheus

import "github.com/sartorproj/sartor/internal/metrics"

var _ metrics.Source = (*Client)(nil)

// Aliases of the backend-neutral types, so code written against this package
// keeps compiling. New code should use internal/metrics.
type (
	Workload           = metrics.Workload
	ContainerMetrics   = metrics.ContainerMetrics
	ContainerHistory   = metrics.ContainerHistory
	TimeSeriesPoint    = metrics.TimeSeriesPoint
	NullablePoint      = metrics.NullablePoint
	UsageSeries        = metrics.UsageSeries
	UsageStats         = metrics.UsageStats
	UsageSignals       = metrics.UsageSignals
	ReplicaHistory     = metrics.ReplicaHistory
	ScalingSignals     = metrics.ScalingSignals
	ResourceValues     = metrics.ResourceValues
	ContainerResources = metrics.ContainerResources
	HPAInfo            = metrics.HPAInfo
	VPAInfo            = metrics.VPAInfo
	Quota              = metrics.Quota
	LimitRangeInfo     = metrics.LimitRangeInfo
	WorkloadState      = metrics.WorkloadState
)

// Constants of internal/metrics.
const (
	KindDeployment  = metrics.KindDeployment
	KindStatefulSet = metrics.KindStatefulSet
	KindDaemonSet   = metrics.KindDaemonSet

	ResourceTypeCPU    = metrics.ResourceTypeCPU
	ResourceTypeMemory = metrics.ResourceTypeMemory

	AggregationMax = metrics.AggregationMax
	AggregationAvg = metrics.AggregationAvg
	AggregationSum = metrics.AggregationSum

	UsageRateWindow  = metrics.UsageRateWindow
	MaxHistoryPoints = metrics.MaxHistoryPoints
)

// PodNameRegex is metrics.PodNameRegex.
func PodNameRegex(w Workload) (string, error) { return metrics.PodNameRegex(w) }

// ValidateQueryTarget is metrics.ValidateQueryTarget.
func ValidateQueryTarget(namespace string, w Workload, containerName string) error {
	return metrics.ValidateQueryTarget(namespace, w, containerName)
}

// ValidateCluster is metrics.ValidateCluster.
func ValidateCluster(clusterLabel, cluster string) error {
	return metrics.ValidateCluster(clusterLabel, cluster)
}

// ValidAggregation is metrics.ValidAggregation.
func ValidAggregation(agg string) bool { return metrics.ValidAggregation(agg) }
