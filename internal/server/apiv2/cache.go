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

package apiv2

import (
	"context"
	"slices"
	"sync"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

const (
	// maxListAge is how long requests share a list of the Tailorings. Reading and
	// decoding thousands of them takes much longer than answering a request.
	maxListAge = 5 * time.Second
	// listTimeout bounds the reading. It doesn't depend on a request, because
	// others can wait for the same list.
	listTimeout = 30 * time.Second
)

// tailoringCache keeps the last list of the Tailorings.
type tailoringCache struct {
	mu   sync.Mutex
	last *tailoringList
}

// tailoringList is a list that is read or being read. items and err are set
// before done is closed.
type tailoringList struct {
	started time.Time
	done    chan struct{}
	items   []autoscalingv1alpha1.Tailoring
	err     error
}

// get returns a list that is not older than maxAge, reading it if necessary.
// Requests at the same time wait for the same reading unless maxAge is 0.
func (c *tailoringCache) get(
	ctx context.Context, maxAge time.Duration, read func(context.Context) ([]autoscalingv1alpha1.Tailoring, error),
) ([]autoscalingv1alpha1.Tailoring, error) {
	list := c.current(ctx, maxAge, read)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-list.done:
	}
	if list.err != nil {
		return nil, list.err
	}
	return slices.Clone(list.items), nil
}

func (c *tailoringCache) current(
	ctx context.Context, maxAge time.Duration, read func(context.Context) ([]autoscalingv1alpha1.Tailoring, error),
) *tailoringList {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last != nil && c.last.usable(maxAge) {
		return c.last
	}
	list := &tailoringList{started: time.Now(), done: make(chan struct{})}
	c.last = list
	go func() {
		defer close(list.done)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listTimeout)
		defer cancel()
		list.items, list.err = read(ctx)
	}()
	return list
}

func (l *tailoringList) usable(maxAge time.Duration) bool {
	select {
	case <-l.done:
		return l.err == nil && time.Since(l.started) < maxAge
	default:
		// It may take longer than maxAge.
		return maxAge > 0
	}
}
