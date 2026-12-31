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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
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
	mine := []string{"east", "south"}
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
		assert.True(t, s.only(nil))
	}
}

func TestContent_Refused(t *testing.T) {
	for body, detail := range map[string]string{
		`null`: "object", `[]`: "object", `{`: "", `{}`: "priority must be from 1",
		`{"priority": 1000001}`:                                                                       "priority",
		`{"priority": 1, "guardrail": {}}`:                                                            "guardrail",
		`{"priority": 1, "guardrails": {"maxCpus": "1"}}`:                                             "maxCpus",
		`{"priority": 1, "scope": null}`:                                                              "scope is null",
		`{"priority": 1, "scope": {"include": []}}`:                                                   "Leave it out",
		`{"priority": 1, "scope": {"include": [{}]}}`:                                                 "selects everything",
		`{"priority": 1, "scope": {"include": [{"names": []}]}}`:                                      "Leave it out",
		`{"priority": 1, "scope": {"include": [{"names": [""]}]}}`:                                    "characters",
		`{"priority": 1, "scope": {"include": [{"names": ["a\u0000"]}]}}`:                             "can't be saved",
		`{"priority": 1, "scope": {"include": [{"kinds": ["apps/Deployment"]}]}}`:                     "Kind.group",
		`{"priority": 1, "scope": {"otherClusters": true}}`:                                           "otherClusters",
		`{"priority": 1, "mode": "apply"}`:                                                            "mode",
		`{"priority": 1, "preset": "none"}`:                                                           "no preset",
		`{"priority": 1, "description": "` + strings.Repeat("a", 1001) + `"}`:                         "1000 characters",
		`{"priority": 1, "settings": {"strategy": "none"}}`:                                           "no strategy",
		`{"priority": 1, "settings": {"strategyParameters": {"a": 1}}}`:                               "needs a strategy",
		`{"priority": 1, "settings": {"analysisWindow": "1w"}}`:                                       "such as",
		`{"priority": 1, "settings": {"analysisWindow": "91d"}}`:                                      "from 1h0m0s to 90d",
		`{"priority": 1, "settings": {"cooldownPeriod": "-1h"}}`:                                      "cooldownPeriod",
		`{"priority": 1, "settings": {"minChangePercent": 0}}`:                                        "minChangePercent",
		`{"priority": 1, "settings": {"fitProfileMode": "off"}}`:                                      "fitProfileMode",
		`{"priority": 1, "settings": {"recommendationPolicy": {"limits": {"cpu": "a"}}}}`:             "limits.cpu",
		`{"priority": 1, "settings": {"recommendationPolicy": {"limits": {"cpuLimitRatio": "0.5"}}}}`: "from 1 to 100",
		`{"priority": 1, "guardrails": {"minCPU": "0"}}`:                                              "more than 0",
		`{"priority": 1, "guardrails": {"minCPU": "2", "maxCPU": "1500m"}}`:                           "minCPU is more",
		`{"priority": 1, "guardrails": {"maxMemory": "1Mi"}, "preset": "balanced"}`:                   "minMemory is more",
		`{"priority": 1, "guardrails": {"maxChangePercent": 0}}`:                                      "maxChangePercent",
		`{"priority": 1, "guardrails": {"maxChangePercent": 100}}`:                                    "maxChangePercent",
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
		`{"writeBack": {"repository": "a"}}`:                                                             "needs repository",
		`{"writeBack": {"repository": "a", "path": "b", "type": "flux"}}`:                                "writeBack.type",
		`{"writeBack": {"repository": "a", "path": "b", "type": "raw", "flux": {}}}`:                     "writeBack.flux",
		`{"writeBack": {"repository": "a", "path": "b", "type": "flux-helmrelease"}}`:                    "needs helmValuePath",
		`{"writeBack": {"repository": "a", "path": "b", "type": "raw", "containers": []}}`:               "only for the types",
		`{"writeBack": {"repository": "a", "path": "b", "type": "helm", "containers": [{"name": "a"}]}}`: "valuePath",
		`{"settings": {"excludeContainers": ["` + strings.Repeat("a", 64) + `"]}}`:                       "63 characters",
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
	assert.Empty(t, r.Guardrails)
	require.Len(t, r.Settings, 13)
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
