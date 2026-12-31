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

package approval

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

func setting(container, cpu string) Content {
	return Content{Values: Values{Updates: []writer.ResourceUpdate{{ContainerName: container, Requests: &writer.ResourceValues{CPU: new(resource.MustParse(cpu))}}}}}
}

// TestContent_Close has values that are near enough for a former request, and others.
func TestContent_Close(t *testing.T) {
	limited := setting("app", "100m")
	limited.Updates[0].Limits = &writer.ResourceValues{CPU: new(resource.MustParse("1"))}
	memory := setting("app", "100m")
	memory.Updates[0].Requests = &writer.ResourceValues{Memory: new(resource.MustParse("100m"))}
	two := setting("app", "100m")
	two.Updates = append(two.Updates, two.Updates[0])
	aligned := setting("app", "100m")
	aligned.AlignedResources = []string{"cpu"}
	for name, tt := range map[string]struct {
		a, b  Content
		close bool
	}{
		"the same":             {setting("app", "100m"), setting("app", "0.1"), true},
		"a little more":        {setting("app", "100m"), setting("app", "109m"), true},
		"a little less":        {setting("app", "100m"), setting("app", "91m"), true},
		"as much as it may be": {setting("app", "100m"), setting("app", "110m"), false},
		"from nothing":         {setting("app", "0"), setting("app", "1m"), false},
		"another container":    {setting("app", "100m"), setting("web", "100m"), false},
		"names like numbers":   {setting("100", "100m"), setting("101", "100m"), false},
		"a limit too":          {setting("app", "100m"), limited, false},
		"no limit any more":    {limited, setting("app", "100m"), false},
		"another resource":     {setting("app", "100m"), memory, false},
		"one more container":   {setting("app", "100m"), two, false},
		"an aligned resource":  {setting("app", "100m"), aligned, false},
		"none is aligned now":  {aligned, setting("app", "100m"), false},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tt.close, tt.a.Close(tt.b, 10)) })
	}
}

// TestContent_SamePlace compares places exactly, also what the containers have now.
func TestContent_SamePlace(t *testing.T) {
	in := func(path, cpu string) Content {
		return Content{Place: Place{Path: path, Live: map[string]autoscalingv1alpha1.ResourceRequirements{
			"app": {Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse(cpu))}},
		}}}
	}
	first := in("a.yaml", "100m")
	assert.True(t, first.SamePlace(in("a.yaml", "0.1")))
	assert.False(t, first.SamePlace(in("b.yaml", "100m")))
	assert.False(t, first.SamePlace(in("a.yaml", "101m")))
	other := in("a.yaml", "100m")
	other.PullRequest = &PullRequest{Number: 1}
	assert.False(t, first.SamePlace(other))
	assert.False(t, other.SamePlace(first))
}
