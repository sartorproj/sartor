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

package hosted_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/hosted"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
	"github.com/sartorproj/sartor/internal/safehttp"
)

func TestPages(t *testing.T) {
	fits, status := 30, http.StatusOK
	size := 0
	fake := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		length := 2
		if size > fits {
			length = 9 * safehttp.MaxResponse
		}
		_, _ = w.Write([]byte("{}" + strings.Repeat(" ", length-2)))
	}))
	p := hosted.NewPages(hosted.NewAPI(fake.Deps().HTTP, "https://api.example.com", http.Header{}), 100)
	get := func(most int) (sizes []int, start []byte, err error) {
		var into struct{}
		_, start, err = p.Get(t.Context(), most, func(n int) (string, error) {
			size = n
			sizes = append(sizes, n)
			return "/list", nil
		}, &into)
		return sizes, start, err
	}
	want := func(most int, sizes ...int) {
		t.Helper()
		got, _, err := get(most)
		require.NoError(t, err)
		assert.Equal(t, sizes, got)
	}
	want(100, 100, 50, 25)
	want(100, 25)
	want(10, 10)
	want(100, 25)
	want(100, 50, 25) // A larger one is tried again after a while.
	fits = 100
	for range 3 {
		want(100, 25)
	}
	want(100, 50)

	// One that is too large alone is left out, and doesn't make the next ones slow.
	fits = 0
	sizes, start, err := get(3)
	require.ErrorIs(t, err, safehttp.ErrTooLarge)
	assert.Equal(t, []int{3, 1}, sizes)
	assert.Equal(t, "{}", string(start[:2]))
	fits = 100
	want(100, 100)

	// A long text about a failure isn't a large page.
	fits, status = 0, http.StatusBadGateway
	sizes, _, err = get(100)
	require.ErrorIs(t, err, integration.ErrUnavailable)
	assert.Equal(t, []int{100}, sizes)

	away := errors.New("away")
	_, _, err = p.Get(context.Background(), 1, func(int) (string, error) { return "", away }, nil)
	require.ErrorIs(t, err, away)
}
