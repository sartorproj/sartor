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

package troubleshoot

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

func TestSummary(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.alert("a", time.Minute)
	s, err := w.Summary(t.Context(), "nothing")
	require.NoError(t, err)
	assert.Nil(t, s)

	w.look()
	s, err = w.Summary(t.Context(), "a")
	require.NoError(t, err)
	assert.False(t, s.Complete)
	assert.Equal(t, "a is wrong", s.Title)
	w.collect()
	s, err = w.Summary(t.Context(), "a")
	require.NoError(t, err)
	assert.True(t, s.Complete)
	assert.Equal(t, []string{"east", "shop", "Deployment", "web"}, []string{s.Cluster, s.Namespace, s.Kind, s.Name})
	assert.Equal(t, integration.Critical, s.Severity)
	assert.Equal(t, "https://sartor.example.com/alerts/a", s.URL)
	assert.WithinDuration(t, time.Now().Add(-time.Minute), *s.StartsAt, 10*time.Second)
	assert.Equal(t, int32(1), s.Generation)
}
