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
	"bytes"
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
)

// Mode says whether a policy lets Sartor open pull requests.
type Mode string

// The modes.
const (
	ModeRecommend Mode = "recommend"
	ModeWrite     Mode = "write"
)

// Content is what can be changed of a policy.
type Content struct {
	Description string `json:"description,omitempty"`
	// Priority decides between policies. The highest one wins.
	Priority int32 `json:"priority"`
	Enabled  bool  `json:"enabled"`
	Scope    Scope `json:"scope,omitzero"`
	// Mode is "" when the policy doesn't say.
	Mode Mode `json:"mode,omitempty"`
	// Preset has what Settings and Guardrails leave out, or is "".
	Preset     string     `json:"preset,omitempty"`
	Settings   Settings   `json:"settings,omitzero"`
	Guardrails Guardrails `json:"guardrails,omitzero"`
}

// UnmarshalJSON reads what a client sends.
func (c *Content) UnmarshalJSON(data []byte) error {
	type plain Content
	in := plain{Enabled: true}
	if err := decode(data, &in); err != nil {
		return err
	}
	*c = Content(in)
	return nil
}

// Revision says when something was saved, and by whom.
type Revision struct {
	// Number is another one after every change.
	Number               int64
	CreatedAt, UpdatedAt time.Time
	CreatedBy, UpdatedBy actor.Actor
}

// Policy says how to size the workloads it selects.
type Policy struct {
	Name string
	Content
	Revision Revision
}

const (
	maxPriority    = 1_000_000
	maxDescription = 1000
)

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (c *Content) check(name string) error {
	if !nameRE.MatchString(name) {
		return invalidf("the name must be at most 63 lower case letters, digits and dashes, and start and end with a letter or digit")
	}
	if len([]rune(c.Description)) > maxDescription {
		return invalidf("description has more than %d characters", maxDescription)
	}
	if c.Preset != "" {
		if _, ok := preset(c.Preset); !ok {
			return invalidf("preset: there is no preset %q", c.Preset)
		}
	}
	guardrails := c.guardrails()
	automatic := c.Settings.ApplyAutomatically != nil && *c.Settings.ApplyAutomatically
	switch a := guardrails.Approval; {
	case automatic && !c.WithAgent():
		return invalidf("applyAutomatically is only for applyWith agent")
	case automatic && a != nil && a.Required:
		return invalidf("applyAutomatically: it can't be on in a policy that requires an approval")
	case a != nil && !a.Required && c.WithAgent() && !automatic:
		return invalidf("approval: what the agent applies always needs an approval unless applyAutomatically is on, so required can't be false with applyWith agent alone")
	}
	return first(
		checkRange("priority", &c.Priority, 1, maxPriority), c.Scope.check(), oneOf("mode", set(c.Mode), ModeRecommend, ModeWrite),
		c.Settings.check(), guardrails.check(),
	)
}

// WithAgent tells whether c lets the agents apply changes.
func (c *Content) WithAgent() bool { return c.applyWith() == ApplyWithAgent }

// Automatic tells whether c lets them do that before anybody has looked at a change.
func (c *Content) Automatic() bool {
	return c.WithAgent() && c.Settings.ApplyAutomatically != nil && *c.Settings.ApplyAutomatically
}

// applyWith is that of the policy or its preset, or "".
func (c *Content) applyWith() ApplyWith {
	p, _ := preset(c.Preset)
	if v := cmp.Or(c.Settings.ApplyWith, p.Settings.ApplyWith); v != nil {
		return *v
	}
	return ""
}

// guardrails returns those of the policy, and for those it leaves out those of its
// preset.
func (c *Content) guardrails() Guardrails {
	p, _ := preset(c.Preset)
	return Guardrails{
		MinCPU: cmp.Or(c.Guardrails.MinCPU, p.Guardrails.MinCPU), MaxCPU: cmp.Or(c.Guardrails.MaxCPU, p.Guardrails.MaxCPU),
		MinMemory: cmp.Or(c.Guardrails.MinMemory, p.Guardrails.MinMemory), MaxMemory: cmp.Or(c.Guardrails.MaxMemory, p.Guardrails.MaxMemory),
		MaxChangePercent:        cmp.Or(c.Guardrails.MaxChangePercent, p.Guardrails.MaxChangePercent),
		MaxForecastErrorPercent: cmp.Or(c.Guardrails.MaxForecastErrorPercent, p.Guardrails.MaxForecastErrorPercent),
		MaxForecastExtraPodHoursPercent: cmp.Or(c.Guardrails.MaxForecastExtraPodHoursPercent,
			p.Guardrails.MaxForecastExtraPodHoursPercent),
		MaxForecastAgeHours: cmp.Or(c.Guardrails.MaxForecastAgeHours, p.Guardrails.MaxForecastAgeHours),
		Approval:            cmp.Or(c.Guardrails.Approval, p.Guardrails.Approval),
		PullRequestOnly:     cmp.Or(c.Guardrails.PullRequestOnly, p.Guardrails.PullRequestOnly),
	}
}

// Matching returns the policies that apply to w, the highest priority first.
func Matching(all []Policy, w Workload) []Policy {
	var out []Policy
	for _, p := range all {
		if p.Enabled && p.Scope.Matches(w) {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b Policy) int { return cmp.Compare(b.Priority, a.Priority) })
	return out
}

// WriteBack is the file in Git with the resources of a workload.
type WriteBack = autoscalingv1alpha1.WriteBackConfig

// OverrideContent is what can be changed of an override.
type OverrideContent struct {
	Reason   string   `json:"reason,omitempty"`
	Paused   bool     `json:"paused,omitempty"`
	Settings Settings `json:"settings,omitzero"`
	// WriteBack is only for workloads without a Tailoring.
	WriteBack *WriteBack `json:"writeBack,omitempty"`
}

// UnmarshalJSON reads what a client sends.
func (c *OverrideContent) UnmarshalJSON(data []byte) error {
	type plain OverrideContent
	var in plain
	if err := decode(data, &in); err != nil {
		return err
	}
	if in.WriteBack != nil && in.WriteBack.Flux != nil && in.WriteBack.Flux.ValuesConfigMap != nil {
		// Kubernetes adds it to a Tailoring.
		m := in.WriteBack.Flux.ValuesConfigMap
		m.Key = cmp.Or(m.Key, "values.yaml")
	}
	*c = OverrideContent(in)
	return nil
}

// Override is what is different for one workload.
type Override struct {
	Workload Workload
	OverrideContent
	Revision Revision
}

// Check tells whether c could be saved.
func (c *OverrideContent) Check() error {
	if len([]rune(c.Reason)) > maxDescription {
		return invalidf("reason has more than %d characters", maxDescription)
	}
	if err := c.Settings.check(); err != nil {
		return err
	}
	if v := c.Settings.ApplyWith; v != nil && *v != ApplyWithPullRequest {
		return invalidf("applyWith: an override can only be pullRequest. Only a policy lets the agent apply changes")
	}
	if v := c.Settings.ApplyAutomatically; v != nil && *v {
		return invalidf("applyAutomatically: an override can only turn it off. Only a policy lets the agent apply changes automatically")
	}
	if c.WriteBack != nil {
		return checkWriteBack(c.WriteBack)
	}
	return nil
}

// checkWriteBack has the rules that Kubernetes checks for a Tailoring.
func checkWriteBack(w *WriteBack) error {
	const (
		helm    = autoscalingv1alpha1.WriteBackTypeHelm
		release = autoscalingv1alpha1.WriteBackTypeFluxHelmRelease
		flux    = autoscalingv1alpha1.WriteBackTypeFluxKustomization
	)
	switch {
	case w.Repository == "" || w.Path == "" || w.Type == "":
		return invalidf("writeBack needs repository, path and type")
	case w.Flux != nil && w.Type != release && w.Type != flux:
		return invalidf("writeBack.flux is only for the types flux-helmrelease and flux-kustomization")
	case w.Flux != nil && w.Flux.ValuesConfigMap != nil && w.Type != release:
		return invalidf("writeBack.flux.valuesConfigMap is only for the type flux-helmrelease")
	case w.Flux != nil && w.Flux.ValuesConfigMap != nil && w.Flux.ValuesConfigMap.Name == "":
		return invalidf("writeBack.flux.valuesConfigMap needs a name")
	case w.Containers != nil && w.Type != helm && w.Type != release:
		return invalidf("writeBack.containers is only for the types helm and flux-helmrelease")
	case w.Containers != nil && w.HelmValuePath != "":
		return invalidf("writeBack: set either helmValuePath or containers, not both")
	case w.Type == release && w.Containers == nil && w.HelmValuePath == "":
		return invalidf("writeBack: flux-helmrelease needs helmValuePath or containers")
	}
	if a := w.Autoscaler; a != nil {
		switch {
		case *a == (autoscalingv1alpha1.AutoscalerWriteBack{}):
			return invalidf("writeBack.autoscaler needs path or helmValuePath")
		case a.HelmValuePath != "" && w.Type != helm && w.Type != release:
			return invalidf("writeBack.autoscaler.helmValuePath is only for the types helm and flux-helmrelease")
		}
	}
	if err := checkContainerPaths(w.Containers); err != nil {
		return err
	}
	return oneOf("writeBack.type", &w.Type, autoscalingv1alpha1.WriteBackTypeRaw, autoscalingv1alpha1.WriteBackTypeKustomize, helm, release, flux)
}

func checkContainerPaths(containers []autoscalingv1alpha1.ContainerValuePath) error {
	if containers == nil {
		return nil
	}
	names := make([]string, 0, len(containers))
	for _, c := range containers {
		if c.ValuePath == "" || slices.Contains(names, c.Name) {
			return invalidf("writeBack.containers needs a valuePath for each, and no name twice")
		}
		names = append(names, c.Name)
	}
	return checkNames("writeBack.containers", names, 64, 63)
}

// changed returns the names of the fields that differ, in the JSON of both.
func changed(a, b any) []string {
	fields := func(v any) (out map[string]json.RawMessage) {
		encoded, err := json.Marshal(v)
		if err != nil || json.Unmarshal(encoded, &out) != nil {
			panic("a policy is an object") // It was read from JSON.
		}
		return out
	}
	before, after := fields(a), fields(b)
	names := []string{}
	for name, value := range after {
		if !bytes.Equal(before[name], value) {
			names = append(names, name)
		}
	}
	for name := range before {
		if after[name] == nil {
			names = append(names, name)
		}
	}
	slices.SortFunc(names, strings.Compare)
	return names
}
