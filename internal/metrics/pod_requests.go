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

	"k8s.io/apimachinery/pkg/api/resource"
)

// PodRequestReader is implemented by sources that know the requests of running
// pods. It is optional: check for it with a type assertion.
type PodRequestReader interface {
	// GetPodRequests returns the requests of the pending and running pods of
	// the workload now.
	GetPodRequests(ctx context.Context, namespace string, w Workload) (*PodRequests, error)
}

// PodRequests are the requests of the pods of a workload. They include what is
// not in the pod template, such as injected sidecars and defaults.
type PodRequests struct {
	// Pods is 0 when there are none or the source doesn't know them.
	Pods int
	// CPU and Memory are by container, without init containers that run to
	// completion. A container without a request is missing.
	CPU, Memory map[string]PodRequest
	// Sidecars is false when no native sidecar was found, which some sources
	// don't tell apart from other init containers.
	Sidecars bool
}

// PodRequest is the request of one container.
type PodRequest struct {
	Min, Max resource.Quantity
	// Pods is how many pods have the container with a request.
	Pods int
}
