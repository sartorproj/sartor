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

package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTailoring_TargetChanged(t *testing.T) {
	base := TargetRef{Kind: "Deployment", Name: "example-api", Cluster: "east"}
	tests := []struct {
		name string
		edit func(*TargetRef)
		want bool
	}{
		{"unchanged", func(*TargetRef) {}, false},
		{"the default apiVersion spelled out", func(r *TargetRef) { r.APIVersion = "apps/v1" }, false},
		{"another version", func(r *TargetRef) { r.APIVersion = "apps/v1beta2" }, false},
		{"the default namespace spelled out", func(r *TargetRef) { r.Namespace = "apps" }, false},
		{"name", func(r *TargetRef) { r.Name = "example-web" }, true},
		{"kind", func(r *TargetRef) { r.Kind = "StatefulSet" }, true},
		{"group", func(r *TargetRef) { r.APIVersion = "example.com/v1" }, true},
		{"core group", func(r *TargetRef) { r.APIVersion = "v1" }, true},
		{"namespace", func(r *TargetRef) { r.Namespace = "jobs" }, true},
		{"cluster", func(r *TargetRef) { r.Cluster = "west" }, true},
		{"component", func(r *TargetRef) { r.Component = "primary" }, true},
		{"no cluster", func(r *TargetRef) { r.Cluster = "" }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tl := &Tailoring{ObjectMeta: metav1.ObjectMeta{Namespace: "apps"}, Spec: TailoringSpec{Target: base}}
			assert.False(t, tl.TargetChanged(), "an unknown target is not a changed one")
			observed := tl.TargetIdentity()
			tl.Status.ObservedTarget = &observed
			tt.edit(&tl.Spec.Target)
			assert.Equal(t, tt.want, tl.TargetChanged())
		})
	}
}

func TestTargetIdentity_String(t *testing.T) {
	assert.Equal(t, "Deployment apps/example-api", TargetIdentity{Group: "apps", Kind: "Deployment", Namespace: "apps", Name: "example-api"}.String())
	assert.Equal(t, "Example apps/example-db (primary) in east",
		TargetIdentity{Kind: "Example", Namespace: "apps", Name: "example-db", Component: "primary", Cluster: "east"}.String())
}
