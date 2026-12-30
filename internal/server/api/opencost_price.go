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

package api

import (
	"context"
	"errors"
	"sync"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
)

// openCostPrice returns the cached OpenCost prices of the Atelier.
func (s *Service) openCostPrice(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (pricing.UnitPrice, error) {
	c, err := s.createOpenCostClient(atelier)
	if err != nil {
		return pricing.UnitPrice{}, err
	}
	return s.openCostPrices.get(ctx, atelier.Spec.OpenCost.URL, func(ctx context.Context) (pricing.UnitPrice, error) {
		return pricing.FromOpenCost(ctx, c, time.Now())
	})
}

const (
	openCostPriceTTL      = time.Hour
	openCostPriceErrorTTL = time.Minute
	// openCostFetchTimeout is longer than a request may take: OpenCost computes
	// a week of allocations on demand. openCostWait is how long a request waits
	// for it before it falls back.
	openCostFetchTimeout = time.Minute
	openCostWait         = 4 * time.Second
)

// openCostPriceCache keeps the last OpenCost price. Concurrent requests share
// one fetch, which continues after the requests that wait for it gave up.
type openCostPriceCache struct {
	mu    sync.Mutex
	entry *openCostPriceEntry
	// wait and now replace openCostWait and time.Now in tests.
	wait time.Duration
	now  func() time.Time
}

type openCostPriceEntry struct {
	key string
	// previous is the last good price of the same key, used while the fetch
	// that replaces it runs.
	previous *pricing.UnitPrice

	// done is closed once price, err and expires are set.
	done    chan struct{}
	price   pricing.UnitPrice
	err     error
	expires time.Time
}

func (e *openCostPriceEntry) finished() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

func newOpenCostPriceCache() *openCostPriceCache {
	return &openCostPriceCache{wait: openCostWait, now: time.Now}
}

func (c *openCostPriceCache) get(
	ctx context.Context, key string, fetch func(context.Context) (pricing.UnitPrice, error),
) (pricing.UnitPrice, error) {
	e := c.current(key, fetch)
	if e.previous != nil && !e.finished() {
		return *e.previous, nil
	}
	timer := time.NewTimer(c.wait)
	defer timer.Stop()
	select {
	case <-e.done:
		return e.price, e.err
	case <-timer.C:
		return pricing.UnitPrice{}, errors.New("it is still computing them; try again in a minute")
	case <-ctx.Done():
		return pricing.UnitPrice{}, ctx.Err()
	}
}

// current returns the entry of key and starts a fetch when there is none or
// when it has expired.
func (c *openCostPriceCache) current(
	key string, fetch func(context.Context) (pricing.UnitPrice, error),
) *openCostPriceEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := &openCostPriceEntry{key: key, done: make(chan struct{})}
	if last := c.entry; last != nil && last.key == key {
		if !last.finished() || c.now().Before(last.expires) {
			return last
		}
		if last.err == nil {
			e.previous = &last.price
		}
	}
	c.entry = e
	go func() {
		defer close(e.done)
		ctx, cancel := context.WithTimeout(context.Background(), openCostFetchTimeout)
		defer cancel()
		ttl := openCostPriceTTL
		if e.price, e.err = fetch(ctx); e.err != nil {
			ttl = openCostPriceErrorTTL
		}
		e.expires = c.now().Add(ttl)
	}()
	return e
}
