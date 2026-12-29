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

import (
	"time"
)

// Duration is a length of time in hours, minutes and seconds, such as 168h or
// 1h30m. It is a string because objects stored before the CRD validated it can
// hold anything: an unreadable metav1.Duration makes decoding fail, and with
// it every list and watch that contains the object.
// +kubebuilder:validation:MaxLength=64
// +kubebuilder:validation:XValidation:rule="self.matches('^[+-]?(0|(([0-9]+[.]?[0-9]*|[.][0-9]+)(ns|us|µs|μs|ms|s|m|h))+)$') && duration(self) <= duration('2562047h')",message="must be a duration in hours, minutes and seconds, such as 168h or 1h30m; days are not supported, so write 168h instead of 7d"
type Duration string

// NewDuration returns d as a Duration.
func NewDuration(d time.Duration) *Duration {
	v := Duration(d.String())
	return &v
}

// Parse returns the length of time, or an error when it can't be read.
func (d Duration) Parse() (time.Duration, error) {
	return time.ParseDuration(string(d))
}
