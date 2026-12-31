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
	"fmt"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

func TestStore_Policies(t *testing.T) {
	db := databasetest.New(t)
	s := NewStore(db)
	ctx := actor.Into(t.Context(), actor.Actor{Kind: actor.APIKey, Name: "ann"})
	body := `{"description": "d", "priority": 10, "scope": {"include": [{"clusters": ["east", "west"]}]}, "mode": "write", "preset": "balanced",
		"settings": {"strategy": "percentile", "strategyParameters": {"requestsBufferPercent": 20}, "analysisWindow": "7d"}, "guardrails": {"maxCPU": "2000m"}}`
	c := content(t, body)
	p, created, err := s.Put(ctx, access.Everything(), "shop", Condition{}, c)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, "ann", p.Revision.CreatedBy.Name)
	assert.Empty(t, changed(c, p.Content), "it is read as it was written")

	again, created, err := s.Put(ctx, access.Everything(), "shop", Condition{Revision: new(p.Revision.Number)}, content(t, body))
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, p.Revision, again.Revision)

	c.Priority, c.Mode = 11, ""
	_, _, err = s.Put(ctx, access.Everything(), "shop", Condition{}, c)
	require.ErrorIs(t, err, ErrNoRevision)
	_, _, err = s.Put(ctx, access.Everything(), "shop", Condition{New: true}, content(t, body))
	require.ErrorIs(t, err, ErrRevision)
	next, _, err := s.Put(ctx, access.Everything(), "shop", Condition{Revision: &p.Revision.Number}, c)
	require.NoError(t, err)
	assert.NotEqual(t, p.Revision.Number, next.Revision.Number)
	_, _, err = s.Put(ctx, access.Everything(), "shop", Condition{Revision: &p.Revision.Number}, c)
	require.ErrorIs(t, err, ErrRevision)
	_, _, err = s.Put(ctx, access.Everything(), "new", Condition{Revision: new(int64(1))}, content(t, `{"priority": 1}`))
	require.ErrorIs(t, err, ErrRevision)
	_, _, err = s.Put(ctx, access.Everything(), "new", Condition{}, content(t, `{"priority": 11}`))
	require.ErrorContains(t, err, `"shop"`)

	// East can see it, but it is also about west.
	east, north := access.Exactly([]string{"east"}), access.Exactly([]string{"north"})
	seen, err := s.Get(ctx, east, "shop")
	require.NoError(t, err)
	assert.Equal(t, Scope{Include: []Selector{{Clusters: []string{"east"}}}, OtherClusters: true}, seen.Scope)
	mine := content(t, `{"priority": 5, "scope": {"include": [{"clusters": ["east"]}]}}`)
	_, _, err = s.Put(ctx, east, "shop", Condition{}, mine)
	require.ErrorIs(t, err, ErrOtherClusters)
	require.ErrorIs(t, s.Delete(ctx, east, "shop", nil), ErrOtherClusters)
	_, err = s.Get(ctx, north, "shop")
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, s.Delete(ctx, north, "shop", nil), ErrNotFound)
	taken := content(t, `{"priority": 11, "scope": {"include": [{"clusters": ["north"]}]}}`)
	_, _, err = s.Put(ctx, north, "mine", Condition{}, taken)
	require.EqualError(t, err, "another policy has this priority", "it doesn't tell which")
	_, _, err = s.Replaced(ctx, north, "mine", &taken)
	require.EqualError(t, err, "another policy has this priority")
	_, _, err = s.Replaced(ctx, north, "shop", nil)
	require.ErrorIs(t, err, ErrNotFound)
	_, _, err = s.Replaced(ctx, east, "shop", nil)
	require.ErrorIs(t, err, ErrOtherClusters)
	before, after, err := s.Replaced(ctx, access.Everything(), "shop", nil)
	require.NoError(t, err)
	assert.Len(t, before, 1)
	assert.Empty(t, after)
	_, _, err = s.Put(ctx, east, "mine", Condition{}, content(t, `{"priority": 5}`))
	require.ErrorContains(t, err, "limited to some clusters")
	_, _, err = s.Put(ctx, east, "mine", Condition{}, mine)
	require.NoError(t, err)
	list, err := s.List(ctx, access.Everything())
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "shop", list[0].Name)
	list, err = s.List(ctx, north)
	require.NoError(t, err)
	assert.Empty(t, list)

	require.ErrorIs(t, s.Delete(ctx, access.Everything(), "shop", &p.Revision.Number), ErrRevision)
	require.NoError(t, s.Delete(ctx, access.Everything(), "shop", &next.Revision.Number))
	require.ErrorIs(t, s.Delete(ctx, access.Everything(), "shop", nil), ErrNotFound)

	events, err := audit.NewLog(db, "", logr.Discard()).Events(ctx, audit.Query{Scope: access.Everything(), Action: "policy.*", Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 4)
	assert.Equal(t, audit.PolicyDelete, events[0].Action)
	assert.Equal(t, []any{"mode", "priority"}, events[2].Details["changed"])
	assert.Equal(t, []audit.Change{{Field: "mode", From: "write"}, {Field: "priority", From: 10.0, To: 11.0}}, events[2].Changes)
	assert.Empty(t, events[3].Changes, "a new one has all of it in the policy")
}

func TestStore_AtOnce(t *testing.T) {
	s := NewStore(databasetest.New(t))
	c := content(t, `{"priority": 1}`)
	errs := make([]error, 8)
	var wait sync.WaitGroup
	for i := range errs {
		wait.Go(func() { _, _, errs[i] = s.Put(t.Context(), access.Everything(), fmt.Sprintf("p%d", i), Condition{}, c) })
	}
	wait.Wait()
	taken := 0
	for _, err := range errs {
		if err != nil {
			require.ErrorAs(t, err, new(*PriorityTakenError))
			taken++
		}
	}
	assert.Equal(t, 7, taken)
}

func TestStore_Overrides(t *testing.T) {
	db := databasetest.New(t)
	s := NewStore(db)
	ctx := t.Context()
	var c OverrideContent
	require.NoError(t, json.Unmarshal([]byte(`{"reason": "r", "paused": true, "settings": {"minChangePercent": 5}, "writeBack":
		{"repository": "a", "path": "b", "type": "raw"}}`), &c))
	o, created, err := s.PutOverride(ctx, web, Condition{}, c)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, web, o.Workload)
	assert.Empty(t, changed(c, o.OverrideContent))
	again, created, err := s.PutOverride(ctx, web, Condition{}, c)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, o.Revision, again.Revision)
	c.WriteBack = nil
	_, _, err = s.PutOverride(ctx, web, Condition{}, c)
	require.ErrorIs(t, err, ErrNoRevision)
	_, _, err = s.PutOverride(ctx, web, Condition{New: true}, c)
	require.ErrorIs(t, err, ErrRevision)
	next, _, err := s.PutOverride(ctx, web, Condition{Revision: &o.Revision.Number}, c)
	require.NoError(t, err)
	assert.Nil(t, next.WriteBack)
	_, _, err = s.PutOverride(ctx, web, Condition{Revision: &o.Revision.Number}, c)
	require.ErrorIs(t, err, ErrRevision)

	other := web
	other.Cluster, other.Component = "west", "api"
	_, _, err = s.PutOverride(ctx, other, Condition{}, OverrideContent{})
	require.NoError(t, err)
	list, err := s.Overrides(ctx, OverrideQuery{Scope: access.Everything(), Limit: 1})
	require.NoError(t, err)
	require.Len(t, list, 1)
	list, err = s.Overrides(ctx, OverrideQuery{Scope: access.Everything(), After: &list[0].Workload})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, other, list[0].Workload)
	list, err = s.Overrides(ctx, OverrideQuery{Scope: access.In(access.Place{Clusters: []string{"east"}, Namespaces: []string{"shop-eu"}}), Kind: new("Deployment"), Name: new("web")})
	require.NoError(t, err)
	require.Len(t, list, 1)

	require.ErrorIs(t, s.DeleteOverride(ctx, web, &o.Revision.Number), ErrRevision)
	require.NoError(t, s.DeleteOverride(ctx, web, nil))
	require.ErrorIs(t, s.DeleteOverride(ctx, web, nil), ErrOverrideNotFound)
	_, err = s.Override(ctx, web)
	require.ErrorIs(t, err, ErrOverrideNotFound)
	events, err := audit.NewLog(db, "", logr.Discard()).Events(ctx, audit.Query{Scope: access.Exactly([]string{"east"}), Action: "override.*", Limit: 10})
	require.NoError(t, err)
	require.Len(t, events, 3)
	assert.Equal(t, []audit.Change{
		{Field: "writeBack.path", From: "b"}, {Field: "writeBack.repository", From: "a"}, {Field: "writeBack.type", From: "raw"},
	}, events[1].Changes)
}
