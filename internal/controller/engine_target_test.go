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

package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// A disabled preset or an unknown group is refused before Git is contacted.
func TestTargetDefinition(t *testing.T) {
	off, err := targetkind.New(targetkind.Config{Presets: map[string]targetkind.PresetConfig{"rabbitmq": {Enabled: ptr.To(false)}}})
	require.NoError(t, err)
	r := &Engine{TargetKinds: off}
	for _, tt := range []struct {
		group, kind string
		definition  bool
		wantErr     bool
	}{
		{"apps", "Deployment", false, false},
		{"", "Deployment", false, false}, // apiVersion was never looked at for these.
		{"argoproj.io", "Rollout", true, false},
		{"apps", "Rollout", false, true},
		{"rabbitmq.com", "RabbitmqCluster", false, true},
	} {
		d, err := r.targetDefinition(autoscalingv1alpha1.TargetIdentity{Group: tt.group, Kind: tt.kind})
		assert.Equal(t, tt.wantErr, err != nil, "%s %s", tt.group, tt.kind)
		assert.Equal(t, tt.definition, d != nil, "%s %s", tt.group, tt.kind)
	}
}
