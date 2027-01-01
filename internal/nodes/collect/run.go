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

package collect

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/sartorproj/sartor/internal/nodes"
)

// Collector reads the cluster from time to time and keeps the last snapshot.
type Collector struct {
	reader *Reader
	log    logr.Logger
	// Interval is the time between two snapshots.
	Interval time.Duration
	// Recheck is how often permissions are looked for that are missing.
	Recheck time.Duration
	// Retry is the shortest time until the next attempt after an error.
	Retry time.Duration

	mu       sync.Mutex
	kinds    []Kind // nil until the first check
	snapshot *nodes.Snapshot

	// Only Run uses these.
	due  time.Time
	wait time.Duration
	said string
}

// NewCollector returns a Collector with the usual times.
func NewCollector(reader *Reader, log logr.Logger) *Collector {
	return &Collector{reader: reader, log: log, Interval: 10 * time.Minute, Recheck: 5 * time.Minute, Retry: 30 * time.Second}
}

// Run reads the cluster until ctx is done. It can be called again afterwards, and
// then goes on as if it had never stopped, but not twice at the same time.
func (c *Collector) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(c.due)):
		}
		// Without a pause, the next call tries again at once. It doesn't if ctx ended after
		// the snapshot was there, which can be because the server got it.
		c.due = time.Now().Add(c.once(ctx))
		if ctx.Err() != nil {
			return
		}
	}
}

// once makes a snapshot and returns when to make the next one.
func (c *Collector) once(ctx context.Context) time.Duration {
	began := time.Now()
	kinds := c.reader.Check(ctx)
	if ctx.Err() != nil {
		return 0
	}
	c.publish(c.unread(kinds), nil)
	broken := slices.ContainsFunc(kinds, func(k Kind) bool { return k.State == failed })
	if !broken && !ready(kinds) {
		c.say("", "Can't collect the nodes and pods without the permission to list them")
		rounds.WithLabelValues("forbidden").Inc()
		return c.Recheck
	}
	var snapshot *nodes.Snapshot
	var err error
	if ready(kinds) {
		snapshot, err = c.reader.Read(ctx, kinds)
	}
	if ctx.Err() != nil {
		return 0
	}
	c.publish(kinds, snapshot)
	switch {
	case err != nil:
		c.say(err.Error(), "Could not collect the nodes and pods, trying again")
	case snapshot != nil:
		c.say("", "")
		size.Set(float64(len(snapshot.Data)))
		duration.Set(time.Since(began).Seconds())
	}
	if err != nil || broken {
		rounds.WithLabelValues("failed").Inc()
		c.wait = min(max(2*c.wait, c.Retry), c.Interval)
		return c.wait
	}
	c.wait = 0
	switch {
	case snapshot == nil: // The permission is gone since the check.
		rounds.WithLabelValues("forbidden").Inc()
		return c.Recheck
	case snapshot.Partial:
		rounds.WithLabelValues("partial").Inc()
	default:
		rounds.WithLabelValues("complete").Inc()
	}
	return c.Interval
}

// say logs a message unless it was the last one.
func (c *Collector) say(reason, message string) {
	if message+reason == c.said {
		return
	}
	c.said = message + reason
	switch {
	case message == "":
	case reason == "":
		c.log.Info(message)
	default:
		c.log.Info(message, "reason", reason)
	}
}

// unread returns what is known before the kinds are read. The permission alone
// doesn't show that one that has failed can be read again.
func (c *Collector) unread(kinds []Kind) []Kind {
	out := slices.Clone(kinds)
	for i, last := range c.Kinds() {
		if out[i].State == active && (last.State == active || last.State == failed) {
			out[i] = last
		}
	}
	return out
}

func (c *Collector) publish(kinds []Kind, snapshot *nodes.Snapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.kinds = slices.Clone(kinds)
	if snapshot != nil {
		c.snapshot = snapshot
	}
}

// Kinds returns what is read and what can't be. It is empty until that is known.
func (c *Collector) Kinds() []Kind {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.kinds
}

// Snapshot returns the last snapshot, or nil.
func (c *Collector) Snapshot() *nodes.Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshot
}
