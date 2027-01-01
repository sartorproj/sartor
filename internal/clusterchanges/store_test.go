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

// Package clusterchanges keeps what the agents record: what changed in their clusters, and
// when nobody was looking.
package clusterchanges

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

// Clocks and agents can be wrong in every way, and nothing of it may stop a batch.
func TestBatchOf_WrongTimes(t *testing.T) {
	received := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *timestamppb.Timestamp { return timestamppb.New(received.Add(d)) }
	invalid := &timestamppb.Timestamp{Seconds: 1, Nanos: -1}
	change := func(at *timestamppb.Timestamp) *agentv1.RecordedChange {
		return &agentv1.RecordedChange{
			Id: uuid.NewString(), At: at, Kind: agentv1.ChangeKind_CHANGE_KIND_SPEC, Object: &agentv1.ObjectKey{Kind: "Deployment", Name: "web"},
		}
	}
	b := BatchOf(&agentv1.ChangeBatch{
		RecordingSince: invalid,
		Changes:        []*agentv1.RecordedChange{change(nil), change(invalid), change(at(time.Hour)), change(at(-time.Hour)), change(at(maxAhead))},
		Dropped:        1 << 63, DroppedFrom: at(-time.Minute), DroppedTo: at(-time.Hour),
		Gaps: []*agentv1.RecordingGap{
			{From: at(-time.Hour), To: at(-2 * time.Hour), Reason: "watchFailed"},
			{From: at(time.Hour), Reason: "forbidden", Kinds: []agentv1.ChangeKind{agentv1.ChangeKind_CHANGE_KIND_NODE, agentv1.ChangeKind_CHANGE_KIND_NODE}},
			{From: at(0), To: at(-time.Hour), Reason: "forbidden", Kinds: []agentv1.ChangeKind{agentv1.ChangeKind_CHANGE_KIND_SPEC}},
			{From: at(0), Reason: "later", Kinds: []agentv1.ChangeKind{99}},
		},
	}, received)
	assert.Equal(t, time.Unix(0, 0), *b.Since)
	times := make([]time.Duration, 0, len(b.Changes))
	for _, c := range b.Changes {
		times = append(times, c.At.Sub(received))
	}
	assert.Equal(t, []time.Duration{0, 0, 0, -time.Hour, maxAhead}, times)
	assert.EqualValues(t, 1<<62, b.Dropped)
	assert.Equal(t, b.From.Add(time.Microsecond), b.To, "it can't end before it began, and has its last moment")
	require.Len(t, b.Gaps, 3, "one of a kind that only newer agents have is left out")
	assert.Len(t, b.Gaps[0].Kinds, len(kinds), "none stands for all")
	assert.Equal(t, received, *b.Gaps[0].To, "one that ended before it began isn't empty")
	assert.Equal(t, []Kind{Node}, b.Gaps[1].Kinds)
	assert.Equal(t, received.Add(time.Hour), b.Gaps[1].From, "it stays the same, because the server knows the gap by it")
	assert.Nil(t, b.Gaps[1].To)
	assert.Equal(t, received.Add(time.Millisecond), *b.Gaps[2].To)

	assert.Equal(t, Batch{Received: received}, BatchOf(&agentv1.ChangeBatch{}, received), "it says that nothing is recorded")
}

// PostgreSQL refuses text that isn't valid, and so it would refuse the whole batch.
func TestClean(t *testing.T) {
	assert.Equal(t, "a\uFFFDb\uFFFD", clean("a\x00b\xff"))
	long := clean("a" + strings.Repeat("\u20ac", maxText))
	assert.LessOrEqual(t, len(long), maxText)
	assert.Greater(t, len(long), maxText-3)
	assert.True(t, utf8.ValidString(long))
}
