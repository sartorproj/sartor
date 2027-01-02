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

package policies

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
)

var web = Workload{Cluster: "east", Namespace: "shop-eu", Group: "apps", Kind: "Deployment", Name: "web"}

func content(t *testing.T, body string) Content {
	t.Helper()
	var c Content
	require.NoError(t, json.Unmarshal([]byte(body), &c), body)
	return c
}

func policy(t *testing.T, name, body string) Policy {
	t.Helper()
	c := content(t, body)
	require.NoError(t, c.check(name))
	return Policy{Name: name, Content: c}
}

func TestScope_Matches(t *testing.T) {
	for body, want := range map[string]bool{
		`{}`:                                    true,
		`{"include": [{"clusters": ["east"]}]}`: true,
		`{"include": [{"clusters": ["west"]}]}`: false,
		`{"include": [{"clusters": ["west"]}, {"namespaces": ["shop-*"]}]}`:          true,
		`{"include": [{"clusters": ["east"], "namespaces": ["shop"]}]}`:              false,
		`{"include": [{"kinds": ["Deployment"]}]}`:                                   true,
		`{"include": [{"kinds": ["Deployment.apps"]}]}`:                              true,
		`{"include": [{"kinds": ["Deployment."]}]}`:                                  false,
		`{"include": [{"kinds": ["*.apps"]}]}`:                                       true,
		`{"include": [{"names": ["*e*"]}]}`:                                          true,
		`{"include": [{"names": ["w*w*b"]}]}`:                                        false,
		`{"include": [{"names": ["webweb*"]}]}`:                                      false,
		`{"include": [{"names": ["we*eb"]}]}`:                                        false,
		`{"exclude": [{"names": ["web"]}]}`:                                          false,
		`{"exclude": [{"names": ["web"], "clusters": ["west"]}]}`:                    true,
		`{"include": [{"clusters": ["e*"]}], "exclude": [{"namespaces": ["*-eu"]}]}`: false,
	} {
		var s Scope
		require.NoError(t, json.Unmarshal([]byte(body), &s))
		require.NoError(t, s.check(), body)
		assert.Equal(t, want, s.Matches(web), body)
	}
}

func TestScope_LimitedCallers(t *testing.T) {
	mine := access.Exactly([]string{"east", "south"})
	for body, want := range map[string]struct {
		seen     string
		writable bool
	}{
		`{}`:                                    {`{}`, false},
		`{"include":[{"clusters":["east"]}]}`:   {`{"include":[{"clusters":["east"]}]}`, true},
		`{"include":[{"clusters":["west"]}]}`:   {"", false},
		`{"include":[{"clusters":["e*"]}]}`:     {`{"include":[{"clusters":["e*"]}]}`, false},
		`{"include":[{"namespaces":["shop"]}]}`: {`{"include":[{"namespaces":["shop"]}]}`, false},
		`{"include":[{"clusters":["west","east"]},{"clusters":["north"]}]}`: {`{"include":[{"clusters":["east"]}],"otherClusters":true}`, false},
		`{"exclude":[{"clusters":["west"]}]}`:                               {`{"otherClusters":true}`, false},
		`{"include":[{"clusters":["east"]}],"exclude":[{"names":["a"]}]}`:   {`{"include":[{"clusters":["east"]}],"exclude":[{"names":["a"]}]}`, true},
	} {
		var s Scope
		require.NoError(t, json.Unmarshal([]byte(body), &s))
		seen, ok := s.visible(mine)
		assert.Equal(t, want.seen != "", ok, body)
		if ok {
			encoded, err := json.Marshal(seen)
			require.NoError(t, err)
			assert.JSONEq(t, want.seen, string(encoded), body)
		}
		assert.Equal(t, want.writable, s.only(mine), body)
		assert.True(t, s.only(access.Everything()))
	}
}

func TestScope_InNamespaces(t *testing.T) {
	mine := access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{"shop-*"}})
	for body, want := range map[string]struct {
		seen     string
		writable bool
	}{
		`{}`:                                  {`{}`, false},
		`{"include":[{"clusters":["east"]}]}`: {`{"include":[{"clusters":["east"]}]}`, false},
		`{"include":[{"clusters":["east"],"namespaces":["shop-eu","pay"]}]}`: {
			`{"include":[{"clusters":["east"],"namespaces":["shop-eu"]}],"otherNamespaces":true}`, false},
		`{"include":[{"clusters":["east"],"namespaces":["shop-e*"]}]}`:                                        {`{"include":[{"clusters":["east"],"namespaces":["shop-e*"]}]}`, true},
		`{"include":[{"clusters":["east","west"],"namespaces":["pay"]}]}`:                                     {"", false},
		`{"include":[{"namespaces":["*-eu"]}]}`:                                                               {`{"include":[{"namespaces":["*-eu"]}]}`, false},
		`{"include":[{"clusters":["east"],"namespaces":["shop-a"]}],"exclude":[{"namespaces":["pay"]}]}`:      {`{"include":[{"clusters":["east"],"namespaces":["shop-a"]}],"otherNamespaces":true}`, false},
		`{"include":[{"clusters":["east"],"namespaces":["shop-a"]}],"exclude":[{"namespaces":["shop-a-b"]}]}`: {`{"include":[{"clusters":["east"],"namespaces":["shop-a"]}],"exclude":[{"namespaces":["shop-a-b"]}]}`, true},
	} {
		var s Scope
		require.NoError(t, json.Unmarshal([]byte(body), &s))
		seen, ok := s.visible(mine)
		assert.Equal(t, want.seen != "", ok, body)
		if ok {
			encoded, err := json.Marshal(seen)
			require.NoError(t, err)
			assert.JSONEq(t, want.seen, string(encoded), body)
		}
		assert.Equal(t, want.writable, s.only(mine), body)
	}
}

func TestContent_Refused(t *testing.T) {
	for body, detail := range map[string]string{
		`null`: "object", `[]`: "object", `{`: "", `{}`: "priority must be from 1",
		`{"priority": 1000001}`:                                                                                                           "priority",
		`{"priority": 1, "guardrail": {}}`:                                                                                                "guardrail",
		`{"priority": 1, "guardrails": {"maxCpus": "1"}}`:                                                                                 "maxCpus",
		`{"priority": 1, "scope": null}`:                                                                                                  "scope is null",
		`{"priority": 1, "scope": {"include": []}}`:                                                                                       "Leave it out",
		`{"priority": 1, "scope": {"include": [{}]}}`:                                                                                     "selects everything",
		`{"priority": 1, "scope": {"include": [{"names": []}]}}`:                                                                          "Leave it out",
		`{"priority": 1, "scope": {"include": [{"names": [""]}]}}`:                                                                        "characters",
		`{"priority": 1, "scope": {"include": [{"names": ["a\u0000"]}]}}`:                                                                 "can't be saved",
		`{"priority": 1, "scope": {"include": [{"kinds": ["apps/Deployment"]}]}}`:                                                         "Kind.group",
		`{"priority": 1, "scope": {"otherClusters": true}}`:                                                                               "otherClusters",
		`{"priority": 1, "scope": {"otherNamespaces": true}}`:                                                                             "otherNamespaces",
		`{"priority": 1, "mode": "apply"}`:                                                                                                "mode",
		`{"priority": 1, "preset": "none"}`:                                                                                               "no preset",
		`{"priority": 1, "description": "` + strings.Repeat("a", 1001) + `"}`:                                                             "1000 characters",
		`{"priority": 1, "settings": {"strategy": "none"}}`:                                                                               "no strategy",
		`{"priority": 1, "settings": {"strategyParameters": {"a": 1}}}`:                                                                   "needs a strategy",
		`{"priority": 1, "settings": {"analysisWindow": "1w"}}`:                                                                           "such as",
		`{"priority": 1, "settings": {"analysisWindow": "91d"}}`:                                                                          "from 1h0m0s to 90d",
		`{"priority": 1, "settings": {"cooldownPeriod": "-1h"}}`:                                                                          "cooldownPeriod",
		`{"priority": 1, "settings": {"minChangePercent": 0}}`:                                                                            "minChangePercent",
		`{"priority": 1, "settings": {"fitProfileMode": "off"}}`:                                                                          "fitProfileMode",
		`{"priority": 1, "settings": {"recommendationPolicy": {"limits": {"cpu": "a"}}}}`:                                                 "limits.cpu",
		`{"priority": 1, "settings": {"recommendationPolicy": {"limits": {"cpuLimitRatio": "0.5"}}}}`:                                     "from 1 to 100",
		`{"priority": 1, "settings": {"recommendationPolicy": {"limits": {"memory": "a"}}}}`:                                              "limits.memory",
		`{"priority": 1, "settings": {"strategy": "percentile", "strategyParameters": {"maxChangePercent": -1}}}`:                         "strategyParameters",
		`{"priority": 1, "settings": {"strategyParameters": {"a\u0000": 1}}}`:                                                             "can't be saved",
		`{"priority": 1, "guardrails": {"minCPU": "0"}}`:                                                                                  "more than 0",
		`{"priority": 1, "guardrails": {"minCPU": "2", "maxCPU": "1500m"}}`:                                                               "minCPU is more",
		`{"priority": 1, "guardrails": {"maxMemory": "1Mi"}, "preset": "balanced"}`:                                                       "minMemory is more",
		`{"priority": 1, "guardrails": {"maxChangePercent": 0}}`:                                                                          "maxChangePercent",
		`{"priority": 1, "guardrails": {"maxChangePercent": 100}}`:                                                                        "maxChangePercent",
		`{"priority": 1, "settings": {"applyWith": "kubectl"}}`:                                                                           "applyWith",
		`{"priority": 1, "settings": {"applyWith": "agent"}, "guardrails": {"approval": {"required": false}}}`:                            "always needs an approval",
		`{"priority": 1, "settings": {"applyAutomatically": true}}`:                                                                       "only for applyWith agent",
		`{"priority": 1, "settings": {"applyWith": "pullRequest", "applyAutomatically": true}}`:                                           "only for applyWith agent",
		`{"priority": 1, "settings": {"applyWith": "agent", "applyAutomatically": true}, "guardrails": {"approval": {"required": true}}}`: "requires an approval",
	} {
		var c Content
		err := json.Unmarshal([]byte(body), &c)
		if err == nil {
			err = c.check("a")
		}
		require.ErrorContains(t, err, detail, body)
	}
	c := content(t, `{"priority": 1}`)
	assert.True(t, c.Enabled)
	for _, name := range []string{"", "A", "a_b", "-a", strings.Repeat("a", 64)} {
		require.Error(t, c.check(name), name)
	}
}

func TestOverride_Refused(t *testing.T) {
	for body, detail := range map[string]string{
		`{"writeBack": {"repository": "a"}}`:                                                                                                                "needs repository",
		`{"writeBack": {"repository": "a", "path": "b", "type": "flux"}}`:                                                                                   "writeBack.type",
		`{"writeBack": {"repository": "a", "path": "b", "type": "raw", "autoscaler": {}}}`:                                                                  "needs path or helmValuePath",
		`{"writeBack": {"repository": "a", "path": "b", "type": "raw", "autoscaler": {"helmValuePath": "c"}}}`:                                              "only for the types helm",
		`{"writeBack": {"repository": "a", "path": "b", "type": "raw", "flux": {}}}`:                                                                        "writeBack.flux",
		`{"writeBack": {"repository": "a", "path": "b", "type": "flux-helmrelease"}}`:                                                                       "needs helmValuePath",
		`{"writeBack": {"repository": "a", "path": "b", "type": "raw", "containers": []}}`:                                                                  "only for the types",
		`{"writeBack": {"repository": "a", "path": "b", "type": "helm", "containers": [{"name": "a"}]}}`:                                                    "valuePath",
		`{"writeBack": {"repository": "a", "path": "b", "type": "kustomize", "flux": {"valuesConfigMap": {"name": "a"}}}}`:                                  "writeBack.flux",
		`{"writeBack": {"repository": "a", "path": "b", "type": "flux-kustomization", "flux": {"valuesConfigMap": {"name": "a"}}}}`:                         "valuesConfigMap is only",
		`{"writeBack": {"repository": "a", "path": "b", "type": "flux-helmrelease", "flux": {"valuesConfigMap": {"key": "a"}}}}`:                            "needs a name",
		`{"writeBack": {"repository": "a", "path": "b", "type": "helm", "helmValuePath": "c", "containers": [{"name": "a", "valuePath": "b"}]}}`:            "not both",
		`{"writeBack": {"repository": "a", "path": "b", "type": "helm", "containers": [{"name": "a", "valuePath": "b"}, {"name": "a", "valuePath": "c"}]}}`: "no name twice",
		`{"writeBack": {"repository": "a", "path": "b", "type": "helm", "containers": [{"name": "", "valuePath": "b"}]}}`:                                   "writeBack.containers",
		`{"settings": {"autoscaling": {"utilizationTargets": "fixed"}}}`:                                                                                    "is not one of its values",
		`{"settings": {"autoscaling": {"cpuRequestFloor": "none"}}}`:                                                                                        "autoscaling.cpuRequestFloor",
		`{"settings": {"applyWith": "agent"}}`:                                                                                                              "applyWith",
		`{"settings": {"excludeContainers": ["` + strings.Repeat("a", 64) + `"]}}`:                                                                          "63 characters",
	} {
		var c OverrideContent
		err := json.Unmarshal([]byte(body), &c)
		if err == nil {
			err = c.Check()
		}
		require.ErrorContains(t, err, detail, body)
	}
	var c OverrideContent
	require.NoError(t, json.Unmarshal([]byte(`{"writeBack": {"repository": "a", "path": "b", "type": "helm", "helmValuePath": "c"}}`), &c))
	require.NoError(t, c.Check())
}

func TestParseDuration(t *testing.T) {
	for text, want := range map[string]time.Duration{"7d": 7 * day, "36h": 36 * time.Hour, "1d12h": 36 * time.Hour, "0": 0, "0d": 0} {
		got, err := ParseDuration(text)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, text := range []string{"", "d", "7", "7d5", "1d-1h", "123456d", "1h1d"} {
		_, err := ParseDuration(text)
		require.Error(t, err, text)
	}
}

func TestPresets(t *testing.T) {
	for _, p := range Presets() {
		c := Content{Priority: 1, Preset: p.Name}
		require.NoError(t, c.check(p.Name))
		require.NoError(t, p.Settings.check())
	}
}

func find(t *testing.T, settings []Setting, name string) Setting {
	t.Helper()
	for _, s := range settings {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("there is no %s", name)
	return Setting{}
}

func tailoring() *autoscalingv1alpha1.Tailoring {
	return &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop-eu", Name: "web"},
		Spec: autoscalingv1alpha1.TailoringSpec{
			WriteBack: autoscalingv1alpha1.WriteBackConfig{Repository: "example.com/a/b", Path: "web.yaml", Type: autoscalingv1alpha1.WriteBackTypeRaw},
		},
	}
}

func TestResolve_Defaults(t *testing.T) {
	r := Resolve(Input{Workload: web})
	require.Len(t, r.Guardrails, 1)
	assert.Equal(t, "maxChangePercent", r.Guardrails[0].Name)
	assert.Equal(t, int32(50), r.Guardrails[0].Value.Value)
	assert.Equal(t, FromDefault, r.Guardrails[0].Source.Type)
	require.Len(t, r.Settings, 16)
	for i, s := range r.Settings {
		assert.Equal(t, FromDefault, s.Source.Type, s.Name)
		assert.Empty(t, s.Overrode)
		assert.NotNil(t, s.Overrode)
		if i > 0 {
			assert.Less(t, r.Settings[i-1].Name, s.Name)
		}
	}
	assert.Equal(t, "7d", find(t, r.Settings, "analysisWindow").Value.Value)
	assert.Equal(t, "2", find(t, r.Settings, "recommendationPolicy.limits.cpuLimitRatio").Value.Value)
	require.Len(t, r.Blocks, 1)
	assert.Equal(t, BlockNoFile, r.Blocks[0].Code)
}

func TestResolve_Order(t *testing.T) {
	broken := autoscalingv1alpha1.Duration("soon")
	in := Input{
		Workload: web, Tailoring: tailoring(), TailoringCluster: "east",
		Override: &Override{OverrideContent: OverrideContent{Settings: Settings{
			AnalysisWindow: new("3d"), CooldownPeriod: new("1d"), Strategy: new("percentile"), StrategyParameters: map[string]any{"a": 1},
		}}},
		Policies: []Policy{
			policy(t, "low", `{"priority": 1, "settings": {"analysisWindow": "4d", "minChangePercent": 5, "excludeContainers": ["a"]}}`),
			policy(t, "high", `{"priority": 2, "preset": "conservative", "settings": {"analysisWindow": "5d"}}`),
			policy(t, "off", `{"priority": 3, "enabled": false, "settings": {"analysisWindow": "6d"}}`),
			policy(t, "other", `{"priority": 4, "scope": {"include": [{"names": ["api"]}]}, "settings": {"analysisWindow": "6d"}}`),
		},
		Atelier: &autoscalingv1alpha1.Atelier{
			ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: autoscalingv1alpha1.AtelierSpec{DefaultAnalysisWindow: new(autoscalingv1alpha1.Duration("192h"))},
		},
	}
	in.Tailoring.Spec.AnalysisWindow = new(autoscalingv1alpha1.Duration("48h"))
	r := Resolve(in)
	require.Len(t, r.Policies, 2)
	assert.Equal(t, "high", r.Policies[0].Name)
	window := find(t, r.Settings, "analysisWindow")
	values := append(make([]any, 0, 1+len(window.Overrode)), window.Value.Value)
	for _, v := range window.Overrode {
		values = append(values, v.Value)
	}
	assert.Equal(t, []any{"48h", "3d", "5d", "14d", "4d", "192h", "7d"}, values)
	assert.Equal(t, Source{Type: FromTailoring, Name: "web", Namespace: "shop-eu", Cluster: "east"}, window.Source)
	assert.Equal(t, Source{Type: FromPolicy, Name: "high", Preset: "conservative"}, window.Overrode[2].Source)
	assert.Equal(t, "high", find(t, r.Settings, "minChangePercent").Source.Name, "a preset counts like the policy")
	assert.Equal(t, []string{"a"}, find(t, r.Settings, "excludeContainers").Value.Value)
	assert.Equal(t, FromDefault, find(t, r.Settings, "strategy").Source.Type, "a Tailoring has a Fit Profile, even if that is missing")
	assert.Equal(t, map[string]any{}, find(t, r.Settings, "strategyParameters").Value.Value, "never those of another strategy")
	assert.Empty(t, r.Blocks)

	in.Tailoring.Spec.AnalysisWindow = &broken
	assert.Equal(t, "3d", find(t, Resolve(in).Settings, "analysisWindow").Value.Value)
}

func TestResolve_Guardrails(t *testing.T) {
	in := Input{
		Workload: web, Tailoring: tailoring(),
		FitProfile: &autoscalingv1alpha1.FitProfile{ObjectMeta: metav1.ObjectMeta{Name: "fit"}, Spec: autoscalingv1alpha1.FitProfileSpec{
			Strategy: "percentile", Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 40}`)},
			SafetyRailsOverride: &autoscalingv1alpha1.SafetyRailsConfig{MaxCPU: quantity("8")},
		}},
		Atelier: &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: autoscalingv1alpha1.AtelierSpec{
			SafetyRails: &autoscalingv1alpha1.SafetyRailsConfig{MaxCPU: quantity("4"), MinCPU: quantity("3")},
		}},
	}
	r := Resolve(in)
	maxCPU := find(t, r.Guardrails, "maxCPU")
	assert.Equal(t, *quantity("8"), maxCPU.Value.Value, "a Fit Profile can loosen the Atelier")
	assert.Equal(t, FromAtelier, maxCPU.Overrode[0].Source.Type)
	assert.Equal(t, int32(40), find(t, r.Guardrails, "maxChangePercent").Value.Value)

	in.Policies = []Policy{
		policy(t, "high", `{"priority": 2, "guardrails": {"maxCPU": "6", "maxChangePercent": 60}}`),
		policy(t, "low", `{"priority": 1, "guardrails": {"maxCPU": "5"}}`),
	}
	r = Resolve(in)
	maxCPU = find(t, r.Guardrails, "maxCPU")
	assert.Equal(t, "low", maxCPU.Source.Name, "the strictest wins, not the highest priority")
	assert.Equal(t, "high", maxCPU.Overrode[0].Source.Name)
	assert.Equal(t, FromFitProfile, find(t, r.Guardrails, "maxChangePercent").Source.Type)
	assert.Empty(t, r.Blocks)

	in.Policies = append(in.Policies, policy(t, "tight", `{"priority": 3, "guardrails": {"maxCPU": "2"}}`))
	r = Resolve(in)
	require.Len(t, r.Blocks, 1)
	assert.Equal(t, BlockGuardrailConflict, r.Blocks[0].Code)
	assert.Equal(t, "No value fits all guardrails: minCPU is 3 (Atelier default), but maxCPU is 2 (policy tight)", r.Blocks[0].Message)

	in.Policies = nil
	in.FitProfile.Spec.SafetyRailsOverride.MaxCPU = quantity("1")
	assert.Empty(t, Resolve(in).Blocks, "without a policy nothing changes")
}

func TestResolve_Approval(t *testing.T) {
	assert.Nil(t, ApprovalFor(nil, nil, false))
	for _, tt := range []struct {
		high, low string
		self      bool
		validFor  time.Duration
	}{
		{high: `{"required": true}`, low: `{"required": false}`, validFor: 24 * time.Hour},
		{high: `{"required": false}`, low: `{"required": true}`, validFor: 24 * time.Hour},
		{high: `{"required": true, "allowSelf": true}`, low: `{"required": true}`, validFor: 24 * time.Hour},
		{high: `{"required": true, "allowSelf": true, "expiresAfter": "7d"}`, low: `{"required": true, "allowSelf": true, "expiresAfter": "2h"}`, self: true, validFor: 2 * time.Hour},
	} {
		matching := []Policy{
			policy(t, "high", `{"priority": 2, "guardrails": {"approval": `+tt.high+`}}`), policy(t, "low", `{"priority": 1, "guardrails": {"approval": `+tt.low+`}}`),
		}
		assert.Equal(t, &Approval{AllowSelf: tt.self, ValidFor: tt.validFor}, ApprovalFor(matching, nil, false), "the strictest wins: %s and %s", tt.high, tt.low)
		r := Resolve(Input{Workload: web, Tailoring: tailoring(), Policies: matching})
		assert.Equal(t, true, find(t, r.Guardrails, "approval.required").Value.Value)
	}
	r := Resolve(Input{Workload: web, Tailoring: tailoring(), Policies: []Policy{policy(t, "none", `{"priority": 2, "guardrails": {"approval": {"required": false}}}`)}})
	assert.Equal(t, false, find(t, r.Guardrails, "approval.required").Value.Value)
}

// TestResolve_ApplyWith has everything that chooses how changes get to a workload.
func TestResolve_ApplyWith(t *testing.T) {
	const agent, git, only = `{"priority": %d, "settings": {"applyWith": "agent"}}`, `{"priority": %d, "settings": {"applyWith": "pullRequest"}}`,
		`{"priority": %d, "guardrails": {"pullRequestOnly": true}}`
	keep := &Override{OverrideContent: OverrideContent{Settings: content(t, fmt.Sprintf(git, 1)).Settings}}
	for name, tt := range map[string]struct {
		in   Input
		want ApplyWith
	}{
		"nothing is said":                 {Input{}, ApplyWithPullRequest},
		"a policy":                        {Input{Policies: []Policy{policy(t, "a", fmt.Sprintf(agent, 1))}}, ApplyWithAgent},
		"for other workloads":             {Input{Policies: []Policy{policy(t, "a", `{"priority": 1, "scope": {"include": [{"clusters": ["west"]}]}, "settings": {"applyWith": "agent"}}`)}}, ApplyWithPullRequest},
		"a policy that is off":            {Input{Policies: []Policy{policy(t, "a", `{"priority": 1, "enabled": false, "settings": {"applyWith": "agent"}}`)}}, ApplyWithPullRequest},
		"the highest priority counts":     {Input{Policies: []Policy{policy(t, "a", fmt.Sprintf(agent, 1)), policy(t, "b", fmt.Sprintf(git, 2))}}, ApplyWithPullRequest},
		"a lower one doesn't change that": {Input{Policies: []Policy{policy(t, "a", fmt.Sprintf(agent, 2)), policy(t, "b", fmt.Sprintf(git, 1))}}, ApplyWithAgent},
		"any policy can forbid it":        {Input{Policies: []Policy{policy(t, "a", fmt.Sprintf(agent, 2)), policy(t, "b", fmt.Sprintf(only, 1))}}, ApplyWithPullRequest},
		"an override can choose Git":      {Input{Policies: []Policy{policy(t, "a", fmt.Sprintf(agent, 1))}, Override: keep}, ApplyWithPullRequest},
		"a pull request is open":          {Input{Policies: []Policy{policy(t, "a", fmt.Sprintf(agent, 1))}, PullRequestOpen: true}, ApplyWithPullRequest},
	} {
		tt.in.Workload, tt.in.Tailoring = web, tailoring()
		r := Resolve(tt.in)
		assert.Equal(t, tt.want, r.ApplyWith(), name)
		assert.Equal(t, tt.want == ApplyWithAgent, slices.ContainsFunc(r.Guardrails, func(s Setting) bool {
			return s.Name == "approval.required" && s.Value.Value == true && s.Source.Type == FromDefault
		}), "%s: the approval that it always needs is shown", name)
	}
}

// TestApprovalFor_Agent has policies that ask for less than what the agent always needs.
func TestApprovalFor_Agent(t *testing.T) {
	assert.Equal(t, &Approval{ValidFor: 24 * time.Hour}, ApprovalFor(nil, nil, true))
	for body, want := range map[string]Approval{
		`{"required": false}`:                                         {ValidFor: 24 * time.Hour},
		`{"required": true, "expiresAfter": "7d"}`:                    {ValidFor: 24 * time.Hour},
		`{"required": true, "expiresAfter": "2h"}`:                    {ValidFor: 2 * time.Hour},
		`{"required": true, "allowSelf": true, "expiresAfter": "7d"}`: {ValidFor: 24 * time.Hour, AllowSelf: true},
	} {
		assert.Equal(t, &want, ApprovalFor([]Policy{policy(t, "a", `{"priority": 1, "guardrails": {"approval": `+body+`}}`)}, nil, true), body)
	}
}

// TestApprovalFor_Unreadable has a time that nobody could save. It doesn't make approvals last longer.
func TestApprovalFor_Unreadable(t *testing.T) {
	p := Policy{Content: Content{Guardrails: Guardrails{Approval: &ApprovalRule{Required: true, ExpiresAfter: "soon"}}}}
	assert.Equal(t, time.Hour, ApprovalFor([]Policy{p}, nil, false).ValidFor)
}

func TestResolve_Writes(t *testing.T) {
	codes := func(in Input) (out []string) {
		in.Workload = web
		for _, b := range Resolve(in).Blocks {
			out = append(out, b.Code)
		}
		return out
	}
	write, recommend := policy(t, "a", `{"priority": 3, "mode": "write"}`), policy(t, "b", `{"priority": 2, "mode": "recommend"}`)
	silent := policy(t, "c", `{"priority": 4}`)
	assert.Empty(t, codes(Input{Tailoring: tailoring(), Policies: []Policy{recommend, write, silent}}), "the highest one with a mode decides")
	assert.Equal(t, []string{BlockRecommendOnly}, codes(Input{Tailoring: tailoring(), Policies: []Policy{recommend, silent}}))

	paused := tailoring()
	paused.Spec.Paused, paused.Status.Ignored = true, true
	all := Input{
		Annotations: map[string]string{AnnotationWriteBack: "disabled"}, Tailoring: paused, Policies: []Policy{write},
		Override: &Override{OverrideContent: OverrideContent{Paused: true}},
	}
	assert.Equal(t, []string{BlockOptedOut, BlockPaused, BlockIgnored, BlockPaused}, codes(all), "write turns nothing on")
	assert.Empty(t, codes(Input{Annotations: map[string]string{AnnotationWriteBack: "enabled"}, Tailoring: tailoring()}))

	file := &WriteBack{Repository: "a", Path: "b", Type: autoscalingv1alpha1.WriteBackTypeRaw}
	in := Input{Workload: web, Override: &Override{OverrideContent: OverrideContent{WriteBack: file}}}
	assert.Empty(t, codes(in))
	assert.Equal(t, file, Resolve(in).WriteBack)
	in.Tailoring = tailoring()
	assert.Equal(t, FromTailoring, Resolve(in).WriteBackSource.Type)
}

func TestDifferences(t *testing.T) {
	in := Input{Workload: web, Tailoring: tailoring(), Policies: []Policy{policy(t, "a", `{"priority": 1, "settings": {"analysisWindow": "7d"}}`)}}
	before := Resolve(in)
	assert.Empty(t, Differences(before, before))
	// The same value from another policy is no difference.
	same := policy(t, "b", `{"priority": 2, "settings": {"analysisWindow": "168h"}}`)
	in.Policies = append(in.Policies, same)
	assert.Empty(t, Differences(before, Resolve(in)))

	in.Policies = []Policy{policy(t, "c", `{"priority": 3, "mode": "recommend", "settings": {"analysisWindow": "14d"}, "guardrails": {"maxCPU": "1"}}`)}
	got := Differences(before, Resolve(in))
	names := make([]string, 0, len(got))
	for _, d := range got {
		names = append(names, d.Name)
	}
	assert.Equal(t, []string{"analysisWindow", "guardrails.maxCPU", "writes"}, names)
	assert.Equal(t, "7d", got[0].Before.Value)
	assert.Equal(t, "14d", got[0].After.Value)
	assert.Nil(t, got[1].Before)
	assert.Equal(t, false, got[2].After.Value)
	assert.Equal(t, "c", got[2].After.Source.Name)
}

// everything sets each setting, with values that differ from the defaults.
const everything = `{
	"analysisWindow": "3d", "applyWith": "pullRequest", "autoscaling": {"cpuRequestFloor": "usage", "utilizationTargets": "convert"},
	"cooldownPeriod": "2d", "excludeContainers": ["sidecar", "proxy"], "fitProfileMinConfidence": 61,
	"fitProfileMode": "auto", "keepHigherGitValues": false, "minChangePercent": 17, "strategy": "percentile", "strategyParameters": {"maxChangePercent": 30},
	"recommendationPolicy": {
		"memoryRequestPercentile": 91,
		"limits": {"cpu": "limit-ratio", "cpuLimitRatio": "1.5", "memory": "request-plus-headroom", "memoryHeadroomPercent": 33},
		"runtimeMemoryCap": {"enabled": false, "minOverhead": "77Mi", "overheadPercent": 12}
	}
}`

func TestResult_Decided(t *testing.T) {
	var all Settings
	require.NoError(t, json.Unmarshal([]byte(everything), &all))
	require.NoError(t, all.check())
	fromPolicy := []Policy{policy(t, "all", `{"priority": 1, "settings": `+everything+`}`)}
	asJSON := func(s Settings) string {
		data, err := json.Marshal(s)
		require.NoError(t, err)
		return string(data)
	}
	want := asJSON(all)
	assert.JSONEq(t, everything, want, "the test has a setting that Settings doesn't know")

	result := Resolve(Input{Workload: web, Policies: fromPolicy})
	for _, s := range result.Settings {
		assert.Equal(t, FromPolicy, s.Source.Type, "%s isn't in the test", s.Name)
	}
	assert.JSONEq(t, want, asJSON(result.Decided()), "each value arrives in its own field")
	result = Resolve(Input{Workload: web, Override: &Override{OverrideContent: OverrideContent{Settings: all}}})
	assert.JSONEq(t, want, asJSON(result.Decided()))

	// The engine reads these from the Tailoring, the Fit Profile and the Atelier.
	result = Resolve(Input{Workload: web, Tailoring: tailoring(), Atelier: &autoscalingv1alpha1.Atelier{
		Spec: autoscalingv1alpha1.AtelierSpec{DefaultAnalysisWindow: new(autoscalingv1alpha1.Duration("48h"))},
	}})
	assert.JSONEq(t, `{}`, asJSON(result.Decided()))

	// Each value comes from the first one that has it.
	own := tailoring()
	own.Spec.AnalysisWindow = new(autoscalingv1alpha1.Duration("240h"))
	result = Resolve(Input{
		Workload: web, Tailoring: own, Policies: fromPolicy,
		Override: &Override{OverrideContent: OverrideContent{Settings: Settings{CooldownPeriod: new("5d"), RecommendationPolicy: RecommendationPolicy{
			Limits: Limits{MemoryHeadroomPercent: new(int32(44))},
		}}}},
	})
	decided := result.Decided()
	assert.Nil(t, decided.AnalysisWindow, "the Tailoring wins")
	assert.Equal(t, "5d", *decided.CooldownPeriod, "the override wins over the policy")
	assert.Equal(t, int32(44), *decided.RecommendationPolicy.Limits.MemoryHeadroomPercent)
	assert.Equal(t, int32(17), *decided.MinChangePercent, "the policy fills in the rest")
	assert.Equal(t, "1.5", *decided.RecommendationPolicy.Limits.CPULimitRatio)
	assert.Nil(t, decided.Strategy, "a policy never decides about the strategy of a Tailoring")
	assert.Nil(t, decided.StrategyParameters)
}

func TestResult_Limits(t *testing.T) {
	limits := func(bodies ...string) *Guardrails {
		in := Input{Workload: web, Tailoring: tailoring(), Atelier: &autoscalingv1alpha1.Atelier{Spec: autoscalingv1alpha1.AtelierSpec{
			SafetyRails: &autoscalingv1alpha1.SafetyRailsConfig{MaxMemory: quantity("8Gi")},
		}}}
		for i, body := range bodies {
			in.Policies = append(in.Policies, policy(t, string(rune('a'+i)), body))
		}
		result := Resolve(in)
		return result.Limits()
	}
	assert.Nil(t, limits(), "the engine knows the Atelier")
	assert.Nil(t, limits(`{"priority": 1}`))
	g := limits(`{"priority": 1, "guardrails": {"minCPU": "100m", "minMemory": "64Mi", "maxCPU": "4", "maxChangePercent": 20}}`,
		`{"priority": 2, "guardrails": {"minCPU": "50m", "maxCPU": "2", "maxChangePercent": 30}}`)
	assert.Equal(t, &Guardrails{
		MinCPU: quantity("100m"), MinMemory: quantity("64Mi"), MaxCPU: quantity("2"), MaxMemory: quantity("8Gi"), MaxChangePercent: new(int32(20)),
	}, g, "the strictest of all, also that of the Atelier")
	g = limits(`{"priority": 1, "guardrails": {"minCPU": "3", "minMemory": "16Gi"}}`, `{"priority": 2, "guardrails": {"maxCPU": "2"}}`)
	assert.Equal(t, "3", g.MaxCPU.String(), "a minimum counts more")
	assert.Equal(t, "16Gi", g.MaxMemory.String())
}

// TestResolve_Atelier has every setting that an Atelier can decide.
func TestResolve_Atelier(t *testing.T) {
	ratio := resource.MustParse("2.5")
	atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: autoscalingv1alpha1.AtelierSpec{
		RecommendationPolicy: &autoscalingv1alpha1.RecommendationPolicy{
			MemoryRequestPercentile: new(int32(50)),
			Limits: &autoscalingv1alpha1.LimitPolicy{
				CPU: autoscalingv1alpha1.CPULimitRatio, CPULimitRatio: &ratio, Memory: autoscalingv1alpha1.MemoryLimitEqualsRequest,
			},
			RuntimeMemoryCap: &autoscalingv1alpha1.RuntimeMemoryCapPolicy{OverheadPercent: new(int32(9))},
		},
	}}
	in := Input{Workload: web, Tailoring: tailoring(), Atelier: atelier, Policies: []Policy{policy(t, "a", `{"priority": 1, "settings": {
		"recommendationPolicy": {"memoryRequestPercentile": 80}}}`)}}
	result := Resolve(in)
	want := map[string]string{
		"recommendationPolicy.memoryRequestPercentile":          "80 of policy a",
		"recommendationPolicy.limits.cpu":                       "limit-ratio of Atelier default",
		"recommendationPolicy.limits.cpuLimitRatio":             "2.5 of Atelier default",
		"recommendationPolicy.limits.memory":                    "limit-equals-request of Atelier default",
		"recommendationPolicy.runtimeMemoryCap.overheadPercent": "9 of Atelier default",
	}
	got := map[string]string{}
	for _, s := range result.Settings {
		if _, ok := want[s.Name]; ok {
			got[s.Name] = fmt.Sprintf("%v of %s", s.Value.Value, s.Source)
		}
	}
	assert.Equal(t, want, got)

	// The engine falls back to the default strategy too.
	for _, profile := range []*autoscalingv1alpha1.FitProfile{
		{Spec: autoscalingv1alpha1.FitProfileSpec{Strategy: "none"}},
		{Spec: autoscalingv1alpha1.FitProfileSpec{Strategy: "percentile", Parameters: &runtime.RawExtension{Raw: []byte("[]")}}},
	} {
		in.FitProfile = profile
		result = Resolve(in)
		i := slices.IndexFunc(result.Settings, func(s Setting) bool { return s.Name == "strategy" })
		assert.Equal(t, "percentile", result.Settings[i].Value.Value)
	}
	for want, source := range map[string]Source{
		"Tailoring apps/web":   {Type: FromTailoring, Namespace: "apps", Name: "web"},
		"Fit Profile apps/low": {Type: FromFitProfile, Namespace: "apps", Name: "low"},
		"override":             {Type: FromOverride},
		"default":              {Type: FromDefault},
	} {
		assert.Equal(t, want, source.String())
	}
}

func TestResolve_MaxChangePercentDefaultAndUnlimited(t *testing.T) {
	// FitProfile without maxChangePercent gets the 50% default.
	in := Input{
		Workload:   web,
		FitProfile: &autoscalingv1alpha1.FitProfile{ObjectMeta: metav1.ObjectMeta{Name: "plain"}, Spec: autoscalingv1alpha1.FitProfileSpec{Strategy: "percentile"}},
	}
	r := Resolve(in)
	mc := find(t, r.Guardrails, "maxChangePercent")
	assert.Equal(t, int32(50), mc.Value.Value)
	assert.Equal(t, FromDefault, mc.Source.Type)

	// A policy's explicit value (even higher than 50) wins over the default.
	in.Policies = []Policy{policy(t, "fast", `{"priority": 1, "guardrails": {"maxChangePercent": 80}}`)}
	r = Resolve(in)
	mc = find(t, r.Guardrails, "maxChangePercent")
	assert.Equal(t, int32(80), mc.Value.Value)
	assert.Equal(t, FromPolicy, mc.Source.Type)

	// FitProfile maxChangePercent >= 100 explicitly disables the limit when no policy sets one.
	in.Policies = nil
	in.FitProfile.Spec.Parameters = &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 100}`)}
	r = Resolve(in)
	assert.Equal(t, int32(100), find(t, r.Guardrails, "maxChangePercent").Value.Value)

	// A policy guardrail still wins over an unlimited FitProfile.
	in.Policies = []Policy{policy(t, "cap", `{"priority": 1, "guardrails": {"maxChangePercent": 30}}`)}
	r = Resolve(in)
	mc = find(t, r.Guardrails, "maxChangePercent")
	assert.Equal(t, int32(30), mc.Value.Value)
	require.Len(t, mc.Overrode, 1)
	assert.Equal(t, int32(100), mc.Overrode[0].Value)
	assert.Equal(t, FromPolicy, mc.Source.Type)

	// A policy's strategyParameters.maxChangePercent >= 100 also disables the default.
	in.FitProfile = nil
	in.Policies = []Policy{policy(t, "unbounded", `{"priority": 1, "settings": {"strategy": "percentile", "strategyParameters": {"maxChangePercent": 100}}}`)}
	r = Resolve(in)
	assert.Equal(t, int32(100), find(t, r.Guardrails, "maxChangePercent").Value.Value)
}

// TestApprovalRule_NotRequired has rules for an approval that nobody asks for.
func TestApprovalRule_NotRequired(t *testing.T) {
	require.NoError(t, (&ApprovalRule{}).check())
	require.ErrorContains(t, (&ApprovalRule{AllowSelf: true}).check(), "only for required")
	require.ErrorContains(t, (&ApprovalRule{ExpiresAfter: "2h"}).check(), "only for required")
}

// TestResolve_ApplyAutomatically has everything that decides whether somebody has to approve what
// the agent applies.
func TestResolve_ApplyAutomatically(t *testing.T) {
	const agent, auto, off, approve, only = `{"priority": %d, "settings": {"applyWith": "agent"}}`,
		`{"priority": %d, "settings": {"applyWith": "agent", "applyAutomatically": true}}`,
		`{"priority": %d, "settings": {"applyAutomatically": false}}`,
		`{"priority": %d, "guardrails": {"approval": {"required": true}}}`, `{"priority": %d, "guardrails": {"pullRequestOnly": true}}`
	both := func(high, low string) Input {
		return Input{Policies: []Policy{policy(t, "high", fmt.Sprintf(high, 2)), policy(t, "low", fmt.Sprintf(low, 1))}}
	}
	overridden, open := both(auto, auto), both(auto, auto)
	overridden.Override = &Override{OverrideContent: OverrideContent{Settings: content(t, fmt.Sprintf(off, 1)).Settings}}
	open.PullRequestOpen = true
	for name, tt := range map[string]struct {
		in               Input
		agent, automatic bool
	}{
		"nothing is said":                     {Input{}, false, false},
		"only the agent":                      {both(agent, agent), true, false},
		"automatically":                       {both(auto, agent), true, true},
		"the setting isn't for another agent": {both(agent, auto), true, false},
		"a higher policy turns it off":        {both(off, auto), true, false},
		"a lower one doesn't":                 {both(auto, off), true, true},
		"any policy can want an approval":     {both(auto, approve), true, false},
		"any policy can forbid the agent":     {both(auto, only), false, false},
		"an override turns it off":            {overridden, true, false},
		"a pull request is open":              {open, false, false},
	} {
		tt.in.Workload, tt.in.Tailoring = web, tailoring()
		r := Resolve(tt.in)
		assert.Equal(t, tt.agent, r.Agent, name)
		assert.Equal(t, tt.automatic, r.Automatic, name)
		terms := ApprovalFor(Matching(tt.in.Policies, web), tt.in.Override, r.Agent)
		assert.Equal(t, tt.automatic, terms != nil && terms.Automatic, name)
		assert.Equal(t, tt.agent && !tt.automatic, slices.ContainsFunc(r.Guardrails, func(s Setting) bool {
			return s.Name == "approval.required" && s.Value.Value == true
		}), "%s: an approval is only shown when somebody has to give it", name)
	}
	on := OverrideContent{Settings: Settings{ApplyAutomatically: new(true)}}
	require.ErrorContains(t, on.Check(), "only turn it off")
	on.Settings.ApplyAutomatically = new(false)
	require.NoError(t, on.Check())
}
