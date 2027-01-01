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

package fleet

import (
	"context"
	"sync"

	"github.com/go-logr/logr"
)

// lanes let the work for several clusters go on at the same time. None of them waits for one whose
// agent doesn't answer.
type lanes struct {
	log     logr.Logger
	running sync.WaitGroup

	mu sync.Mutex
	// busy has what is running, and failed what didn't work the last time.
	busy   map[string]bool
	failed map[string]error
}

func newLanes(log logr.Logger) *lanes {
	return &lanes{log: log, busy: map[string]bool{}, failed: map[string]error{}}
}

// begin runs fn, which does what for a cluster, unless it is still running. Only the first failure
// in a row is logged.
func (l *lanes) begin(ctx context.Context, what, cluster string, fn func(context.Context) error) {
	key := what + " " + cluster
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busy[key] {
		return
	}
	l.busy[key] = true
	l.running.Go(func() {
		err := fn(ctx)
		l.mu.Lock()
		defer l.mu.Unlock()
		if err != nil && ctx.Err() == nil && l.failed[key] == nil {
			l.log.Error(err, "Could not "+what+", trying again", "cluster", cluster)
		}
		delete(l.busy, key)
		delete(l.failed, key)
		if err != nil {
			l.failed[key] = err
		}
	})
}
