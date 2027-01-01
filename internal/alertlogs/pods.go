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

package alertlogs

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/util/validation"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/nodes"
)

const (
	maxPods = integration.MaxLogPods
	// maxContainers is how many containers of a pod are read.
	maxContainers = 5
	// recorded is how long before an alert something can have happened to a pod for it to
	// be one of those that matter.
	recorded = 2 * time.Hour
)

// target is what is read for an alert.
type target struct {
	pods, containers []string
	// recorded is true when the pods are those that the agent sent, not those of the alert.
	recorded bool
	// more says what is left out, because it would be too much.
	more []string
}

// targetOf finds the pods of the workload of an alert, and their containers. The names
// come from the labels of the alert, and only count if they fit the workload. When there
// is nothing to read, it returns why.
func (s *Store) targetOf(ctx context.Context, a Alert) (t target, why string, err error) {
	pods, named := inLabels(a)
	if len(pods) == 0 {
		t.recorded = true
		if pods, err = s.podsOf(ctx, a); err != nil {
			return t, "", err
		}
	}
	if len(pods) == 0 {
		why, err = s.noPods(ctx, a)
		return t, why, err
	}
	known, all, err := s.containersOf(ctx, a)
	if err != nil {
		return t, "", err
	}
	if len(all) > 0 {
		named = slices.DeleteFunc(named, func(name string) bool { return !slices.Contains(all, name) })
	}
	containers := named
	if len(containers) == 0 {
		containers = known
	}
	if n := len(pods) - maxPods; n > 0 {
		t.more, pods = append(t.more, fmt.Sprintf("Only %d of %d pods were read", maxPods, len(pods))), pods[:maxPods]
	}
	t.pods = pods
	if len(containers) == 0 {
		return t, "The alert names no container, and those of the workload aren't known", nil
	}
	if n := len(containers) - maxContainers; n > 0 {
		t.more = append(t.more, fmt.Sprintf("Only %d of %d containers were read", maxContainers, len(containers)))
		containers = containers[:maxContainers]
	}
	t.containers = containers
	return t, "", nil
}

// noPods says that no pod is known, and which flags of the agent that are off would help.
func (s *Store) noPods(ctx context.Context, a Alert) (string, error) {
	const why = "The alert names no pod, and none is known for the workload"
	if !a.agent {
		return why, nil
	}
	var records, collects bool
	err := s.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&records, &collects) },
		`SELECT EXISTS (SELECT FROM recorders WHERE cluster_id = $1 AND recording_since IS NOT NULL),
			EXISTS (SELECT FROM agents WHERE cluster_id = $1 AND collectors @> jsonb_build_array(jsonb_build_object('capability', $2::text)))`,
		a.clusterID, agentlink.CapabilityNodes)
	if err != nil {
		return "", err
	}
	var off []string
	if !records {
		off = append(off, "--record-changes")
	}
	if !collects {
		off = append(off, "--collect-nodes")
	}
	if len(off) > 0 {
		return why + ". The agent knows more with " + strings.Join(off, " or "), nil
	}
	return why, nil
}

// inLabels returns the pods and containers that the labels name.
func inLabels(a Alert) (pods, containers []string) {
	for _, labels := range a.labels {
		prefix := ""
		if labels["exported_namespace"] != "" {
			// The others are about the program that measured it.
			prefix = "exported_"
		}
		if namespace := labels[prefix+"namespace"]; namespace != "" && namespace != a.Namespace {
			continue
		}
		pod, container := labels[prefix+"pod"], labels[prefix+"container"]
		if pod != "" {
			if len(validation.IsDNS1123Subdomain(pod)) > 0 || !creates(a.Group, a.Kind, a.Name, pod) {
				continue // It is that of an exporter.
			}
			if !slices.Contains(pods, pod) {
				pods = append(pods, pod)
			}
		}
		if len(validation.IsDNS1123Label(container)) == 0 && !slices.Contains(containers, container) {
			containers = append(containers, container)
		}
	}
	return pods, containers
}

// random is what Kubernetes ends names with. It has no vowels and nothing that looks like them.
const random = `[bcdfghjklmnpqrstvwxz2456789]`

// podNames are what follows the name of a workload in that of its pods.
var podNames = map[string]*regexp.Regexp{
	"apps/Deployment":     regexp.MustCompile(`^-` + random + `{5,10}-` + random + `{5}$`),
	"argoproj.io/Rollout": regexp.MustCompile(`^-` + random + `{5,10}-` + random + `{5}$`),
	"apps/DaemonSet":      regexp.MustCompile(`^-` + random + `{5}$`),
	"apps/StatefulSet":    regexp.MustCompile(`^-\d+$`),
	"batch/Job":           regexp.MustCompile(`^(-\d+)?-` + random + `{5}$`),
	"batch/CronJob":       regexp.MustCompile(`^-\d{8,10}(-\d+)?-` + random + `{5}$`),
}

var cutPodNames = regexp.MustCompile(`^(-` + random + `{0,10}-?)?$`)

// otherPodNames are for the kinds of operators.
var otherPodNames = regexp.MustCompile(`^-[a-z0-9.-]+$`)

// longestPrefix is how much of a name is before the last random part of that of a pod.
const longestPrefix = 58

// creates tells whether a pod with this name can belong to a workload.
func creates(group, kind, name, pod string) bool {
	pattern := podNames[group+"/"+kind]
	if pattern == nil {
		pattern = otherPodNames
	}
	if rest, ok := strings.CutPrefix(pod, name); ok && pattern.MatchString(rest) {
		return true
	}
	// Kubernetes cuts what is before the last random part when it is too long.
	if len(pod) != longestPrefix+5 || kind == "StatefulSet" {
		return false
	}
	prefix := pod[:longestPrefix]
	rest, ok := strings.CutPrefix(prefix, name)
	return strings.HasPrefix(name, prefix) || ok && cutPodNames.MatchString(rest)
}

// podsOf returns the pods that agents sent for a workload, those with trouble first.
func (s *Store) podsOf(ctx context.Context, a Alert) ([]string, error) {
	var out []string
	err := s.DB.Query(ctx, func(rows pgx.Rows) error {
		var pod string
		err := rows.Scan(&pod)
		out = append(out, pod)
		return err
	}, `SELECT object_name FROM cluster_changes
		WHERE cluster_id = $1 AND object_namespace = $2 AND workload_kind = $3 AND workload_name = $4 AND workload_name <> ''
			AND workload_group = $5 AND at >= $6 AND object_group = '' AND object_kind = 'Pod'
		GROUP BY object_name ORDER BY max(at) DESC LIMIT 100`,
		a.clusterID, a.Namespace, a.Kind, a.Name, a.Group, a.started.Add(-recorded))
	if err != nil {
		return nil, err
	}
	snapshot, err := s.clusters.Nodes(ctx, a.Cluster)
	if err != nil || snapshot == nil {
		return out, err
	}
	facts, err := nodes.Decode(snapshot.Data)
	if err != nil {
		s.Log.Error(err, "Could not read the pods of a cluster", "cluster", a.Cluster)
		return out, nil
	}
	var ready, running []string
	for _, p := range facts.GetPods() {
		owner := int(p.GetOwner())
		if p.GetNamespace() != a.Namespace || owner < 1 || owner > len(facts.GetOwners()) || !owns(a, facts.GetOwners()[owner-1]) {
			continue
		}
		running = append(running, p.GetName())
		switch {
		case slices.Contains(out, p.GetName()):
		case p.GetReady():
			ready = append(ready, p.GetName())
		default:
			out = append(out, p.GetName())
		}
	}
	// Pods that are still there have more to say than those that something recorded.
	slices.SortStableFunc(out, func(x, y string) int {
		return position(running, x) - position(running, y)
	})
	if slices.ContainsFunc(out, func(pod string) bool { return slices.Contains(running, pod) }) {
		return out, nil // The others work.
	}
	// The recorded pods can be deleted, and those that work can have taken their place. They
	// can also be newer than what is known of the nodes, so both are read.
	first := min(len(out), maxPods-1)
	return slices.Concat(out[:first], ready, out[first:]), nil
}

func position(running []string, pod string) int {
	if len(running) == 0 || slices.Contains(running, pod) {
		return 0
	}
	return 1
}

func owns(a Alert, o *agentv1.PodOwner) bool {
	return o.GetWorkloadGroup() == a.Group && o.GetWorkloadKind() == a.Kind && o.GetWorkloadName() == a.Name ||
		o.GetGroup() == a.Group && o.GetKind() == a.Kind && o.GetName() == a.Name
}

// containersOf returns the containers in the template of a workload, and all with those
// that only run at the start.
func (s *Store) containersOf(ctx context.Context, a Alert) (containers, all []string, err error) {
	err = s.DB.Query(ctx, func(rows pgx.Rows) error {
		var first []string
		err := rows.Scan(&containers, &first)
		all = slices.Concat(containers, first)
		return err
	}, `SELECT `+namesSQL("containers")+`, `+namesSQL("initContainers")+` FROM (
			SELECT coalesce(content #> '{spec,jobTemplate,spec,template,spec}', content #> '{spec,template,spec}') AS pod FROM cluster_objects
			WHERE cluster_id = $1 AND api_group = $2 AND kind = $3 AND namespace = $4 AND name = $5
		) o`, a.clusterID, a.Group, a.Kind, a.Namespace, a.Name)
	return containers, all, err
}

func namesSQL(list string) string {
	return `ARRAY(SELECT c->>'name' FROM jsonb_array_elements(CASE jsonb_typeof(pod->'` + list + `') WHEN 'array' THEN pod->'` + list + `' ELSE '[]' END) c
		WHERE c->>'name' <> '')::text[]`
}
