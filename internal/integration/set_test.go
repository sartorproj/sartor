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

package integration

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type passive struct {
	instance
	can bool
}

func (p passive) CanCheck() bool { return p.can }

func TestSet(t *testing.T) {
	broken, off := example(), example()
	broken.Descriptor.ID, off.Descriptor.ID = "broken", "off"
	broken.Descriptor.Settings = []Setting{{Variable: "SARTOR_EXAMPLE_TOKEN", Required: true}, {Variable: "SARTOR_EXAMPLE_CHANNEL"}, {Variable: "SARTOR_BROKEN_KEY", Required: true}}
	off.Descriptor.Settings = []Setting{{Variable: "SARTOR_OFF_TOKEN", Required: true}}
	env := map[string]string{"SARTOR_EXAMPLE_TOKEN": "x"}
	set := Load([]Provider{broken, example(), off}, func(name string) (string, bool) { v, ok := env[name]; return v, ok }, Deps{})

	assert.Len(t, set.All(), 3)
	c, ok := set.Get("broken")
	assert.True(t, ok)
	require.Error(t, c.Err, "it doesn't stop the others")
	_, ok = set.Get("other")
	assert.False(t, ok)
	assert.Equal(t, map[string]Instance{"example": instance{"x", "general"}}, maps.Collect(Each[Instance](set)))
	assert.Empty(t, maps.Collect(Each[Messenger](set)))
	i, ok := Find[instance](set, "example")
	assert.True(t, ok)
	assert.Equal(t, "x", i.token)
	_, ok = Find[Messenger](set, "example")
	assert.False(t, ok)
	_, ok = Find[Instance](set, "off")
	assert.False(t, ok)

	var none *Set
	assert.Empty(t, none.All())
	assert.Empty(t, maps.Collect(Each[Instance](none)))
}

func TestCanCheck(t *testing.T) {
	assert.True(t, CanCheck(instance{}))
	assert.True(t, CanCheck(passive{can: true}))
	assert.False(t, CanCheck(passive{}))
}
