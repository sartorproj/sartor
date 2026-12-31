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

package v1alpha1

import "k8s.io/apimachinery/pkg/api/resource"

// UtilizationTargetMode says what happens to a Utilization target.
// +kubebuilder:validation:Enum=keep;convert
type UtilizationTargetMode string

const (
	// UtilizationTargetsKeep keeps the percentage and sizes the requests for it.
	UtilizationTargetsKeep UtilizationTargetMode = "keep"
	// UtilizationTargetsConvert replaces the percentage with the amount it
	// stands for, so that a lower request doesn't change when the workload scales.
	UtilizationTargetsConvert UtilizationTargetMode = "convert"
)

// CPURequestFloor says how low the cpu request of a workload that scales on a
// fixed amount of cpu can go.
// +kubebuilder:validation:Enum=scalingPoint;usage
type CPURequestFloor string

const (
	// CPURequestFloorScalingPoint keeps the cpu request at or above the usage
	// at which the autoscaler adds pods, but never raises it above the current one.
	CPURequestFloorScalingPoint CPURequestFloor = "scalingPoint"
	// CPURequestFloorUsage sizes the cpu request from the usage only.
	CPURequestFloorUsage CPURequestFloor = "usage"
)

// ForecastMode says what happens with a forecast of the cpu load.
// +kubebuilder:validation:Enum=off;show;write
type ForecastMode string

const (
	// ForecastOff makes no forecast.
	ForecastOff ForecastMode = "off"
	// ForecastShow makes a forecast and tests it, but nothing scales on it.
	ForecastShow ForecastMode = "show"
	// ForecastWrite also lets KEDA scale on it, with a trigger that a pull request adds.
	ForecastWrite ForecastMode = "write"
)

// AutoscalingPolicy controls how autoscaled workloads are sized.
type AutoscalingPolicy struct {
	// UtilizationTargets is keep (the default) to keep the Utilization targets
	// of the HorizontalPodAutoscaler or ScaledObject, or convert to replace
	// them with the amount they stand for, so that a lower request doesn't make
	// the workload scale earlier. The cpu request then doesn't go below that
	// amount, so convert can also recommend more than keep, mostly for nearly
	// idle workloads. The change is made in Git, in the same commit as the
	// requests. When the file with the target isn't known or can't be changed,
	// the requests are sized as with keep, and status.scaling.conversion says
	// why.
	// +optional
	UtilizationTargets UtilizationTargetMode `json:"utilizationTargets,omitempty"`

	// CPURequestFloor is scalingPoint (the default) to keep the cpu request at
	// or above a fixed cpu target, but not above the current request, or usage
	// to size it from the usage only. For targets that Sartor didn't convert,
	// scalingPoint only applies when it is set here, or when utilizationTargets
	// is convert.
	// +optional
	CPURequestFloor CPURequestFloor `json:"cpuRequestFloor,omitempty"`

	// Forecast is off (the default), show to forecast the cpu load of a
	// workload that KEDA scales, and to test on past load whether pods would
	// have been ready earlier, or write to also let KEDA scale on it. Once the
	// tests pass, a pull request adds a trigger to the ScaledObject. It can only
	// add pods. Only the server makes forecasts, for clusters with an agent.
	// +optional
	Forecast ForecastMode `json:"forecast,omitempty"`
}

// TargetConversionState is what is known about converting a target.
// +kubebuilder:validation:Enum=converted;convertible;notConvertible;waiting;fixed
type TargetConversionState string

const (
	// TargetConverted means that the recommendation includes the conversion.
	TargetConverted TargetConversionState = "converted"
	// TargetConvertible means that converting would allow a lower request than
	// the current one. It can still be higher than the recommendation.
	TargetConvertible TargetConversionState = "convertible"
	// TargetNotConvertible means that the target stays, see the reason.
	TargetNotConvertible TargetConversionState = "notConvertible"
	// TargetWaiting means that it can't be told now, see the reason.
	TargetWaiting TargetConversionState = "waiting"
	// TargetFixed means that the target is a fixed value already.
	TargetFixed TargetConversionState = "fixed"
)

// TargetConversion is what converting Utilization targets to fixed values allows.
type TargetConversion struct {
	// UtilizationTargets is the setting that applies.
	UtilizationTargets UtilizationTargetMode `json:"utilizationTargets"`

	// CPURequestFloor is the setting that applies to converted targets.
	CPURequestFloor CPURequestFloor `json:"cpuRequestFloor"`

	// Message says why nothing is converted although utilizationTargets is
	// convert, such as when write-back to Git is turned off.
	// +optional
	Message string `json:"message,omitempty"`

	// Targets are the cpu and memory targets of the autoscaler.
	// +listType=atomic
	Targets []ConversionTarget `json:"targets"`

	// Containers are the values the containers would get for the resources
	// with convertible targets. They can be higher than the recommendation.
	// +listType=atomic
	// +optional
	Containers []ConversionContainer `json:"containers,omitempty"`
}

// ConversionTarget is a cpu or memory target of a horizontal autoscaler.
type ConversionTarget struct {
	// Kind is the kind of the object to change: a HorizontalPodAutoscaler, or
	// the ScaledObject that one was generated from.
	Kind AutoscalerKind `json:"kind"`

	// Name is the name of that object.
	Name string `json:"name"`

	// Resource is cpu or memory.
	Resource string `json:"resource"`

	// Container is set when the target is for one container and not for the pod.
	// +optional
	Container string `json:"container,omitempty"`

	// Before is the target now.
	Before TargetValue `json:"before"`

	// After is the fixed value that stands for the same usage.
	// +optional
	After *TargetValue `json:"after,omitempty"`

	// RequestBase is the request that the percentage refers to: that of a
	// running pod, or of the container.
	// +optional
	RequestBase *resource.Quantity `json:"requestBase,omitempty"`

	// State tells whether the target can be converted.
	State TargetConversionState `json:"state"`

	// Reason is why it is not or not yet convertible, in CamelCase.
	// +optional
	Reason string `json:"reason,omitempty"`

	// Message explains the reason.
	// +optional
	Message string `json:"message,omitempty"`

	// ConfirmedRange is what the numbers that the autoscaler reported in the
	// last analyses allow the request base to be.
	// +optional
	ConfirmedRange *QuantityRange `json:"confirmedRange,omitempty"`
}

// TargetValue is the value of a target. One of the fields is set.
type TargetValue struct {
	// AverageUtilization is in percent of the requests.
	// +optional
	AverageUtilization *int32 `json:"averageUtilization,omitempty"`

	// AverageValue is the usage per pod.
	// +optional
	AverageValue *resource.Quantity `json:"averageValue,omitempty"`
}

// QuantityRange is a range of quantities.
type QuantityRange struct {
	Min resource.Quantity `json:"min"`
	Max resource.Quantity `json:"max"`
}

// ConversionContainer has the values of a container after a conversion.
type ConversionContainer struct {
	Name string `json:"name"`

	// Recommended has the values of the resources with convertible targets.
	Recommended ResourceRequirements `json:"recommended"`
}
