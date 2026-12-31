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
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/store"
)

func TestTailoringCache(t *testing.T) {
	var reads atomic.Int32
	proceed := make(chan struct{})
	read := func(ctx context.Context) ([]autoscalingv1alpha1.Tailoring, error) {
		assert.NoError(t, ctx.Err())
		n := reads.Add(1)
		<-proceed
		if n == 1 {
			return nil, errors.New("away")
		}
		return []autoscalingv1alpha1.Tailoring{*tailoring("", "apps", fmt.Sprint(n))}, nil
	}
	var c tailoringCache

	// The first one gives up, which must not fail the others.
	gone, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() {
		_, err := c.get(gone, time.Hour, read)
		assert.ErrorIs(t, err, context.Canceled)
	})
	require.Eventually(t, func() bool { return reads.Load() == 1 }, 5*time.Second, time.Millisecond)
	cancel()
	wg.Wait()
	for range 5 {
		wg.Go(func() {
			_, err := c.get(t.Context(), time.Hour, read)
			assert.EqualError(t, err, "away")
		})
	}
	time.Sleep(20 * time.Millisecond) // until they wait
	close(proceed)
	wg.Wait()
	assert.EqualValues(t, 1, reads.Load())

	first, err := c.get(t.Context(), time.Hour, read)
	require.NoError(t, err, "a failure is not kept")
	first[0].Name = "changed"
	second, err := c.get(t.Context(), time.Hour, read)
	require.NoError(t, err)
	assert.Equal(t, "2", second[0].Name)
	assert.EqualValues(t, 2, reads.Load())
	_, err = c.get(t.Context(), 0, read)
	require.NoError(t, err)
	assert.EqualValues(t, 3, reads.Load(), "it was too old")
}

// countingStore counts how often all Tailorings are read.
type countingStore struct {
	store.Store
	lists atomic.Int32
}

func (s *countingStore) Tailorings(ctx context.Context, f store.Filter) ([]autoscalingv1alpha1.Tailoring, error) {
	s.lists.Add(1)
	return s.Store.Tailorings(ctx, f)
}

// TestRequestsShareTheList has requests of all kinds at the same time, which
// must not change what they share.
func TestRequestsShareTheList(t *testing.T) {
	moved := full()
	other := moved.TargetIdentity()
	other.Name = "before"
	moved.Status.Changes[2].Target = &other
	c := newTester(t, Options{}, moved, atelier(prometheus(t)), balanced(), analyzed("east", "shop", "cart", "2"))
	counting := &countingStore{Store: c.service.Store}
	c.service.Store = counting
	paths := []string{
		"/workloads", "/workloads?namespace=apps&sort=cpu", webPath, webPath + "/recommendation", webPath + "/history", "/changes?name=web",
		"/changes", "/clusters", "/analytics/savings?namespace=apps", "/analytics/verified-savings?cluster=home", "/analytics/top-gains", "/fit-profiles", "/discovery/workloads",
	}
	want := map[string]string{}
	for _, path := range paths {
		want[path] = c.send(http.MethodGet, path).Body.String()
	}
	c.handler.listAge, c.handler.lists.last = time.Hour, nil
	counting.lists.Store(0)
	var wg sync.WaitGroup
	for range 4 {
		for _, path := range paths {
			wg.Go(func() {
				rec := c.send(http.MethodGet, path)
				assert.Equal(t, http.StatusOK, rec.Code, path)
				assert.Equal(t, want[path], rec.Body.String(), path)
			})
		}
	}
	wg.Wait()
	assert.EqualValues(t, 1, counting.lists.Load())
}

func TestFitProfileNamespace(t *testing.T) {
	shared := tailoring("", "shop", "cart")
	shared.Spec.FitProfileRef.Namespace = "platform"
	c := newTester(t, Options{}, shared, tailoring("", "shop", "new"))
	var list WorkloadList
	c.get("/workloads", &list)
	assert.Equal(t, "platform", *list.Items[0].FitProfileNamespace)
	assert.Equal(t, "shop", *list.Items[1].FitProfileNamespace)
	var w WorkloadDetail
	c.get("/clusters/home/namespaces/shop/workloads/Deployment/cart", &w)
	assert.Equal(t, "platform", *w.FitProfileNamespace)
}
