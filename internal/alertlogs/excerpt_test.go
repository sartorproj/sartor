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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database/databasetest"
)

func TestStore_Excerpt(t *testing.T) {
	f := newFixture(t)
	excerpt := func(id string, lines int) (Excerpt, bool) {
		t.Helper()
		e, ready, err := f.Excerpt(t.Context(), id, lines)
		require.NoError(t, err)
		return e, ready
	}
	f.template("app", "proxy")
	f.alert("a", time.Minute, labels(pod, ""))
	e, ready := excerpt("a", 10)
	assert.Empty(t, e)
	assert.False(t, ready, "they can still come")

	f.cluster.set(pod+"/app/previous", []string{"one", "panic"})
	f.cluster.set(pod+"/app", []string{"starting", "loading", "ready"})
	f.cluster.set(pod+"/proxy", []string{})
	f.work()
	e, ready = excerpt("a", 10)
	assert.True(t, ready)
	require.Len(t, e, 2)
	assert.Equal(t, []string{"one", "panic"}, e[0].Lines, "why it ended comes first")
	assert.Contains(t, e[0].From, pod)
	assert.NotEqual(t, e[0].From, e[1].From)
	assert.Equal(t, []string{"starting", "loading", "ready"}, e[1].Lines)

	e, _ = excerpt("a", 3)
	assert.Equal(t, []string{"panic"}, e[0].Lines, "the last ones")
	assert.Equal(t, []string{"loading", "ready"}, e[1].Lines)
	e, _ = excerpt("a", 1)
	require.Len(t, e, 1)
	assert.Equal(t, []string{"panic"}, e[0].Lines)

	for id, lines := range map[string]int{"a": 0, "nothing": 10} {
		e, ready = excerpt(id, lines)
		assert.Empty(t, e)
		assert.True(t, ready)
	}
	f.Sealer = nil
	e, ready = excerpt("a", 10)
	assert.Empty(t, e)
	assert.True(t, ready, "without a key none ever come")
}

// Logs that can't be read aren't the same as none, which would be final.
func TestStore_Excerpt_DatabaseAway(t *testing.T) {
	f := newFixture(t)
	f.template("app")
	f.alert("a", time.Minute, labels(pod, ""))
	f.cluster.set(pod+"/app", []string{"ready"})
	f.work()
	want, _, err := f.Excerpt(t.Context(), "a", 10)
	require.NoError(t, err)
	require.Len(t, want, 1)
	proxy := databasetest.NewProxy(t, f.url)
	f.DB = databasetest.Connect(t, proxy.URL)
	for n, cut := 1, true; cut; n++ {
		require.Less(t, n, 100)
		proxy.CutAt(n)
		got, ready, err := f.Excerpt(t.Context(), "a", 10)
		cut = proxy.IsCut()
		proxy.Restore()
		if err != nil {
			assert.False(t, ready)
			continue
		}
		assert.Equal(t, want, got, "cut at message %d", n)
	}
}
