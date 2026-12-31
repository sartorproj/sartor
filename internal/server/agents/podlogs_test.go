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

package agents

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

func TestHub_PodLogs(t *testing.T) {
	f := newFixture(t, databasetest.URL(t))
	r := f.replica(testTiming)
	config := f.register(r, "shop")
	question := &agentv1.PodLogsQuery{Namespace: "default", Pod: "web-0", Container: "app", MaxLines: 2, MaxBytes: 4000}
	old := f.connect(r, config, false, helloOf("shop", "1.4.0"))
	old.welcome()
	_, err := r.hub.PodLogs(t.Context(), "shop", true, question)
	require.ErrorIs(t, err, ErrNoCapability)
	a := f.connect(r, config, false, helloOf("shop", "1.4.0", agentlink.CapabilityPodLogs))
	a.welcome()

	const secret = "S3cret"
	logs := func(lines ...string) []byte {
		var l agentv1.PodLogs
		for _, text := range lines {
			l.Lines = append(l.Lines, &agentv1.PodLogLine{Text: text})
		}
		data, err := proto.Marshal(&l)
		require.NoError(t, err)
		return data
	}
	for _, test := range []struct {
		answer []byte
		want   string
	}{
		{logs("one", "two"), ""},
		{nil, ""},
		{[]byte(secret), "isn't a log"},
		{logs(slices.Repeat([]string{secret}, 3)...), "longer than what it was asked for"},
		{logs(strings.Repeat("a", 2001), strings.Repeat("b", 2001)), "longer than what it was asked for"},
		{logs(secret + strings.Repeat("a", 2<<10)), "is longer than 2048 bytes"},
	} {
		type result struct {
			logs *agentv1.PodLogs
			err  error
		}
		out := make(chan result, 1)
		go func() {
			logs, err := r.hub.PodLogs(t.Context(), "shop", true, question)
			out <- result{logs, err}
		}()
		q := a.receive().GetQuery()
		assert.True(t, proto.Equal(question, q.GetPodLogs()))
		a.answer(q.GetId(), &agentv1.QueryResult{Status: 200, Data: test.answer, Last: true})
		got := <-out
		if test.want == "" {
			require.NoError(t, got.err)
			continue
		}
		require.ErrorContains(t, got.err, test.want)
		assert.NotContains(t, got.err.Error(), secret)
	}
}
