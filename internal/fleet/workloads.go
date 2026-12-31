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

package fleet

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const groupApps = "apps"

// Workload is one that an agent sent, with a Tailoring or without.
type Workload struct {
	ID autoscalingv1alpha1.TargetIdentity
	// Version is that of its API group.
	Version string
	// Annotations are its own, and NamespaceAnnotations those of its namespace.
	Annotations, NamespaceAnnotations map[string]string
}

// WorkloadFilter selects workloads in Scope. Any other empty field selects all.
type WorkloadFilter struct {
	Scope           access.Scope
	Namespace, Name string
}

// Workloads returns what can be sized in the clusters with an agent, each component on
// its own. It leaves out what another one of them has created, such as the
// Deployment of an operator. kinds can be nil.
func Workloads(ctx context.Context, db *database.DB, kinds *targetkind.Registry, f WorkloadFilter) (list []Workload, err error) {
	groups, names := []string{groupApps, groupApps, groupApps}, []string{"Deployment", "StatefulSet", "DaemonSet"}
	if kinds != nil {
		for _, d := range kinds.Definitions() {
			groups, names = append(groups, d.Group), append(names, d.Kind.Kind)
		}
	}
	args := []any{groupApps, groups, names, f.Namespace, f.Name}
	where := f.Scope.SQL("c.name", "o.namespace", func(arg any) string {
		args = append(args, arg)
		return fmt.Sprintf("$%d", len(args))
	})
	err = db.Query(ctx, func(rows pgx.Rows) error {
		var w Workload
		var annotations, ofNamespace, owners, content []byte
		id := &w.ID
		if err := rows.Scan(&id.Cluster, &id.Group, &id.Kind, &id.Namespace, &id.Name, &w.Version, &annotations, &ofNamespace, &owners, &content); err != nil {
			return err
		}
		var references []metav1.OwnerReference
		for data, into := range map[*[]byte]any{&annotations: &w.Annotations, &ofNamespace: &w.NamespaceAnnotations, &owners: &references} {
			if *data == nil {
				continue
			}
			if err := json.Unmarshal(*data, into); err != nil {
				return err
			}
		}
		if created(kinds, references) {
			return nil
		}
		if content == nil {
			list = append(list, w)
			return nil
		}
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(content, obj); err != nil {
			return err
		}
		d := kinds.Lookup(schema.GroupKind{Group: id.Group, Kind: id.Kind})
		views, err := d.View(obj)
		if err != nil {
			return nil // The analysis says so. One of them must not hide the others.
		}
		for _, v := range views {
			if d.NeedsComponent() {
				w.ID.Component = v.Name
			}
			list = append(list, w)
		}
		return nil
	}, `SELECT c.name, o.api_group, o.kind, o.namespace, o.name, o.version, o.content->'metadata'->'annotations',
			n.content->'metadata'->'annotations', o.content->'metadata'->'ownerReferences',
			CASE WHEN o.api_group = $1 AND o.kind IN ('Deployment', 'StatefulSet', 'DaemonSet') THEN NULL ELSE o.content END
		FROM cluster_objects o JOIN clusters c ON c.id = o.cluster_id JOIN agents a ON a.cluster_id = o.cluster_id
			LEFT JOIN cluster_objects n ON n.cluster_id = o.cluster_id AND n.api_group = '' AND n.kind = 'Namespace' AND n.name = o.namespace
		WHERE a.snapshot_at IS NOT NULL AND (o.api_group, o.kind) IN (SELECT * FROM unnest($2::text[], $3::text[]))
			AND ($4 = '' OR o.namespace = $4) AND ($5 = '' OR o.name = $5) AND `+where+" ORDER BY 1, 4, 3, 5, 2", args...)
	return list, err
}

// created tells whether the owner is sized instead.
func created(kinds *targetkind.Registry, owners []metav1.OwnerReference) bool {
	for _, o := range owners {
		if o.Controller == nil || !*o.Controller {
			continue
		}
		group, err := schema.ParseGroupVersion(o.APIVersion)
		if err != nil {
			continue
		}
		if group.Group == groupApps && targetkind.Builtin(o.Kind) || kinds != nil && kinds.Lookup(group.WithKind(o.Kind).GroupKind()) != nil {
			return true
		}
	}
	return false
}
