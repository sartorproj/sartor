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
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	recommendation "github.com/sartorproj/sartor/internal/recommender/policy"
	"github.com/sartorproj/sartor/internal/recommender/strategy"
)

// SourceType is what a value comes from.
type SourceType string

// The types of sources.
const (
	FromTailoring  SourceType = "tailoring"
	FromFitProfile SourceType = "fitProfile"
	FromOverride   SourceType = "override"
	FromPolicy     SourceType = "policy"
	FromAtelier    SourceType = "atelier"
	// FromDefault is what is built into Sartor.
	FromDefault SourceType = "default"
	// FromWorkload is an annotation of the workload, and FromNamespace one of its
	// namespace.
	FromWorkload  SourceType = "workload"
	FromNamespace SourceType = "namespace"
)

// Source is where a value comes from.
type Source struct {
	Type SourceType `json:"type"`
	// Name is that of the Tailoring, Fit Profile, policy or Atelier.
	Name      string `json:"name,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Cluster   string `json:"cluster,omitempty"`
	// Preset is the preset of the policy that has the value.
	Preset string `json:"preset,omitempty"`
}

// Value is a value and where it comes from.
type Value struct {
	Value  any    `json:"value"`
	Source Source `json:"source"`
}

// Setting is the value that applies, and those that would without it.
type Setting struct {
	Name string `json:"name"`
	Value
	Overrode []Value `json:"overrode"`
}

// Block is something that stops pull requests for a workload.
type Block struct {
	Code    string  `json:"code"`
	Message string  `json:"message"`
	Source  *Source `json:"source,omitempty"`
}

// The codes of blocks. Clients act on them, so they never change.
const (
	BlockOptedOut          = "optedOut"
	BlockPaused            = "paused"
	BlockRecommendOnly     = "recommendOnly"
	BlockGuardrailConflict = "guardrailConflict"
	BlockNoFile            = "noFile"
	BlockIgnored           = "ignored"
	// These don't come from Resolve, because they depend on the server and the agent.
	BlockWritesDisabled     = "writesDisabled"
	BlockClusterUnavailable = "clusterUnavailable"
	BlockControllerRunning  = "controllerRunning"
	BlockNoTailoring        = "noTailoring"
	BlockSignInRequired     = "signInRequired"
	// These are only for what the agent applies.
	BlockNoApprover       = "noApprover"
	BlockAgentCannotApply = "agentCannotApply"
	BlockKindNotSupported = "kindNotSupported"
	BlockKubernetesTooOld = "kubernetesTooOld"
	BlockRequesterUnknown = "requesterUnknown"
	BlockChangesPaused    = "changesPaused"
	BlockChangesStopped   = "changesStopped"
)

// IgnoredMessage explains BlockIgnored.
const IgnoredMessage = "The last pull request was closed with the label sartor-ignore"

// AnnotationWriteBack on a workload or its namespace stops all pull requests for
// it, unless the value is enabled.
const (
	AnnotationWriteBack = "sartor.sartorproj.io/write-back"
	writeBackEnabled    = "enabled"
)

// Input is what Resolve decides from. Everything but Workload can be missing.
type Input struct {
	Workload Workload
	// Annotations are those of the workload, and NamespaceAnnotations those of its
	// namespace.
	Annotations, NamespaceAnnotations map[string]string
	Tailoring                         *autoscalingv1alpha1.Tailoring
	// TailoringCluster is the cluster that the Tailoring is in.
	TailoringCluster string
	// FitProfile is that of the Tailoring, or nil if it doesn't exist.
	FitProfile *autoscalingv1alpha1.FitProfile
	Override   *Override
	// Policies are all of them. Resolve finds those that apply.
	Policies []Policy
	Atelier  *autoscalingv1alpha1.Atelier
	// PullRequestOpen is true while one of the workload is open. It is finished first, so the
	// agent applies nothing until then.
	PullRequestOpen bool
}

// Result is how a workload is sized, and what Sartor may do with it.
type Result struct {
	// Policies are those that apply, the highest priority first.
	Policies []Policy
	// Settings and Guardrails have a value for each name that has one, by name.
	Settings, Guardrails []Setting
	// changeGuardrail is the strictest maxChangePercent of the guardrails of policies.
	changeGuardrail *int32
	// Blocks are everything that stops pull requests.
	Blocks []Block
	// WriteBack is nil when nobody says where the resources are in Git.
	WriteBack       *WriteBack
	WriteBackSource *Source
	// Agent is true when the agent of the cluster applies the next change, and false when it gets
	// a pull request.
	Agent bool
	// Automatic is true when nobody has to approve what the agent applies.
	Automatic bool
}

// layer is one source of settings.
type layer struct {
	source   Source
	settings Settings
}

// field is a setting.
type field struct {
	name string
	// of returns the value in some settings, or nil.
	of func(*Settings) any
}

func pointer[T any](name string, of func(*Settings) *T) field {
	return field{name, func(s *Settings) any {
		if p := of(s); p != nil {
			return *p
		}
		return nil
	}}
}

// fields are all settings by name.
var fields = []field{
	pointer("analysisWindow", func(s *Settings) *string { return s.AnalysisWindow }),
	pointer(settingApplyAutomatically, applyAutomatically),
	pointer(settingApplyWith, func(s *Settings) *ApplyWith { return s.ApplyWith }),
	pointer("autoscaling.cpuRequestFloor", func(s *Settings) *autoscalingv1alpha1.CPURequestFloor {
		return s.Autoscaling.CPURequestFloor
	}),
	pointer("autoscaling.forecast", func(s *Settings) *autoscalingv1alpha1.ForecastMode { return s.Autoscaling.Forecast }),
	pointer("autoscaling.utilizationTargets", func(s *Settings) *autoscalingv1alpha1.UtilizationTargetMode {
		return s.Autoscaling.UtilizationTargets
	}),
	pointer("cooldownPeriod", func(s *Settings) *string { return s.CooldownPeriod }),
	{"excludeContainers", func(s *Settings) any {
		if len(s.ExcludeContainers) == 0 {
			return nil
		}
		return s.ExcludeContainers
	}},
	pointer("fitProfileMinConfidence", func(s *Settings) *int32 { return s.FitProfileMinConfidence }),
	pointer("fitProfileMode", func(s *Settings) *autoscalingv1alpha1.FitProfileMode { return s.FitProfileMode }),
	pointer("keepHigherGitValues", func(s *Settings) *bool { return s.KeepHigherGitValues }),
	pointer("minChangePercent", func(s *Settings) *int32 { return s.MinChangePercent }),
	pointer("recommendationPolicy.limits.cpu", func(s *Settings) *autoscalingv1alpha1.CPULimitPolicy {
		return s.RecommendationPolicy.Limits.CPU
	}),
	pointer("recommendationPolicy.limits.cpuLimitRatio", func(s *Settings) *string {
		return s.RecommendationPolicy.Limits.CPULimitRatio
	}),
	pointer("recommendationPolicy.limits.memory", func(s *Settings) *autoscalingv1alpha1.MemoryLimitPolicy {
		return s.RecommendationPolicy.Limits.Memory
	}),
	pointer("recommendationPolicy.limits.memoryHeadroomPercent", func(s *Settings) *int32 {
		return s.RecommendationPolicy.Limits.MemoryHeadroomPercent
	}),
	pointer("recommendationPolicy.memoryRequestPercentile", func(s *Settings) *int32 {
		return s.RecommendationPolicy.MemoryRequestPercentile
	}),
	pointer("recommendationPolicy.runtimeMemoryCap.enabled", func(s *Settings) *bool {
		return s.RecommendationPolicy.RuntimeMemoryCap.Enabled
	}),
	pointer("recommendationPolicy.runtimeMemoryCap.minOverhead", func(s *Settings) *resource.Quantity {
		return s.RecommendationPolicy.RuntimeMemoryCap.MinOverhead
	}),
	pointer("recommendationPolicy.runtimeMemoryCap.overheadPercent", func(s *Settings) *int32 {
		return s.RecommendationPolicy.RuntimeMemoryCap.OverheadPercent
	}),
	pointer("strategy", func(s *Settings) *string { return s.Strategy }),
	// Parameters are never combined with the strategy of another layer.
	{settingStrategyParameters, func(s *Settings) any {
		switch {
		case s.Strategy == nil:
			return nil
		case s.StrategyParameters == nil:
			return map[string]any{}
		}
		return s.StrategyParameters
	}},
}

// applyAutomatically is that of a layer. One that only chooses the agent wants approvals, whatever
// those below it say.
func applyAutomatically(s *Settings) *bool {
	if s.ApplyAutomatically == nil && s.ApplyWith != nil && *s.ApplyWith == ApplyWithAgent {
		return new(false)
	}
	return s.ApplyAutomatically
}

// Resolve decides from everything that is known. For each setting the first one
// that is set wins: the Tailoring, the override, the policies from the highest
// priority to the lowest, and the Atelier. The guardrails of all policies apply.
func Resolve(in Input) Result {
	r := Result{Policies: Matching(in.Policies, in.Workload)}
	layers := in.layers(r.Policies)
	for _, f := range fields {
		var values []Value
		for i := range layers {
			if v := f.of(&layers[i].settings); v != nil {
				values = append(values, Value{v, layers[i].source})
			}
		}
		r.Settings = addSetting(r.Settings, f.name, values)
	}
	r.Agent = r.appliesWithAgent() && !in.PullRequestOpen
	terms := ApprovalFor(r.Policies, in.Override, r.Agent)
	r.Automatic = terms != nil && terms.Automatic
	conflicts := r.resolveGuardrails(in)
	r.resolveWrites(in, conflicts)
	return r
}

// ApplyWith is how the next change gets to the workload.
func (r *Result) ApplyWith() ApplyWith {
	if r.Agent {
		return ApplyWithAgent
	}
	return ApplyWithPullRequest
}

// appliesWithAgent tells whether the setting is agent and no guardrail forbids it.
func (r *Result) appliesWithAgent() bool {
	chosen := slices.ContainsFunc(r.Settings, func(s Setting) bool { return s.Name == settingApplyWith && s.Value.Value == ApplyWithAgent })
	return chosen && !slices.ContainsFunc(r.Policies, func(p Policy) bool { only := p.guardrails().PullRequestOnly; return only != nil && *only })
}

func addSetting(settings []Setting, name string, values []Value) []Setting {
	if len(values) == 0 {
		return settings
	}
	return append(settings, Setting{Name: name, Value: values[0], Overrode: append([]Value{}, values[1:]...)})
}

func (in *Input) tailoringSource() Source {
	return Source{Type: FromTailoring, Name: in.Tailoring.Name, Namespace: in.Tailoring.Namespace, Cluster: in.TailoringCluster}
}

func (in *Input) fitProfileSource() Source {
	return Source{Type: FromFitProfile, Name: in.FitProfile.Name, Namespace: in.FitProfile.Namespace, Cluster: in.TailoringCluster}
}

func (in *Input) atelierSource() Source { return Source{Type: FromAtelier, Name: in.Atelier.Name} }

// layers returns the sources of the settings, the first one that counts first.
func (in *Input) layers(policies []Policy) []layer {
	var out []layer
	if t := in.Tailoring; t != nil {
		out = append(out, in.fitProfileLayer(), layer{in.tailoringSource(), Settings{
			FitProfileMode: set(t.Spec.FitProfileMode), FitProfileMinConfidence: t.Spec.FitProfileMinConfidence,
			AnalysisWindow: readable(t.Spec.AnalysisWindow), ExcludeContainers: t.Spec.ExcludeContainers,
			RecommendationPolicy: recommendationPolicyOf(t.Spec.RecommendationPolicy), Autoscaling: autoscalingOf(t.Spec.Autoscaling),
		}})
	}
	if in.Override != nil {
		out = append(out, layer{Source{Type: FromOverride}, in.Override.Settings})
	}
	for _, p := range policies {
		out = append(out, layer{Source{Type: FromPolicy, Name: p.Name}, p.Settings})
		if preset, ok := preset(p.Preset); ok {
			out = append(out, layer{Source{Type: FromPolicy, Name: p.Name, Preset: preset.Name}, preset.Settings})
		}
	}
	if in.Atelier != nil {
		s := Settings{
			AnalysisWindow:       readable(in.Atelier.Spec.DefaultAnalysisWindow),
			RecommendationPolicy: recommendationPolicyOf(in.Atelier.Spec.RecommendationPolicy),
		}
		if pr := in.Atelier.Spec.PRSettings; pr != nil {
			s.MinChangePercent, s.CooldownPeriod = pr.MinChangePercent, readable(pr.CooldownPeriod)
			s.KeepHigherGitValues = pr.KeepHigherGitValues
		}
		out = append(out, layer{in.atelierSource(), s})
	}
	return append(out, layer{Source{Type: FromDefault}, defaults()})
}

// fitProfileLayer is what the engine makes of the Fit Profile.
func (in *Input) fitProfileLayer() layer {
	fallback := layer{Source{Type: FromDefault}, Settings{Strategy: new(strategy.StrategyNamePercentile)}}
	if in.FitProfile == nil {
		return fallback
	}
	if _, ok := registry.Get(in.FitProfile.Spec.Strategy); !ok {
		return fallback
	}
	return layer{in.fitProfileSource(), Settings{Strategy: &in.FitProfile.Spec.Strategy, StrategyParameters: parametersOf(in.FitProfile)}}
}

func parametersOf(p *autoscalingv1alpha1.FitProfile) (parameters map[string]any) {
	if p != nil && p.Spec.Parameters != nil && json.Unmarshal(p.Spec.Parameters.Raw, &parameters) != nil {
		return nil // The engine uses the default parameters too.
	}
	return parameters
}

// readable returns nil for a duration that can't be read. The next one counts then,
// as in the engine.
func readable(d *autoscalingv1alpha1.Duration) *string {
	if d == nil {
		return nil
	}
	if _, err := d.Parse(); err != nil {
		return nil
	}
	return new(string(*d))
}

func defaults() Settings {
	d := recommendation.Default()
	return Settings{
		Strategy: new(strategy.StrategyNamePercentile), FitProfileMode: new(autoscalingv1alpha1.FitProfileModeRecommend),
		FitProfileMinConfidence: new(int32(autoscalingv1alpha1.DefaultFitProfileMinConfidence)),
		AnalysisWindow:          new(fmt.Sprintf("%dd", analysis.DefaultWindow/day)),
		KeepHigherGitValues:     new(true),
		MinChangePercent:        new(int32(analysis.DefaultMinChangePercent)),
		ApplyWith:               new(ApplyWithPullRequest),
		CooldownPeriod:          new(fmt.Sprintf("%dd", DefaultCooldown/day)),
		Autoscaling:             Autoscaling{UtilizationTargets: new(autoscalingv1alpha1.UtilizationTargetsKeep)},
		RecommendationPolicy: RecommendationPolicy{
			MemoryRequestPercentile: &d.MemoryRequestPercentile,
			Limits: Limits{
				Memory: &d.MemoryLimit, MemoryHeadroomPercent: &d.MemoryHeadroomPercent,
				CPU: &d.CPULimit, CPULimitRatio: new(d.CPULimitRatio.String()),
			},
			RuntimeMemoryCap: RuntimeMemoryCap{Enabled: &d.RuntimeCap},
		},
	}
}

// DefaultCooldown is the time between two pull requests for a workload.
const DefaultCooldown = 7 * day

// rail is a guardrail.
type rail struct {
	name string
	of   func(Guardrails) any
	// stricter is positive when a is stricter than b.
	stricter func(a, b any) int
}

func quantityRail(name string, sign int, of func(Guardrails) *resource.Quantity) rail {
	return rail{name, func(g Guardrails) any {
		if q := of(g); q != nil {
			return *q
		}
		return nil
	}, func(a, b any) int {
		x, y := a.(resource.Quantity), b.(resource.Quantity)
		return sign * x.Cmp(y)
	}}
}

func approvalRail(name string, of func(*ApprovalRule) any, stricter func(a, b any) int) rail {
	return rail{name, func(g Guardrails) any {
		if g.Approval == nil {
			return nil
		}
		return of(g.Approval)
	}, stricter}
}

func unless(v bool) int {
	if v {
		return 0
	}
	return 1
}

func numberRail(name string, of func(Guardrails) *int32) rail {
	return rail{name, func(g Guardrails) any {
		if p := of(g); p != nil {
			return *p
		}
		return nil
	}, func(a, b any) int { return cmp.Compare(b.(int32), a.(int32)) }}
}

const (
	railMaxChange             = "maxChangePercent"
	railAllowSelf             = "approval.allowSelf"
	railForecastError         = "maxForecastErrorPercent"
	railForecastExtra         = "maxForecastExtraPodHoursPercent"
	railForecastAge           = "maxForecastAgeHours"
	settingStrategyParameters = "strategyParameters"
	settingApplyWith          = "applyWith"
	settingApplyAutomatically = "applyAutomatically"
)

var rails = []rail{
	approvalRail(railAllowSelf, func(a *ApprovalRule) any {
		if !a.Required {
			return nil
		}
		return a.AllowSelf
	}, func(a, b any) int { return unless(a.(bool)) - unless(b.(bool)) }),
	approvalRail("approval.expiresAfter", func(a *ApprovalRule) any {
		if !a.Required {
			return nil
		}
		return cmp.Or(a.ExpiresAfter, DefaultApprovalTime)
	}, func(a, b any) int {
		x, _ := ParseDuration(a.(string))
		y, _ := ParseDuration(b.(string))
		return cmp.Compare(y, x)
	}),
	approvalRail("approval.required", func(a *ApprovalRule) any { return a.Required },
		func(a, b any) int { return unless(b.(bool)) - unless(a.(bool)) }),
	quantityRail("maxCPU", -1, func(g Guardrails) *resource.Quantity { return g.MaxCPU }),
	numberRail(railMaxChange, func(g Guardrails) *int32 { return g.MaxChangePercent }),
	numberRail(railForecastAge, func(g Guardrails) *int32 { return g.MaxForecastAgeHours }),
	numberRail(railForecastError, func(g Guardrails) *int32 { return g.MaxForecastErrorPercent }),
	numberRail(railForecastExtra, func(g Guardrails) *int32 { return g.MaxForecastExtraPodHoursPercent }),
	quantityRail("maxMemory", -1, func(g Guardrails) *resource.Quantity { return g.MaxMemory }),
	quantityRail("minCPU", 1, func(g Guardrails) *resource.Quantity { return g.MinCPU }),
	quantityRail("minMemory", 1, func(g Guardrails) *resource.Quantity { return g.MinMemory }),
	{"pullRequestOnly", func(g Guardrails) any {
		if g.PullRequestOnly != nil {
			return *g.PullRequestOnly
		}
		return nil
	}, func(a, b any) int { return unless(b.(bool)) - unless(a.(bool)) }},
}

// agentGuardrails apply to what the agent applies, unless it does so automatically. ApprovalFor
// does the same.
var agentGuardrails = Guardrails{Approval: &ApprovalRule{Required: true, ExpiresAfter: DefaultApprovalTime}}

// base returns the limits that applied before there were policies: those of the
// Fit Profile, and then those of the Atelier.
func (in *Input) base() (out []Guardrails, sources []Source) {
	add := func(source Source, r *autoscalingv1alpha1.SafetyRailsConfig) {
		var g Guardrails
		if r != nil {
			g.MinCPU, g.MinMemory, g.MaxCPU, g.MaxMemory = r.MinCPU, r.MinMemory, r.MaxCPU, r.MaxMemory
		}
		out, sources = append(out, g), append(sources, source)
	}
	if in.FitProfile != nil {
		add(in.fitProfileSource(), in.FitProfile.Spec.SafetyRailsOverride)
	}
	if in.Atelier != nil {
		add(in.atelierSource(), in.Atelier.Spec.SafetyRails)
	}
	return out, sources
}

// resolveGuardrails lets the strictest of the policies and the base win. It returns
// what contradicts each other, if a policy has a part in it.
func (r *Result) resolveGuardrails(in Input) (conflicts []string) {
	base, baseSources := in.base()
	winners := map[string]Value{}
	for _, rail := range rails {
		var values []Value
		for _, p := range r.Policies {
			if v := rail.of(p.guardrails()); v != nil {
				source := Source{Type: FromPolicy, Name: p.Name}
				if rail.of(p.Guardrails) == nil {
					source.Preset = p.Preset
				}
				values = append(values, Value{v, source})
			}
		}
		if v := rail.of(agentGuardrails); r.Agent && !r.Automatic && v != nil && (rail.name != railAllowSelf || values == nil) {
			values = append(values, Value{v, Source{Type: FromDefault}})
		}
		// The Fit Profile replaces the limit of the Atelier, also with a less
		// strict one.
		var replaced []Value
		found := false
		for i, g := range base {
			switch v := rail.of(g); {
			case v == nil:
			case found:
				replaced = append(replaced, Value{v, baseSources[i]})
			default:
				values, found = append(values, Value{v, baseSources[i]}), true
			}
		}
		slices.SortStableFunc(values, func(a, b Value) int { return rail.stricter(b.Value, a.Value) })
		if rail.name == railMaxChange {
			values = r.maxChange(&in, values)
		}
		if len(values) > 0 {
			winners[rail.name] = values[0]
		}
		r.Guardrails = addSetting(r.Guardrails, rail.name, append(values, replaced...))
	}
	for _, of := range []string{"CPU", "Memory"} {
		low, lowOK := winners["min"+of]
		high, highOK := winners["max"+of]
		if !lowOK || !highOK || low.Source.Type != FromPolicy && high.Source.Type != FromPolicy {
			continue
		}
		lowest, highest := low.Value.(resource.Quantity), high.Value.(resource.Quantity)
		if lowest.Cmp(highest) > 0 {
			conflicts = append(conflicts, fmt.Sprintf("min%s is %s (%s), but max%s is %s (%s)",
				of, lowest.String(), low.Source, of, highest.String(), high.Source))
		}
	}
	return conflicts
}

// maxChange returns the limits for changes, the one that applies first. guardrails
// are those of the policies, the strictest first.
func (r *Result) maxChange(in *Input, guardrails []Value) []Value {
	parameters, source := r.strategyParameters(in)
	if len(guardrails) > 0 {
		r.changeGuardrail = new(guardrails[0].Value.(int32))
	}
	value := func(l analysis.ChangeLimit, source Source) Value {
		if whole := int32(l.Percent); float64(whole) == l.Percent {
			return Value{whole, source}
		}
		return Value{l.Percent, source}
	}
	var out []Value
	limit := analysis.LimitChange(parameters, r.changeGuardrail, in.Atelier)
	own := analysis.LimitChange(parameters, nil, nil)
	if limit.From == analysis.LimitFromParameters {
		out = append(out, value(limit, source))
	}
	out = append(out, guardrails...)
	if limit.From == analysis.LimitFromGuardrail && own.Chosen() {
		out = append(out, value(own, source))
	}
	if l := analysis.LimitChange(nil, nil, in.Atelier); l.From == analysis.LimitFromAtelier {
		return append(out, value(l, in.atelierSource()))
	}
	if len(out) == 0 {
		out = append(out, value(limit, Source{Type: FromDefault}))
	}
	return out
}

// strategyParameters returns the parameters that the engine sizes the workload with:
// those of the Fit Profile, or without a Tailoring those of the override or a policy.
func (r *Result) strategyParameters(in *Input) (map[string]any, Source) {
	if in.FitProfile != nil {
		return parametersOf(in.FitProfile), in.fitProfileSource()
	}
	i := slices.IndexFunc(r.Settings, func(s Setting) bool { return s.Name == settingStrategyParameters })
	if in.Tailoring != nil || i < 0 {
		return nil, Source{}
	}
	parameters, _ := r.Settings[i].Value.Value.(map[string]any)
	return parameters, r.Settings[i].Source
}

// String names the source in a sentence.
func (s Source) String() string {
	name := s.Name
	if s.Namespace != "" {
		name = s.Namespace + "/" + name
	}
	switch s.Type {
	case FromTailoring:
		return "Tailoring " + name
	case FromFitProfile:
		return "Fit Profile " + name
	case FromPolicy:
		return "policy " + name
	case FromAtelier:
		return "Atelier " + name
	}
	return strings.TrimSpace(string(s.Type) + " " + name)
}

// deciding returns the policy whose mode counts, or nil if none has one: that with
// the highest priority. policies are sorted by it.
func deciding(policies []Policy) *Policy {
	if i := slices.IndexFunc(policies, func(p Policy) bool { return p.Mode != "" }); i >= 0 {
		return &policies[i]
	}
	return nil
}

// resolveWrites finds everything that stops pull requests. None of it can turn on
// what something else turned off.
func (r *Result) resolveWrites(in Input, conflicts []string) {
	block := func(code string, source *Source, format string, args ...any) {
		r.Blocks = append(r.Blocks, Block{Code: code, Message: fmt.Sprintf(format, args...), Source: source})
	}
	if v, ok := in.Annotations[AnnotationWriteBack]; ok && v != writeBackEnabled {
		block(BlockOptedOut, &Source{Type: FromWorkload}, "The annotation %s of the workload is %q", AnnotationWriteBack, v)
	}
	if v, ok := in.NamespaceAnnotations[AnnotationWriteBack]; ok && v != writeBackEnabled {
		block(BlockOptedOut, &Source{Type: FromNamespace, Name: in.Workload.Namespace},
			"The annotation %s of the namespace %s is %q", AnnotationWriteBack, in.Workload.Namespace, v)
	}
	if t := in.Tailoring; t != nil {
		source := in.tailoringSource()
		if t.Spec.Paused {
			block(BlockPaused, &source, "The Tailoring is paused")
		}
		if t.Status.Ignored {
			block(BlockIgnored, nil, IgnoredMessage)
		}
		if w := t.Spec.WriteBack; w.Repository != "" && w.Path != "" {
			r.WriteBack, r.WriteBackSource = &w, &source
		}
	}
	if o := in.Override; o != nil {
		source := Source{Type: FromOverride}
		if o.Paused {
			block(BlockPaused, &source, "The override of the workload pauses it")
		}
		if in.Tailoring == nil && o.WriteBack != nil {
			r.WriteBack, r.WriteBackSource = o.WriteBack, &source
		}
	}
	if p := deciding(r.Policies); p != nil && p.Mode == ModeRecommend {
		block(BlockRecommendOnly, &Source{Type: FromPolicy, Name: p.Name}, "The policy %s only allows recommendations", p.Name)
	}
	if len(conflicts) > 0 {
		block(BlockGuardrailConflict, nil, "No value fits all guardrails: %s", strings.Join(conflicts, "; "))
	}
	if r.WriteBack == nil && !r.Agent {
		block(BlockNoFile, nil, "Neither a Tailoring nor an override says where the resources of the workload are in Git")
	}
}
