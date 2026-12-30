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

// GPUPrice is the price of one GPU model.
// +kubebuilder:validation:XValidation:rule="double(self.perHour) > 0.0",message="perHour must be above zero; leave the model out to use the built-in price"
type GPUPrice struct {
	// Model is the GPU model, for example a100-80gb, l4 or h100-80gb. For a
	// model Sartor doesn't know, use the name the DCGM exporter reports in
	// lower case, with hyphens and without nvidia, for example a40.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	Model string `json:"model"`

	// PerHour is the price of one GPU for one hour, without the CPU and memory
	// of its machine, as a decimal number such as "1.80".
	// +kubebuilder:validation:MaxLength=22
	// +kubebuilder:validation:Pattern=`^[0-9]{1,9}(\.[0-9]{1,12})?$`
	PerHour string `json:"perHour"`
}
