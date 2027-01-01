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

package alertlogs

import (
	"context"
	"sync"
	"time"
)

const (
	// liveKept is how long the logs of an alert that aren't stored are in memory, and
	// failureKept how long it is when there are none.
	liveKept    = 30 * time.Second
	failureKept = 5 * time.Second
	// livePerCluster is how many alerts of a cluster are read at once for those who wait.
	livePerCluster = 2
)

// lives has the logs that somebody asked for a moment ago. Without it, a few people who
// reload a page would use up what an agent allows for its cluster.
type lives struct {
	mu     sync.Mutex
	alerts map[liveKey]*live
	// clusters has a place for each read at once.
	clusters map[string]chan struct{}
}

// liveKey is another one when the alert fires again, or is about another workload.
type liveKey struct {
	id         string
	generation int
	place      place
}

// live is what was read, once done is closed.
type live struct {
	done chan struct{}
	logs Logs
	err  error
}

// live reads the logs of an alert now, or returns what was read a moment ago. Who may read
// them was checked before.
func (s *Store) live(ctx context.Context, a Alert) (Logs, error) {
	key := liveKey{a.ID, a.generation, a.place()}
	s.lives.mu.Lock()
	l := s.lives.alerts[key]
	if l == nil {
		l = &live{done: make(chan struct{})}
		if s.lives.alerts == nil {
			s.lives.alerts, s.lives.clusters = map[liveKey]*live{}, map[string]chan struct{}{}
		}
		if s.lives.clusters[a.Cluster] == nil {
			s.lives.clusters[a.Cluster] = make(chan struct{}, livePerCluster)
		}
		s.lives.alerts[key] = l
		// Others wait for it too, so it goes on when the first one leaves.
		go s.readLive(context.WithoutCancel(ctx), a, key, l, s.lives.clusters[a.Cluster])
	}
	s.lives.mu.Unlock()
	select {
	case <-l.done:
		return l.logs, l.err
	case <-ctx.Done():
		return Logs{}, ctx.Err()
	}
}

func (s *Store) readLive(ctx context.Context, a Alert, key liveKey, l *live, places chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, liveTime)
	defer cancel()
	kept := failureKept
	defer func() {
		close(l.done)
		time.AfterFunc(kept, func() {
			s.lives.mu.Lock()
			defer s.lives.mu.Unlock()
			delete(s.lives.alerts, key)
		})
	}()
	select {
	case places <- struct{}{}:
		defer func() { <-places }()
	case <-ctx.Done():
		l.logs = Logs{Status: Unavailable, Message: "The logs of other alerts in this cluster are being read. Try again in a moment"}
		return
	}
	r, err := s.read(ctx, a, nil, outside{}, false)
	if err != nil {
		l.err = err
		return
	}
	if len(r.items) > 0 {
		kept = liveKept
	}
	o := r.outcome()
	l.logs = Logs{Status: o.Status, Message: o.Message, Items: r.items}
}
