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

package integration

import (
	"context"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

// The most that a LogReader returns, whatever it is asked for.
const (
	MaxLogPods  = 3
	MaxLogTime  = 30 * time.Minute
	MaxLogLines = 200
	MaxLogBytes = 64 << 10
	MaxLogLine  = 2 << 10
)

// LogReader reads the last lines of containers.
type LogReader interface {
	Logs(ctx context.Context, q LogQuery) (LogResult, error)
}

// LogQuery is always about pods that Sartor found for an alert. Nobody can choose them.
type LogQuery struct {
	Cluster, Namespace string
	Pods               []string
	Container          string
	From, To           time.Time
	// Previous asks for the container before the last restart. A reader that doesn't
	// know which that was ignores it.
	Previous bool
	MaxLines int
	MaxBytes int
}

// Validate returns an ErrRejected for what no LogReader has to answer. What a service can
// use as the name of a cluster is up to its reader.
func (q LogQuery) Validate() error {
	rejected := func(what string) error { return fmt.Errorf("%w: %s", ErrRejected, what) }
	switch {
	case len(q.Pods) == 0 || len(q.Pods) > MaxLogPods:
		return rejected(fmt.Sprintf("logs are for 1 to %d pods", MaxLogPods))
	case !q.From.Before(q.To) || q.To.Sub(q.From) > MaxLogTime:
		return rejected(fmt.Sprintf("logs are for up to %s", MaxLogTime))
	case len(validation.IsDNS1123Label(q.Namespace)) > 0:
		return rejected("the namespace is not valid")
	case q.Container != "" && len(validation.IsDNS1123Label(q.Container)) > 0:
		return rejected("the container is not valid")
	case slices.ContainsFunc(q.Pods, func(pod string) bool { return len(validation.IsDNS1123Subdomain(pod)) > 0 }):
		return rejected("the name of a pod is not valid")
	case q.Cluster == "":
		return rejected("logs need the cluster of the pods, because there can be pods with these names in others")
	}
	return nil
}

// Most returns how many lines and bytes are wanted, within the limits.
func (q LogQuery) Most() (lines, bytes int) {
	lines, bytes = MaxLogLines, MaxLogBytes
	if q.MaxLines > 0 {
		lines = min(q.MaxLines, lines)
	}
	if q.MaxBytes > 0 {
		bytes = min(q.MaxBytes, bytes)
	}
	return lines, bytes
}

// LogResult has the last lines, oldest first.
type LogResult struct {
	Lines []LogLine
	// Truncated is true when there were more in this time.
	Truncated bool
	// Redacted is how many values were removed, because they looked like credentials or
	// personal data. The reader does that before it returns anything.
	Redacted int
}

// LogLine is a line of a container.
type LogLine struct {
	Time           time.Time
	Pod, Container string
	Text           string
}
