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

package access

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database/databasetest"
)

func TestScope_Includes(t *testing.T) {
	shop := In(Place{Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	for name, tt := range map[string]struct {
		scope              Scope
		cluster, namespace string
		included, some     bool
	}{
		"the zero value":           {Scope{}, "east", "shop", false, false},
		"everything":               {Everything(), "", "", true, true},
		"its namespace":            {shop, "east", "shop", true, true},
		"another namespace":        {shop, "east", "pay", false, true},
		"the same one elsewhere":   {shop, "west", "shop", false, false},
		"the whole cluster":        {shop, "east", "", false, true},
		"no cluster":               {shop, "", "shop", false, false},
		"nothing":                  {shop, "", "", false, false},
		"a pattern":                {In(Place{Clusters: []string{"e*"}, Namespaces: []string{"*-eu"}}), "east", "shop-eu", true, true},
		"any name isn't no name":   {In(Place{Clusters: []string{"*"}, Namespaces: []string{"*"}}), "east", "", false, true},
		"any cluster isn't none":   {In(Place{Clusters: []string{"*"}}), "", "shop", false, false},
		"a namespace everywhere":   {In(Place{Namespaces: []string{"shop"}}), "west", "shop", true, true},
		"places aren't mixed":      {In(Place{Clusters: []string{"a"}, Namespaces: []string{"x"}}, Place{Clusters: []string{"b"}, Namespaces: []string{"y"}}), "a", "y", false, true},
		"an empty name":            {In(Place{Clusters: []string{""}}), "", "", false, false},
		"empty lists":              {In(Place{Clusters: []string{}}, Place{Namespaces: []string{}}), "east", "shop", false, false},
		"exact names":              {Exactly([]string{"*", "east"}), "west", "", false, false},
		"no exact names":           {Exactly(nil), "east", "", false, false},
		"a pattern in a pattern":   {In(Place{Clusters: []string{"e*"}}), "ea*", "", true, true},
		"a wider pattern":          {In(Place{Clusters: []string{"ea*"}}), "e*", "", false, false},
		"everything is a wildcard": {In(Place{Clusters: []string{"*"}}), "*", "", true, true},
	} {
		assert.Equal(t, tt.included, tt.scope.Includes(tt.cluster, tt.namespace), name)
		assert.Equal(t, tt.some, tt.scope.Some(tt.cluster), name)
	}
	assert.True(t, shop.Or(Everything()).All())
	assert.False(t, In(Place{Clusters: []string{"*"}}).All())
	assert.False(t, shop.Whole())
}

func TestScope_Narrow(t *testing.T) {
	scope := In(Place{Clusters: []string{"e*"}, Namespaces: []string{"shop"}}, Place{Clusters: []string{"west"}})
	for name, tt := range map[string]struct {
		clusters, namespaces []string
		want                 []Place
	}{
		"all":                {nil, nil, scope.Places()},
		"a cluster":          {[]string{"east"}, nil, []Place{{[]string{"east"}, []string{"shop"}}}},
		"a namespace":        {nil, []string{"pay"}, []Place{{[]string{"west"}, []string{"pay"}}}},
		"outside":            {[]string{"east"}, []string{"pay"}, nil},
		"patterns are names": {[]string{"*"}, nil, nil},
		"empty names":        {[]string{""}, []string{""}, nil},
		"empty lists":        {[]string{}, nil, nil},
	} {
		assert.Equal(t, tt.want, scope.Narrow(tt.clusters, tt.namespaces).Places(), name)
	}
}

func TestScope_Product(t *testing.T) {
	known := func() []string { return []string{"east", "west", "north"} }
	place := func(clusters, namespaces string) Place {
		list := func(s string) []string {
			if s == "" {
				return nil
			}
			return strings.Split(s, ",")
		}
		return Place{list(clusters), list(namespaces)}
	}
	for name, tt := range map[string]struct {
		scope                Scope
		clusters, namespaces []string
		ok                   bool
	}{
		"nowhere":              {Scope{}, []string{}, nil, true},
		"everything":           {Everything().Or(Exactly([]string{"a"})), nil, nil, true},
		"clusters":             {In(place("b,a", "")), []string{"a", "b"}, nil, true},
		"the same namespaces":  {In(place("a", "x,y"), place("b", "y"), place("b", "x")), []string{"a", "b"}, []string{"x", "y"}, true},
		"other namespaces":     {In(place("a", "x"), place("b", "y")), nil, nil, false},
		"one is whole":         {In(place("a", "x"), place("b", "")), nil, nil, false},
		"whole after all":      {In(place("a", "x"), place("a", "")), []string{"a"}, nil, true},
		"clusters by pattern":  {In(place("*st", "x")), []string{"east", "west"}, []string{"x"}, true},
		"namespaces by one":    {In(place("a", "x*")), nil, nil, false},
		"everywhere":           {In(place("", "y,x")), nil, []string{"x", "y"}, true},
		"everywhere and there": {In(place("", "x"), place("east", "y")), nil, nil, false},
	} {
		clusters, namespaces, ok := tt.scope.Product(known)
		assert.Equal(t, tt.ok, ok, name)
		if ok {
			assert.Equal(t, tt.clusters, clusters, name)
			assert.Equal(t, tt.namespaces, namespaces, name)
		}
	}
}

func TestOverlap(t *testing.T) {
	for pair, want := range map[[2]string]bool{
		{"a", "a"}: true, {"a", "b"}: false, {"a*", "ab"}: true, {"a*", "*b"}: true, {"a*c", "ab*"}: true, {"a*", "b*"}: false,
		{"*a*", "b"}: false, {"*", ""}: true, {"", ""}: true, {"a", ""}: false, {"**", "x"}: true, {"ab*b", "ab"}: false, {"*-eu", "shop-*"}: true,
	} {
		assert.Equal(t, want, Overlap(pair[0], pair[1]), pair)
		assert.Equal(t, want, Overlap(pair[1], pair[0]), pair)
	}
}

// TestScope_SQL compares the condition with Includes, also for names that mean something
// to LIKE.
func TestScope_SQL(t *testing.T) {
	db := databasetest.New(t)
	names := []string{"", "a", "ab", "a_b", "axb", `a\b`, "a%", "*", "a*", "b"}
	lists := [][]string{nil, {"a"}, {"a*"}, {"*"}, {"a_*"}, {`a\*`}, {"*%", "b"}, {"*b", "a"}}
	scopes := append(make([]Scope, 0, 2+2*len(lists)*len(lists)), Scope{}, Everything())
	for _, clusters := range lists {
		for _, namespaces := range lists {
			scopes = append(scopes, In(Place{clusters, namespaces}), In(Place{clusters, nil}, Place{[]string{"b"}, namespaces}))
		}
	}
	for _, scope := range scopes {
		var want, got []string
		for _, c := range names {
			for _, n := range names {
				if scope.Includes(c, n) {
					want = append(want, c+"/"+n)
				}
			}
		}
		args := []any{names}
		where := scope.SQL("c", "n", func(arg any) string {
			args = append(args, arg)
			return fmt.Sprintf("$%d", len(args))
		})
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error {
			var c, n string
			err := rows.Scan(&c, &n)
			got = append(got, c+"/"+n)
			return err
		}, "SELECT c, n FROM unnest($1::text[]) c, unnest($1::text[]) n WHERE "+where, args...))
		slices.Sort(want)
		slices.Sort(got)
		assert.Equal(t, want, got, "%v", scope)
	}
}

func TestReadLogs(t *testing.T) {
	for role, may := range map[Role]bool{Viewer: false, Operator: true, Approver: true, Admin: true, "other": false} {
		assert.Equal(t, may, role.May(ReadLogs), role)
	}
}

// Approvers read the logs of alerts, but only who may write proposes fixes.
func TestV2_FixesOfAlerts(t *testing.T) {
	assert.True(t, Approver.May(V2["GetAlertLogs"].Action))
	for role, may := range map[Role]bool{Viewer: false, Approver: false, Operator: true, Admin: true, "other": false} {
		assert.Equal(t, may, role.May(V2["ProposeAlertFix"].Action), role)
	}
}
