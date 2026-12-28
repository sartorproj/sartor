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
	"time"
)

// ShortPodLifetime is the age below which a pod that is gone counts as
// short-lived.
const ShortPodLifetime = time.Hour

// WindowSignalReader is implemented by sources that can tell how well the
// analysis window represents a workload. It is optional: check for it with a
// type assertion and report the signals as unknown when it is missing.
type WindowSignalReader interface {
	// GetWindowSignals returns the usage over longer, a period that ends now
	// and exceeds window, and what happened to the workload's pods during
	// window. A longer of zero skips the usage. When only some of it can be
	// read, both the result and an error are returned.
	GetWindowSignals(ctx context.Context, namespace string, w Workload, window, longer time.Duration) (*WindowSignals, error)
}

// WindowSignals tell how well a window represents a workload. Nil fields and
// missing containers mean unknown.
type WindowSignals struct {
	// Longer holds the usage over the longer period by container.
	Longer map[string]LongerUsage
	// LastRollout is when the version that runs now was created; only known
	// for Deployments.
	LastRollout *time.Time
	// OldestPod is when the oldest pod that exists now was created.
	OldestPod *time.Time
	// Pods is the number of pods that existed during the window, and
	// ShortLivedPods how many of them are gone and never reached
	// ShortPodLifetime.
	Pods, ShortLivedPods *int32
}

// LongerUsage is the usage of one container over the longer period.
type LongerUsage struct {
	ContainerMetrics
	// OldestSample is the time of the first usage sample in the period.
	OldestSample *time.Time
}
