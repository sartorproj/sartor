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

package forward

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

type nothing struct{}

func (nothing) Check(context.Context) error { return nil }

func configure(t *testing.T, severities, match, lines string) (integration.ForwardingRules, error) {
	t.Helper()
	var rules integration.ForwardingRules
	values := map[string]string{"SARTOR_X_SEVERITIES": severities, "SARTOR_X_MATCH": match, "SARTOR_X_LOG_LINES": lines, "SARTOR_X_TOKEN": "x"}
	c := integration.Provider{
		Descriptor: integration.Descriptor{ID: "x", Settings: append(Settings("SARTOR_X"), integration.Setting{Variable: "SARTOR_X_TOKEN", Required: true})},
		New: func(env integration.Env, _ integration.Deps) (_ integration.Instance, err error) {
			rules, err = Read(env, "SARTOR_X")
			return nothing{}, err
		},
	}.Configure(func(name string) (string, bool) { return values[name], values[name] != "" }, integration.Deps{})
	return rules, c.Err
}

func TestRead(t *testing.T) {
	type labels = map[string]string
	shop := []labels{{"team": "shop", "env": "prod", "path": `a,"b"`}}
	for _, test := range []struct {
		severities, match string
		severity          integration.Severity
		labels            []labels
		want              bool
	}{
		{"", "", integration.Info, nil, true},
		{"critical, Warning", "", integration.Warning, nil, true},
		{"critical", "", integration.Warning, nil, false},
		{"unknown", "", integration.UnknownSeverity, nil, true},
		{"", `team="shop"`, "", shop, true},
		{"", `team=shop`, "", shop, true},
		{"", `{team="shop", env=~"prod|test"}`, "", shop, true},
		{"", `team="shop",env!="prod"`, "", shop, false},
		{"", `env=~"pro"`, "", shop, false},
		{"", `env!~"dev.*"`, "", shop, true},
		{"", `path="a,\"b\""`, "", shop, true},
		{"", `nothing=""`, "", shop, true},
		{"", `nothing!=""`, "", shop, false},
		{"", `team="a",env="b"`, "", []labels{{"team": "a"}, {"env": "b"}}, false},
		{"", `team="a"`, "", []labels{{"team": "b"}, {"team": "a"}}, true},
		{"", `team="a"`, "", nil, false},
		{"critical", `team="shop"`, integration.Info, shop, false},
	} {
		rules, err := configure(t, test.severities, test.match, "3")
		require.NoError(t, err, test.match)
		assert.Equal(t, test.want, rules.Matches(test.severity, test.labels), "%q %q", test.severities, test.match)
		assert.Equal(t, 3, rules.LogLines)
	}
	for _, wrong := range [][3]string{
		{"fatal", "", "1"}, {",", "", "1"}, {"", "team", "1"}, {"", `team="a`, "1"}, {"", `a="b" c="d"`, "1"}, {"", `a=~"("`, "1"}, {"", `a="\q"`, "1"},
		{"", strings.Repeat("a=b,", 51), "1"}, {"", "", "-1"}, {"", "", "51"}, {"", "", "x"},
	} {
		_, err := configure(t, wrong[0], wrong[1], wrong[2])
		assert.Error(t, err, "%q", wrong)
	}
}

func TestFit(t *testing.T) {
	lines := []string{"oldest" + strings.Repeat(".", 60), "older" + strings.Repeat(".", 60), "old", "newest"}
	a := integration.ForwardedAlert{
		Message: integration.Message{Title: "T", Text: "text"}, Labels: map[string]string{"alertname": "A", "b": strings.Repeat("b", 300), "a": strings.Repeat("a", 300)},
		Logs: []integration.LogExcerpt{{From: "x", Lines: lines}},
	}
	type seen struct {
		Title, Text, Note string
		Labels            map[string]string
		Logs              []integration.LogExcerpt
	}
	fit := func(limit int) (s seen) {
		body, err := Fit(a, limit, func(p Parts) any { return seen{p.Message.Title, p.Message.Text, p.Note, p.Labels.Map(), p.Logs} })
		require.NoError(t, err)
		assert.LessOrEqual(t, len(body), limit)
		require.NoError(t, json.Unmarshal(body, &s))
		return s
	}
	whole := fit(10_000)
	assert.Empty(t, whole.Note)
	assert.Len(t, whole.Labels, 3)
	assert.Equal(t, a.Logs, whole.Logs)

	fewer := fit(850)
	assert.Equal(t, lines[2:], fewer.Logs[0].Lines, "what is newest stays")
	assert.Contains(t, fewer.Note, "2 lines of logs")
	assert.Len(t, fewer.Labels, 3)

	least := fit(200)
	assert.Empty(t, least.Logs)
	assert.Equal(t, map[string]string{"alertname": "A"}, least.Labels)
	assert.Equal(t, "text", least.Text)
	assert.Equal(t, "Left out here: 4 lines of logs, 2 labels", least.Note)
	assert.Equal(t, map[string]string{"alertname": "A", "b": a.Labels["b"], "a": a.Labels["a"]}, a.Labels, "the alert itself stays as it is")
	assert.Len(t, a.Logs[0].Lines, 4)
}
