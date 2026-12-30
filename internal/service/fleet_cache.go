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

package service

import (
	"context"
	"sync"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
)

const (
	// maxFleetQueries is how many parts are read from the backend at once. A
	// part runs its queries one after the other, so it is also the number of
	// parallel backend queries of the fleet endpoint.
	maxFleetQueries = 4
	// fleetPartTimeout bounds the reading of one part. It does not depend on
	// the request, so a slow part still finishes for the next request.
	fleetPartTimeout = 2 * time.Minute
	// maxFleetParts bounds the cached parts: about 30 different 720h views.
	// A part takes a few KiB.
	maxFleetParts = 2048
	// maxFleetQueue bounds the parts waiting to be read.
	maxFleetQueue = 256

	// How long a part is reused: one that can no longer change, one that
	// can, and one with failed series.
	fleetFinishedTTL = 24 * time.Hour
	fleetCurrentTTL  = 5 * time.Minute
	fleetFailedTTL   = time.Minute
)

// fleetPart is the result of one FleetQuery, or its pending reading. series,
// err and expires are set before done is closed and not changed afterwards.
type fleetPart struct {
	done    chan struct{}
	series  *metrics.FleetSeries
	err     error
	expires time.Time
	used    time.Time // guarded by fleetCache.mu
}

// ready reports whether the part was read. A part that is not even waiting
// to be read, nil, never is.
func (p *fleetPart) ready() bool {
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// fleetCache reads fleet parts in the background and keeps the results.
// Requests for a part that is being read share it.
type fleetCache struct {
	mu      sync.Mutex
	parts   map[string]*fleetPart
	queue   []func()
	running int
}

func newFleetCache() *fleetCache {
	return &fleetCache{parts: map[string]*fleetPart{}}
}

// get returns the part stored under key, reading it with read if there is
// none. finished tells that its data can no longer change. It returns nil
// when too many parts are waiting.
func (c *fleetCache) get(key string, finished bool, read func(context.Context) (*metrics.FleetSeries, error)) *fleetPart {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if p := c.parts[key]; p != nil && (!p.ready() || now.Before(p.expires)) {
		p.used = now
		return p
	}
	if len(c.queue) >= maxFleetQueue {
		return nil
	}
	delete(c.parts, key)
	c.makeRoom(now)
	p := &fleetPart{done: make(chan struct{}), used: now}
	c.parts[key] = p
	c.queue = append(c.queue, func() {
		ctx, cancel := context.WithTimeout(context.Background(), fleetPartTimeout)
		defer cancel()
		p.series, p.err = read(ctx)
		p.expires = time.Now().Add(fleetPartTTL(p, finished))
		close(p.done)
	})
	c.start()
	return p
}

// fleetPartTTL returns how long a part that was just read is reused. A
// finished day without data is not kept for long: the backend may only have
// been unable to answer.
func fleetPartTTL(p *fleetPart, finished bool) time.Duration {
	switch {
	case p.err != nil || len(p.series.Errors) > 0:
		return fleetFailedTTL
	case finished && fleetHasData(p.series):
		return fleetFinishedTTL
	default:
		return fleetCurrentTTL
	}
}

// start runs queued readings while there are free slots. c.mu must be held.
func (c *fleetCache) start() {
	for c.running < maxFleetQueries && len(c.queue) > 0 {
		run := c.queue[0]
		c.queue = c.queue[1:]
		c.running++
		go func() {
			defer func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				c.running--
				c.start()
			}()
			run()
		}()
	}
}

// makeRoom removes expired parts, and the least recently used one if the
// cache is still full. c.mu must be held.
func (c *fleetCache) makeRoom(now time.Time) {
	if len(c.parts) < maxFleetParts {
		return
	}
	oldest := ""
	for key, p := range c.parts {
		switch {
		case !p.ready():
		case !now.Before(p.expires):
			delete(c.parts, key)
		case oldest == "" || p.used.Before(c.parts[oldest].used):
			oldest = key
		}
	}
	if len(c.parts) >= maxFleetParts {
		delete(c.parts, oldest)
	}
}
