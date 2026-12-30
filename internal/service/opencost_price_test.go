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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/pricing"
)

func TestAddDefaultPrices_UnreadableAtelier(t *testing.T) {
	var p SavingsPricing
	newTestService(failingListClient()).AddDefaultPrices(context.Background(), &p)
	assert.False(t, p.Priced())
	assert.Contains(t, p.Note, "the Atelier cannot be read: list failed")
}

func TestOpenCostPriceCache(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	c := newOpenCostPriceCache()
	c.now = func() time.Time { return now }
	fetches := 0
	fetch := func(price float64, err error) func(context.Context) (pricing.UnitPrice, error) {
		return func(context.Context) (pricing.UnitPrice, error) {
			fetches++
			return pricing.UnitPrice{CPUPerCoreHour: price}, err
		}
	}
	get := func(key string, f func(context.Context) (pricing.UnitPrice, error)) (float64, error) {
		p, err := c.get(context.Background(), key, f)
		return p.CPUPerCoreHour, err
	}

	_, err := get("a", fetch(0, errors.New("down")))
	require.EqualError(t, err, "down")
	_, err = get("a", fetch(1, nil))
	require.EqualError(t, err, "down", "a failure is kept for a minute")

	now = now.Add(openCostPriceErrorTTL)
	for range 3 {
		v, err := get("a", fetch(1, nil))
		require.NoError(t, err)
		assert.Equal(t, 1.0, v)
	}
	assert.Equal(t, 2, fetches)

	v, err := get("b", fetch(2, nil))
	require.NoError(t, err)
	assert.Equal(t, 2.0, v, "another OpenCost URL has its own price")

	// While an expired price is refreshed, requests use it instead of waiting.
	now = now.Add(openCostPriceTTL)
	release := make(chan struct{})
	slow := func(context.Context) (pricing.UnitPrice, error) {
		<-release
		return pricing.UnitPrice{CPUPerCoreHour: 3}, nil
	}
	for range 2 {
		v, err = get("b", slow)
		require.NoError(t, err)
		assert.Equal(t, 2.0, v)
	}
	close(release)
	<-c.entry.done
	v, err = get("b", slow)
	require.NoError(t, err)
	assert.Equal(t, 3.0, v)
}

func TestOpenCostPriceCache_SlowFetchOutlivesTheRequest(t *testing.T) {
	c := newOpenCostPriceCache()
	c.wait = time.Millisecond
	release := make(chan struct{})
	fetch := func(ctx context.Context) (pricing.UnitPrice, error) {
		<-release
		return pricing.UnitPrice{CPUPerCoreHour: 1}, ctx.Err()
	}
	_, err := c.get(context.Background(), "a", fetch)
	require.ErrorContains(t, err, "still computing")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.get(ctx, "a", fetch)
	require.Error(t, err)

	close(release)
	<-c.entry.done
	p, err := c.get(context.Background(), "a", fetch)
	require.NoError(t, err)
	assert.Equal(t, 1.0, p.CPUPerCoreHour)
}
