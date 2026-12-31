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

package integrationtest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

// Logs is what the tests have to know about a LogReader.
type Logs struct {
	// Query finds at least two lines.
	Query integration.LogQuery
	// Secrets are in the lines that the service returns for Query.
	Secrets []string
}

func (r *run) logs(t *testing.T, l integration.LogReader) {
	q := r.Logs.Query
	require.NotEmpty(t, r.Logs.Secrets, "Logs.Secrets is needed")
	got, err := l.Logs(t.Context(), q)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(got.Lines), 2)
	assert.GreaterOrEqual(t, got.Redacted, len(r.Logs.Secrets))
	bounded(t, q, got)
	for i, line := range got.Lines {
		for _, secret := range r.Logs.Secrets {
			assert.NotContains(t, line.Text, secret)
		}
		assert.Contains(t, q.Pods, line.Pod)
		assert.False(t, i > 0 && line.Time.Before(got.Lines[i-1].Time), "the oldest line is first")
	}
	last := got.Lines[len(got.Lines)-1]

	few := q
	few.MaxLines = 1
	got, err = l.Logs(t.Context(), few)
	require.NoError(t, err)
	assert.True(t, got.Truncated)
	assert.Equal(t, []integration.LogLine{last}, got.Lines, "the last lines are the ones to keep")

	small := q
	small.MaxBytes = len(last.Text) + 1
	got, err = l.Logs(t.Context(), small)
	require.NoError(t, err)
	assert.True(t, got.Truncated)
	bounded(t, small, got)

	greedy := q
	greedy.MaxLines, greedy.MaxBytes = 1<<30, 1<<30
	got, err = l.Logs(t.Context(), greedy)
	require.NoError(t, err)
	bounded(t, greedy, got)

	for name, change := range map[string]func(*integration.LogQuery){
		"no pods":       func(q *integration.LogQuery) { q.Pods = nil },
		"too many pods": func(q *integration.LogQuery) { q.Pods = make([]string, integration.MaxLogPods+1) },
		"too long":      func(q *integration.LogQuery) { q.From = q.To.Add(-integration.MaxLogTime - time.Second) },
		"backwards":     func(q *integration.LogQuery) { q.From, q.To = q.To, q.From },
	} {
		r.fake.Requests()
		wrong := q
		change(&wrong)
		_, err := l.Logs(t.Context(), wrong)
		require.ErrorIs(t, err, integration.ErrRejected, name)
		assert.Empty(t, r.fake.Requests(), name)
	}
	r.fails(t, true, func(ctx context.Context) error { _, err := l.Logs(ctx, q); return err })
}

func bounded(t *testing.T, q integration.LogQuery, got integration.LogResult) {
	t.Helper()
	assert.LessOrEqual(t, len(got.Lines), min(q.MaxLines, integration.MaxLogLines))
	size := 0
	for _, line := range got.Lines {
		size += len(line.Text)
		assert.LessOrEqual(t, len(line.Text), integration.MaxLogLine)
		assert.False(t, line.Time.Before(q.From) || line.Time.After(q.To), "the line is from another time")
	}
	assert.LessOrEqual(t, size, min(q.MaxBytes, integration.MaxLogBytes))
}
