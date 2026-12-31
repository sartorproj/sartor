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

package visible

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestScope(t *testing.T) {
	for name, test := range map[string]struct {
		scope                             Scope
		all, nowhere, inA, inB, inNothing bool
		sql                               string
		arguments                         []any
	}{
		"zero":       {nowhere: true, sql: "false"},
		"everything": {scope: Everything(), all: true, inA: true, inB: true, inNothing: true, sql: "true"},
		"a":          {scope: Exactly([]string{"a"}), inA: true, sql: "(c.name = ANY($1::text[]))", arguments: []any{[]string{"a"}}},
		"empty name": {scope: Exactly([]string{""}), nowhere: true, sql: "false"},
		"nil":        {scope: Exactly(nil), nowhere: true, sql: "false"},
	} {
		assert.Equal(t, test.all, test.scope.All(), name)
		assert.Equal(t, test.nowhere, test.scope.Nowhere(), name)
		assert.Equal(t, test.inA, test.scope.Includes("a", "x"), name)
		assert.Equal(t, test.inB, test.scope.Some("b"), name)
		assert.Equal(t, test.inNothing, test.scope.Includes("", ""), name)
		var arguments []any
		assert.Equal(t, test.sql, test.scope.SQL("c.name", "n", func(v any) string {
			arguments = append(arguments, v)
			return "$1"
		}), name)
		assert.Equal(t, test.arguments, arguments, name)
	}
}
