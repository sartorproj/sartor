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

package nodes

import (
	"bytes"
	"compress/gzip"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

func snapshot(t *testing.T, pieces ...*agentv1.NodeFacts) *Snapshot {
	t.Helper()
	w := NewWriter()
	for _, p := range pieces {
		require.NoError(t, w.Add(p))
	}
	data, err := w.Finish()
	require.NoError(t, err)
	return &Snapshot{Data: data, CollectedAt: time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC), Partial: true}
}

func TestSnapshot(t *testing.T) {
	bad := "a\xff"
	s := snapshot(t,
		&agentv1.NodeFacts{Nodes: []*agentv1.Node{{Name: "a", Labels: map[string]string{"x": bad}, Taints: []*agentv1.Taint{{Key: "k", Value: bad}}}}},
		&agentv1.NodeFacts{Nodes: []*agentv1.Node{{Name: bad}}, Missing: []string{bad}, ClusterAutoscaler: &agentv1.ClusterAutoscaler{Version: bad}},
	)
	f, err := Decode(s.Data)
	require.NoError(t, err)
	const good = "a\uFFFD"
	assert.True(t, proto.Equal(&agentv1.NodeFacts{
		Nodes: []*agentv1.Node{
			{Name: "a", Labels: map[string]string{"x": good}, Taints: []*agentv1.Taint{{Key: "k", Value: good}}}, {Name: good},
		},
		Missing: []string{good}, ClusterAutoscaler: &agentv1.ClusterAutoscaler{Version: good},
	}, f), f)

	for _, size := range []int{1, 7, len(s.Data), len(s.Data) + 1} {
		parts := s.Parts(size)
		require.Len(t, parts, (len(s.Data)+size-1)/size)
		var a Assembler
		// Another one that never ended comes before it.
		_, err := a.Add(&agentv1.NodeSnapshot{First: true, CollectedAt: parts[0].GetCollectedAt(), Data: []byte("x")})
		require.NoError(t, err)
		for i, p := range parts {
			got, err := a.Add(p)
			require.NoError(t, err)
			if i < len(parts)-1 {
				require.Nil(t, got)
				continue
			}
			assert.Equal(t, s, got)
		}
		got, err := a.Add(parts[len(parts)-1])
		require.NoError(t, err)
		assert.Equal(t, len(parts) == 1, got != nil, "a part without a beginning is ignored")
	}
	assert.Empty(t, (&Snapshot{}).Parts(1))
}

func zipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, err := w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return b.Bytes()
}

func TestAssembler_Refuses(t *testing.T) {
	good := snapshot(t, &agentv1.NodeFacts{Missing: []string{"Pod"}})
	first := good.Parts(MaxSize)[0]
	part := func(data []byte) *agentv1.NodeSnapshot {
		return &agentv1.NodeSnapshot{First: true, Last: true, CollectedAt: first.GetCollectedAt(), Data: data}
	}
	timeless := part(good.Data)
	timeless.CollectedAt = nil
	for name, p := range map[string]*agentv1.NodeSnapshot{
		"no time": timeless, "empty": part(nil), "no gzip": part([]byte("hello")), "cut off": part(good.Data[:len(good.Data)-3]),
		"bomb": part(zipped(t, make([]byte, MaxFacts+1))),
	} {
		t.Run(name, func(t *testing.T) {
			var a Assembler
			got, err := a.Add(p)
			require.Error(t, err)
			assert.Nil(t, got)
			got, err = a.Add(first)
			require.NoError(t, err, "the next one is fine")
			assert.Equal(t, good, got)
		})
	}

	var a Assembler
	chunk := &agentv1.NodeSnapshot{First: true, CollectedAt: first.GetCollectedAt(), Data: make([]byte, MaxSize/2)}
	failures := 0
	for range 5 {
		_, err := a.Add(chunk)
		if err != nil {
			failures++
		}
		chunk = &agentv1.NodeSnapshot{Data: chunk.GetData()}
	}
	assert.Equal(t, 1, failures, "what follows is dropped")

	_, err := Decode(zipped(t, []byte{0xff}))
	require.Error(t, err)
	_, err = Decode(make([]byte, MaxSize+1))
	require.ErrorIs(t, err, errTooLarge)
}

func TestWriter_TooLarge(t *testing.T) {
	random := make([]byte, MaxSize/2)
	for i := range random {
		random[i] = byte(rand.IntN(128)) //nolint:gosec // it only has to be hard to compress
	}
	w := NewWriter()
	var err error
	for i := 0; err == nil && i < 4; i++ {
		err = w.Add(&agentv1.NodeFacts{Missing: []string{string(random)}})
	}
	require.ErrorContains(t, err, "compressed")

	w = NewWriter()
	err = nil
	same := &agentv1.NodeFacts{Missing: []string{string(make([]byte, MaxFacts/4))}}
	for i := 0; err == nil && i < 5; i++ {
		err = w.Add(same)
	}
	require.ErrorContains(t, err, "need more than 256 MiB")
}
