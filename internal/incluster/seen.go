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

package incluster

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
)

const seenAtOnce = 200

type namespaceOf struct {
	cluster   int64
	name      string
	namespace string
}

// RecordSeen records the pauses that agents made by themselves, the stops that somebody made in a
// cluster, and when they ended there. Set records everything else.
func RecordSeen(ctx context.Context, db *database.DB) error {
	var changed []namespaceOf
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var n namespaceOf
		err := rows.Scan(&n.cluster, &n.name, &n.namespace)
		changed = append(changed, n)
		return err
	}, `SELECT c.id, c.name, o.namespace FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id
			LEFT JOIN seen_brakes s ON s.cluster_id = o.cluster_id AND s.namespace = o.namespace
		WHERE o.kind = 'AppliedResources' AND o.api_group = $1 AND o.name = $2 AND s.hash IS DISTINCT FROM o.hash LIMIT $3`,
		autoscalingv1alpha1.GroupVersion.Group, autoscalingv1alpha1.AppliedResourcesName, seenAtOnce)
	for _, n := range changed {
		err = errors.Join(err, db.InTx(ctx, func(tx pgx.Tx) error { return recordSeen(ctx, tx, n) }))
	}
	return err
}

// Place is a namespace, or a whole cluster when that is empty.
type Place struct{ Cluster, Namespace string }

// Places returns where an agent has applied something, or where changes are paused or stopped.
func Places(ctx context.Context, db *database.DB) (list []Place, err error) {
	err = db.Query(ctx, func(rows pgx.Rows) error {
		var p Place
		err := rows.Scan(&p.Cluster, &p.Namespace)
		list = append(list, p)
		return err
	}, `SELECT c.name, o.namespace FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id WHERE o.kind = 'AppliedResources' AND o.api_group = $1
			AND (COALESCE(o.content->'workloads', '{}') <> '{}' OR o.content @> '{"paused": true}' OR o.content @> '{"stopped": true}')
		UNION SELECT c.name, b.namespace FROM change_brakes b JOIN clusters c ON c.id = b.cluster_id WHERE b.brake <> 'none'`,
		autoscalingv1alpha1.GroupVersion.Group)
	return list, err
}

func recordSeen(ctx context.Context, tx pgx.Tx, n namespaceOf) error {
	// Other servers do the same.
	if _, err := tx.Exec(ctx, "INSERT INTO seen_brakes (cluster_id, namespace) VALUES ($1, $2) ON CONFLICT DO NOTHING", n.cluster, n.namespace); err != nil {
		return err
	}
	var paused, stopped bool
	var revision int64
	err := tx.QueryRow(ctx, "SELECT paused, stopped, revision FROM seen_brakes WHERE cluster_id = $1 AND namespace = $2 FOR UPDATE",
		n.cluster, n.namespace).Scan(&paused, &stopped, &revision)
	if err != nil {
		return err
	}
	var hash []byte
	var now autoscalingv1alpha1.AppliedResources
	err = tx.QueryRow(ctx, "SELECT hash, content FROM cluster_objects WHERE cluster_id = $1 AND api_group = $2 AND kind = 'AppliedResources' AND namespace = $3 AND name = $4",
		n.cluster, autoscalingv1alpha1.GroupVersion.Group, n.namespace, autoscalingv1alpha1.AppliedResourcesName).Scan(&hash, &now)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	pausedNow := now.Paused && now.PausedBy == autoscalingv1alpha1.PausedByAgent
	stoppedNow := now.Stopped && now.StoppedBy == ""
	record := func(by actor.Actor, action audit.Action, reason string) error {
		return audit.Record(ctx, tx, audit.Event{Actor: by, Action: action,
			Object:  audit.Object{Type: audit.TypeCluster, Cluster: n.name, Namespace: n.namespace, Name: n.name},
			Details: map[string]any{"reason": reason, "inCluster": true}})
	}
	agent := actor.Actor{Kind: actor.Agent, Name: n.name, Origin: actor.OriginAgent}
	sartor := actor.Actor{Kind: actor.System, Name: "sartor"}
	switch {
	case pausedNow && !paused:
		err = record(agent, audit.ChangesPause, "The agent had to undo several changes")
	// With a later revision, it was the server that ended or replaced the pause.
	case paused && !pausedNow && now.BrakeRevision <= revision:
		err = record(sartor, audit.ChangesResume, "Somebody ended the pause of the agent in the cluster")
	}
	if err != nil {
		return err
	}
	switch {
	case stoppedNow && !stopped:
		err = record(sartor, audit.ChangesStop, "Somebody stopped the changes in the cluster")
	case stopped && !stoppedNow:
		err = record(sartor, audit.ChangesResume, "Somebody ended the stop in the cluster")
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE seen_brakes SET hash = $3, paused = $4, stopped = $5, revision = $6, by_agent = $4 OR by_agent AND $7 WHERE cluster_id = $1 AND namespace = $2",
		n.cluster, n.namespace, hash, pausedNow, stoppedNow, now.BrakeRevision, now.Paused)
	return err
}

// PausedByAgent returns in which namespaces of the cluster a pause goes on that the agent began by
// itself, also when somebody has paused or stopped the changes there since.
func PausedByAgent(ctx context.Context, db *database.DB, cluster string) (namespaces []string, err error) {
	err = db.Query(ctx, func(rows pgx.Rows) error {
		var name string
		err := rows.Scan(&name)
		namespaces = append(namespaces, name)
		return err
	}, `SELECT o.namespace FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id LEFT JOIN seen_brakes s ON s.cluster_id = o.cluster_id AND s.namespace = o.namespace
		WHERE c.name = $1 AND o.kind = 'AppliedResources' AND o.api_group = $2 AND o.name = $3 AND o.content @> '{"paused": true}' AND (s.by_agent OR o.content->>'pausedBy' = $4)
		ORDER BY o.namespace`, cluster, autoscalingv1alpha1.GroupVersion.Group, autoscalingv1alpha1.AppliedResourcesName, autoscalingv1alpha1.PausedByAgent)
	return namespaces, err
}
