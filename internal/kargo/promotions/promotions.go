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
// Package promotions reads what the agents have sent about Kargo, and finds the
// workloads that its stages change.
package promotions

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/kargo"
)

// Freight is what a stage gets.
type Freight struct {
	Name   string `json:"name"`
	Images []struct {
		Repository string `json:"repoURL"`
		Tag        string `json:"tag"`
		Digest     string `json:"digest"`
	} `json:"images"`
	Commits []struct {
		Repository string `json:"repoURL"`
		ID         string `json:"id"`
		Tag        string `json:"tag"`
		Branch     string `json:"branch"`
	} `json:"commits"`
	Charts []struct {
		Repository string `json:"repoURL"`
		Name       string `json:"name"`
		Version    string `json:"version"`
	} `json:"charts"`
}

// Key names a stage. Cluster is the one that Kargo runs in.
type Key struct{ Cluster, Project, Stage string }

// Changes are what the steps of a stage or promotion change.
type Changes struct {
	Findings kargo.Findings
	// Workloads are those that Kargo changes, as far as Sartor can tell. Show sets them.
	Workloads []history.Workload
	// Whole is true for somebody who may see everything that Findings are about, which
	// can be more than Workloads. Show sets it.
	Whole bool
	// Readable is true for somebody who may read the message of Kargo. It is free text,
	// so only who sees everything may see all that it can name. Show sets it.
	Readable bool
	// Missing is true if Workloads can lack some. Show sets it.
	Missing bool
}

// Promotion is one of Kargo.
type Promotion struct {
	Key
	Changes
	// Message is from Kargo, unless Waits is true.
	Name, Phase, Message  string
	Waits                 bool
	Freight               *Freight
	CreatedAt             time.Time
	StartedAt, FinishedAt *time.Time
}

// ID is unique among all clusters.
func (p *Promotion) ID() string { return p.Cluster + "/" + p.Project + "/" + p.Name }

// Stage is one of Kargo.
type Stage struct {
	Key
	Health  string
	Freight *Freight
	// Last is the last promotion that ended, and Current the one that runs.
	Last, Current *Promotion
	Changes
}

// content is what an agent sends of a Stage or a Promotion.
type content struct {
	Metadata struct {
		CreationTimestamp time.Time `json:"creationTimestamp"`
	} `json:"metadata"`
	Spec struct {
		Stage   string `json:"stage"`
		Freight string `json:"freight"`
	} `json:"spec"`
	Status struct {
		Phase      string     `json:"phase"`
		Message    string     `json:"message"`
		StartedAt  *time.Time `json:"startedAt"`
		FinishedAt *time.Time `json:"finishedAt"`
		Freight    []Freight  `json:"freight"`
		Health     struct {
			Status string `json:"status"`
		} `json:"health"`
	} `json:"status"`
	Findings kargo.Findings `json:"findings"`
	WaitsFor string         `json:"waitsFor"`
}

func (c *content) promotion(cluster, project, name string) *Promotion {
	p := &Promotion{
		Key: Key{Cluster: cluster, Project: project, Stage: c.Spec.Stage}, Name: name, Phase: c.Status.Phase, Message: c.Status.Message,
		CreatedAt: c.Metadata.CreationTimestamp.UTC(), StartedAt: c.Status.StartedAt, FinishedAt: c.Status.FinishedAt,
		Changes: Changes{Findings: c.Findings},
	}
	// Kargo sets it when it first looks at the promotion.
	p.Phase = cmp.Or(p.Phase, "Pending")
	if p.Message == "" && c.WaitsFor == kargo.WaitsForPullRequest {
		p.Message, p.Waits = "Waits until its pull request is merged", true
	}
	if len(c.Status.Freight) > 0 {
		p.Freight = &c.Status.Freight[0]
	} else if c.Spec.Freight != "" {
		p.Freight = &Freight{Name: c.Spec.Freight}
	}
	return p
}

// together returns all that is in a stage, which gets it from several warehouses.
func together(list []Freight, promoted string) *Freight {
	if len(list) == 0 {
		return nil
	}
	var out Freight
	for _, f := range list {
		if out.Name == "" || f.Name == promoted {
			out.Name = f.Name
		}
		out.Images, out.Commits, out.Charts = append(out.Images, f.Images...), append(out.Commits, f.Commits...), append(out.Charts, f.Charts...)
	}
	return &out
}

// Stages returns the stages in all clusters, without their workloads.
func Stages(ctx context.Context, db *database.DB) ([]Stage, error) {
	var stages []Stage
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var s Stage
		var raw, last, current []byte
		var lastName, currentName *string
		if err := rows.Scan(&s.Cluster, &s.Project, &s.Stage, &raw, &lastName, &last, &currentName, &current); err != nil {
			return err
		}
		var c content
		if err := json.Unmarshal(raw, &c); err != nil {
			return fmt.Errorf("the stage %s/%s in %s: %w", s.Project, s.Stage, s.Cluster, err)
		}
		s.Health, s.Findings = c.Status.Health.Status, c.Findings
		for _, p := range []struct {
			name *string
			raw  []byte
			to   **Promotion
		}{{lastName, last, &s.Last}, {currentName, current, &s.Current}} {
			if p.name == nil {
				continue // Kargo removed it, or the agent is about to send it.
			}
			var c content
			if err := json.Unmarshal(p.raw, &c); err != nil {
				return fmt.Errorf("the promotion %s/%s in %s: %w", s.Project, *p.name, s.Cluster, err)
			}
			*p.to = c.promotion(s.Cluster, s.Project, *p.name)
			// Only promotions have the steps of a task.
			if f := (*p.to).Findings; s.Findings.Tasks {
				s.Findings.Writes = append(s.Findings.Writes, f.Writes...)
				s.Findings.Applications = append(s.Findings.Applications, f.Applications...)
				s.Findings.MoreWrites = s.Findings.MoreWrites || f.MoreWrites
				s.Findings.MoreApplications = s.Findings.MoreApplications || f.MoreApplications
			}
		}
		s.Findings.Compact()
		promoted := ""
		if s.Last != nil && s.Last.Freight != nil {
			promoted = s.Last.Freight.Name
		}
		s.Freight = together(c.Status.Freight, promoted)
		stages = append(stages, s)
		return nil
	}, `SELECT c.name, s.namespace, s.name, s.content, last.name, last.content, current.name, current.content
		FROM cluster_objects s JOIN clusters c ON c.id = s.cluster_id
			LEFT JOIN cluster_objects last ON last.cluster_id = s.cluster_id AND last.api_group = s.api_group AND last.kind = $3
				AND last.namespace = s.namespace AND last.name = s.content->'status'->'lastPromotion'->>'name'
			LEFT JOIN cluster_objects current ON current.cluster_id = s.cluster_id AND current.api_group = s.api_group AND current.kind = $3
				AND current.namespace = s.namespace AND current.name = s.content->'status'->'currentPromotion'->>'name'
		WHERE s.api_group = $1 AND s.kind = $2`, kargo.Group, kargo.KindStage, kargo.KindPromotion)
	if err != nil {
		return nil, fmt.Errorf("reading the stages of Kargo: %w", err)
	}
	return stages, nil
}

// Position is that of a promotion in a list, which has the newest first.
type Position struct {
	CreatedAt time.Time `json:"t"`
	ID        string    `json:"i"`
}

// Query selects promotions.
type Query struct {
	// Projects tells which ones are looked at. A project is a namespace. Nil is for all.
	Projects func(cluster, project string) bool
	// Keep tells which ones are wanted, and can change them. Nil is for all.
	Keep          func(*Promotion) bool
	Since, Before *time.Time
	After         *Position
	Limit         int
}

// batch is how many promotions are read at once when only some of them are wanted.
const batch = 1000

// List returns promotions, newest first.
func List(ctx context.Context, db *database.DB, q Query) ([]Promotion, error) {
	size := q.Limit
	if q.Keep != nil {
		size = max(size, batch)
	}
	var in *projects
	if q.Projects != nil {
		var err error
		if in, err = projectsOf(ctx, db, q.Projects); err != nil || len(in.clusters) == 0 {
			return nil, err
		}
	}
	var out []Promotion
	for {
		found, err := read(ctx, db, q, in, size)
		if err != nil {
			return nil, err
		}
		for i := range found {
			if p := &found[i]; q.Keep == nil || q.Keep(p) {
				if out = append(out, *p); len(out) == q.Limit {
					return out, nil
				}
			}
		}
		if len(found) < size {
			return out, nil
		}
		last := &found[len(found)-1]
		q.After = &Position{CreatedAt: last.CreatedAt, ID: last.ID()}
	}
}

// projects are pairs of a cluster and a project.
type projects struct{ clusters, names []string }

// projectsOf returns the wanted projects that have promotions.
func projectsOf(ctx context.Context, db *database.DB, wanted func(cluster, project string) bool) (*projects, error) {
	out := &projects{}
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var cluster, name string
		if err := rows.Scan(&cluster, &name); err != nil {
			return err
		}
		if wanted(cluster, name) {
			out.clusters, out.names = append(out.clusters, cluster), append(out.names, name)
		}
		return nil
	}, `SELECT DISTINCT c.name, o.namespace FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id
		WHERE o.api_group = $1 AND o.kind = $2`, kargo.Group, kargo.KindPromotion)
	if err != nil {
		return nil, fmt.Errorf("reading the projects of Kargo: %w", err)
	}
	return out, nil
}

// read returns the next promotions, of all projects if in is nil.
func read(ctx context.Context, db *database.DB, q Query, in *projects, size int) ([]Promotion, error) {
	if in == nil {
		in = &projects{}
	}
	var after *time.Time
	id := ""
	if q.After != nil {
		after, id = &q.After.CreatedAt, q.After.ID
	}
	var out []Promotion
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var cluster, project, name string
		var raw []byte
		if err := rows.Scan(&cluster, &project, &name, &raw); err != nil {
			return err
		}
		var c content
		if err := json.Unmarshal(raw, &c); err != nil {
			return fmt.Errorf("the promotion %s/%s in %s: %w", project, name, cluster, err)
		}
		out = append(out, *c.promotion(cluster, project, name))
		return nil
	}, `SELECT cluster, project, name, content FROM (
			SELECT c.name AS cluster, o.namespace AS project, o.name, o.content, c.name || '/' || o.namespace || '/' || o.name AS id,
				(o.content->'metadata'->>'creationTimestamp')::timestamptz AS created
			FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id WHERE o.api_group = $1 AND o.kind = $2
				AND ($8::text[] IS NULL OR (c.name, o.namespace) IN (SELECT * FROM unnest($8::text[], $9::text[])))
		) p
		WHERE ($3::timestamptz IS NULL OR created >= $3) AND ($4::timestamptz IS NULL OR created < $4)
			AND ($5::timestamptz IS NULL OR created < $5 OR (created = $5 AND id COLLATE "C" > $6))
		ORDER BY created DESC, id COLLATE "C" LIMIT $7`,
		kargo.Group, kargo.KindPromotion, q.Since, q.Before, after, id, size, in.clusters, in.names)
	if err != nil {
		return nil, fmt.Errorf("reading the promotions of Kargo: %w", err)
	}
	return out, nil
}
