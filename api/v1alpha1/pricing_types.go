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

// PricingSource is where the default unit prices come from.
// +kubebuilder:validation:Enum=static;opencost
type PricingSource string

const (
	// PricingSourceStatic uses the built-in price table of a cloud provider.
	PricingSourceStatic PricingSource = "static"
	// PricingSourceOpenCost uses the effective prices of the OpenCost instance
	// in spec.opencost.
	PricingSourceOpenCost PricingSource = "opencost"
)

// PricingConfig defines the unit prices savings are priced with when a
// request gives none. No provider is guessed: without this section the
// savings have no cost figures.
// +kubebuilder:validation:XValidation:rule="!has(self.region) || has(self.provider)",message="region needs provider"
type PricingConfig struct {
	// Source is where the prices come from. static uses the built-in table of
	// provider and region. opencost divides the CPU and memory cost OpenCost
	// allocated over the last 7 days by the core-hours and GiB-hours; it needs
	// spec.opencost, and uses the built-in table while OpenCost has no answer.
	// +optional
	// +kubebuilder:default=static
	Source PricingSource `json:"source,omitempty"`

	// Provider is the cloud provider of the built-in prices.
	// +optional
	// +kubebuilder:validation:Enum=aws;azure;gcp
	Provider string `json:"provider,omitempty"`

	// Region is the provider's region, for example us-east-1. Defaults to
	// us-east-1 (aws), eastus (azure) or us-central1 (gcp).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Region string `json:"region,omitempty"`

	// CPUPerCoreHour is the price of one CPU core for one hour, as a decimal
	// number such as "0.03". It replaces the CPU price of the source.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]{1,9}(\.[0-9]{1,12})?$`
	CPUPerCoreHour string `json:"cpuPerCoreHour,omitempty"`

	// MemoryPerGiBHour is the price of one GiB of memory for one hour, as a
	// decimal number such as "0.004". It replaces the memory price of the
	// source.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]{1,9}(\.[0-9]{1,12})?$`
	MemoryPerGiBHour string `json:"memoryPerGiBHour,omitempty"`

	// GPUs are your own prices of GPUs, by model. They replace the built-in
	// machine prices for nodes with that model: such a node costs its GPUs
	// times perHour, plus its CPU and memory at the prices above or those of
	// the source.
	// +optional
	// +listType=map
	// +listMapKey=model
	// +kubebuilder:validation:MaxItems=64
	GPUs []GPUPrice `json:"gpus,omitempty"`
}
