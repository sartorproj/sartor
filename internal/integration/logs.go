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
	"time"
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
