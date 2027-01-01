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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

func policyWith(t *testing.T, name, content string) Policy {
	t.Helper()
	p := Policy{Name: name}
	require.NoError(t, json.Unmarshal([]byte(content), &p.Content))
	p.Enabled = true
	return p
}

func TestForecastIsOffByDefault(t *testing.T) {
	r := Resolve(Input{Tailoring: &autoscalingv1alpha1.Tailoring{}, Atelier: &autoscalingv1alpha1.Atelier{}})
	assert.Equal(t, autoscalingv1alpha1.ForecastOff, r.Forecast())
	for _, s := range append(r.Settings, r.Guardrails...) {
		assert.NotContains(t, s.Name, "orecast", "nothing new is shown")
	}
}

func TestForecastPrecedence(t *testing.T) {
	show := policyWith(t, "show", `{"priority": 2, "settings": {"autoscaling": {"forecast": "show"}},
		"guardrails": {"maxForecastErrorPercent": 12, "maxForecastExtraPodHoursPercent": 30}}`)
	other := policyWith(t, "other", `{"priority": 1, "guardrails": {"maxForecastErrorPercent": 18, "maxForecastExtraPodHoursPercent": 5, "maxForecastAgeHours": 6}}`)
	in := Input{Policies: []Policy{show, other}, Tailoring: &autoscalingv1alpha1.Tailoring{}}

	r := Resolve(in)
	assert.Equal(t, autoscalingv1alpha1.ForecastShow, r.Forecast())
	assert.Equal(t, autoscalingv1alpha1.ForecastShow, *r.Decided().Autoscaling.Forecast)
	maxError, maxExtra, maxAge := r.ForecastLimits()
	assert.Equal(t, int32(12), *maxError, "the strictest one")
	assert.Equal(t, int32(5), *maxExtra)
	assert.Equal(t, int32(6), *maxAge)
	assert.Nil(t, r.Limits(), "they must not change how requests are sized")

	in.Tailoring.Spec.Autoscaling = &autoscalingv1alpha1.AutoscalingPolicy{Forecast: autoscalingv1alpha1.ForecastOff}
	r = Resolve(in)
	assert.Equal(t, autoscalingv1alpha1.ForecastOff, r.Forecast(), "the Tailoring wins")

	in.Tailoring = nil
	in.NamespaceAnnotations = map[string]string{AnnotationWriteBack: "disabled"}
	r = Resolve(in)
	assert.Equal(t, autoscalingv1alpha1.ForecastOff, r.Forecast(), "the annotation wins")
}

func TestForecastIsChecked(t *testing.T) {
	for _, content := range []string{
		`{"priority": 1, "settings": {"autoscaling": {"forecast": "always"}}}`,
		`{"priority": 1, "guardrails": {"maxForecastErrorPercent": 0}}`,
		`{"priority": 1, "guardrails": {"maxForecastErrorPercent": 51}}`,
		`{"priority": 1, "guardrails": {"maxForecastExtraPodHoursPercent": 101}}`,
		`{"priority": 1, "guardrails": {"maxForecastAgeHours": 25}}`,
	} {
		var c Content
		err := json.Unmarshal([]byte(content), &c)
		if err == nil {
			err = c.Settings.check()
		}
		if err == nil {
			err = c.Guardrails.check()
		}
		assert.Error(t, err, content)
	}
}
