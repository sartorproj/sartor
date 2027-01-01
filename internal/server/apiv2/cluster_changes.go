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

package apiv2

import (
	"context"
	"time"

	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/database"
)

// recordedByDefault is how far back changes are listed without since.
const recordedByDefault = 24 * time.Hour

// changesPage is where the next page begins. It has the time of the first page, because
// both ends can come from it.
type changesPage struct {
	clusterchanges.Position
	Now time.Time `json:"now"`
}

func (h *handler) ListClusterChanges(ctx context.Context, r ListClusterChangesRequestObject) (ListClusterChangesResponseObject, error) {
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("cluster-changes", p)
	last, err := decodePageToken[changesPage](token, query)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	q := clusterchanges.Query{
		Namespace: value(p.Namespace, ""), Name: value(p.Name, ""),
		Before: now, Limit: size + 1, // One more tells whether there is another page.
	}
	if last != nil {
		q.Before, q.After = last.Now, &last.Position
	}
	first := q.Before
	q.Before = value(p.Before, q.Before)
	q.Since = value(p.Since, q.Before.Add(-recordedByDefault))
	if !q.Since.Before(q.Before) {
		return nil, invalid("since has to be before the parameter before")
	}
	if q.Scope, err = scopeOf(ctx, p.Cluster, nil); err != nil {
		return nil, err
	}
	if len(value(p.Cluster, nil)) > 0 {
		q.Clusters = *p.Cluster
	}
	if p.Kind != nil {
		kind := parseKind(*p.Kind)
		q.Kind, q.Group = kind.kind, kind.group
	}
	for _, t := range value(p.Type, nil) {
		q.Types = append(q.Types, clusterchanges.Kind(t))
	}
	if h.Database == nil {
		return nil, needsDatabase("Recorded changes of the clusters")
	}
	var changes []clusterchanges.Change
	var gaps []clusterchanges.Gap
	// What an agent sends in between could be missing in both.
	err = h.Database.InSnapshot(ctx, func(db database.Reader) (err error) {
		if changes, err = clusterchanges.List(ctx, db, q); err != nil {
			return err
		}
		gaps, err = clusterchanges.Gaps(ctx, db, q, h.Cluster, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	list := ListClusterChanges200JSONResponse{Items: []ClusterChange{}, Gaps: []RecorderGap{}}
	if len(changes) > size {
		changes = changes[:size]
		end := changes[size-1].Position
		end.At = end.At.UTC()
		if list.NextPageToken, err = encodePageToken(query, changesPage{end, first}); err != nil {
			return nil, err
		}
	}
	for i := range changes {
		list.Items = append(list.Items, clusterChangeOf(&changes[i]))
	}
	for _, g := range gaps {
		list.Gaps = append(list.Gaps, recorderGapOf(g))
	}
	return list, nil
}

func recorderGapOf(g clusterchanges.Gap) RecorderGap {
	gap := RecorderGap{Cluster: g.Cluster, From: g.From, To: g.To, Reason: string(g.Reason)}
	if g.Dropped > 0 {
		gap.Dropped = &g.Dropped
	}
	if len(g.Kinds) > 0 {
		types := make([]ClusterChangeType, 0, len(g.Kinds))
		for _, k := range g.Kinds {
			types = append(types, ClusterChangeType(k))
		}
		gap.Types = &types
	}
	return gap
}

func clusterChangeOf(c *clusterchanges.Change) ClusterChange {
	out := ClusterChange{
		ID: c.ChangeID, At: c.At.UTC(), Cluster: c.Cluster, Type: ClusterChangeType(c.Kind), Count: c.Count,
		Object: ChangedObject{
			Group: optional(c.Object.Group), Kind: c.Object.Kind, Namespace: optional(c.Object.Namespace), Name: c.Object.Name,
		},
		Reason: optional(c.Reason), Message: optional(c.Message), Manager: optional(c.Manager), Revision: optional(c.Revision),
		Backfilled: optional(c.Backfilled),
	}
	if w := c.Workload; w.Kind != "" {
		out.Workload = &WorkloadIdentity{Cluster: c.Cluster, Namespace: w.Namespace, Kind: w.Kind, Group: w.Group, Name: w.Name}
	}
	if len(c.Fields) > 0 {
		fields := make([]ChangedField, 0, len(c.Fields))
		for _, f := range c.Fields {
			fields = append(fields, ChangedField{Path: f.Path, Before: f.Before, After: f.After, Withheld: optional(f.Withheld)})
		}
		out.Fields = &fields
	}
	return out
}
