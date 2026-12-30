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

package agentlink

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTooOld(t *testing.T) {
	for _, c := range []struct {
		server, agent, minimum string
		tooOld                 bool
	}{
		{"1.4.0", "1.4.0", "1.2", false},
		{"1.4.0", "v1.2.0-rc.1", "1.2", false},
		{"1.4.0", "1.1.99", "1.2", true},
		{"v1.4.2-3-gabcdef", "1.1.0", "1.2", true},
		{"1.4.0", "0.9.0", "1.2", true},
		{"1.4.0", "1.9.0", "1.2", false},
		{"1.1.0", "0.9.0", "0.0", false},
		{"2.1.0", "1.0.0", "1.0", false},
		{"2.1.0", "0.9.0", "1.0", true},
		{"0.1.0", "0.0.1", "0.0", false},
		{"dev", "0.0.1", "", false},
		{"1.4.0", "dev", "1.2", false},
		{"1.4.0", "", "1.2", false},
	} {
		minimum, tooOld := TooOld(c.server, c.agent)
		assert.Equal(t, c.minimum, minimum, c)
		assert.Equal(t, c.tooOld, tooOld, c)
	}
}

func TestOlder(t *testing.T) {
	for _, c := range []struct {
		agent, server string
		older, ok     bool
	}{
		{"1.4.0", "1.4.0", false, true},
		{"v1.4.0", "1.4.1", true, true},
		{"1.9.9", "1.10.0", true, true},
		{"1.5.0", "1.4.9", false, true},
		{"dev", "1.4.0", false, false},
		{"1.4.0", "dev", false, false},
		{"", "1.4.0", false, false},
	} {
		older, ok := Older(c.agent, c.server)
		assert.Equal(t, c.older, older, c)
		assert.Equal(t, c.ok, ok, c)
	}
}

func TestDigest(t *testing.T) {
	a, b := Key{Kind: "ab", Name: "c"}, Key{Kind: "a", Name: "bc"}
	var x, y Digest
	x.Toggle(a, []byte("1"))
	x.Toggle(b, []byte("1"))
	y.Toggle(b, []byte("1"))
	assert.NotEqual(t, x, y)
	y.Toggle(a, []byte("1"))
	assert.Equal(t, x, y, "the order doesn't matter")
	y.Toggle(a, []byte("1"))
	y.Toggle(a, []byte("2"))
	assert.NotEqual(t, x, y)
	y.Toggle(a, []byte("2"))
	y.Toggle(b, []byte("1"))
	assert.Zero(t, y)
	assert.Equal(t, a, KeyOf(a.Proto()))
	assert.Equal(t, "Deployment shop/web", Key{Kind: "Deployment", Namespace: "shop", Name: "web"}.String())
}
