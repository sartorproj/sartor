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
package alerts

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/snapshot"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	groupApps  = "apps"
	groupBatch = "batch"

	kindDeployment  = "Deployment"
	kindStatefulSet = "StatefulSet"
	kindDaemonSet   = "DaemonSet"
	kindReplicaSet  = "ReplicaSet"
	kindJob         = "Job"
	kindCronJob     = "CronJob"
)

// Why alerts have no workload and never get one.
const (
	unmatchedRestricted = "The service doesn't say what it is about, because not everybody may see it"
	unmatchedWatchdog   = "It is about the alerts themselves"
)

// place is what a signal is about, as far as it is known.
type place struct {
	cluster   *int64
	name      string // that of the cluster
	workload  targetkind.Ref
	unmatched string
}

// workloadLabels are those with the name of a workload. The first one that is there
// counts, also when there is no such workload: another one would be a guess.
var workloadLabels = []struct{ label, group, kind string }{
	{"deployment", groupApps, kindDeployment},
	{"statefulset", groupApps, kindStatefulSet},
	{"daemonset", groupApps, kindDaemonSet},
	{"cronjob", groupBatch, kindCronJob},
	{"job_name", groupBatch, kindJob},
}

const (
	labelNamespace = "namespace"
	labelPod       = "pod"
	labelContainer = "container"
	labelJob       = "job"
	// exported is before the labels of what is measured when the exporter has the same.
	exported = "exported_"
)

// subjectLabels are all that subjectOf looks at.
var subjectLabels = func() []string {
	list := make([]string, 0, 7+len(workloadLabels))
	list = append(list, labelJob)
	for _, name := range []string{labelNamespace, labelPod, labelContainer} {
		list = append(list, name, exported+name)
	}
	for _, l := range workloadLabels {
		list = append(list, l.label)
	}
	return list
}()

// exporters are programs that measure others. Their own pod says nothing about those.
var exporters = []string{"kube-state-metrics", "node-exporter"}

// subject is what the labels say about the workload.
type subject struct {
	namespace string
	// label is the one that counts, and value what it says.
	label, value string
}

func subjectOf(labels map[string]string) subject {
	get := func(name string) string { return labels[name] }
	if labels[exported+labelNamespace] != "" {
		// The others without the prefix are about the exporter.
		get = func(name string) string {
			switch name {
			case labelNamespace, labelPod, labelContainer:
				return labels[exported+name]
			}
			return labels[name]
		}
	}
	s := subject{namespace: get(labelNamespace)}
	for _, l := range workloadLabels {
		if v := get(l.label); v != "" {
			s.label, s.value = l.label, v
			return s
		}
	}
	for _, exporter := range exporters {
		if labels[exported+labelNamespace] == "" && strings.Contains(labels[labelJob], exporter) &&
			(strings.Contains(get(labelPod), exporter) || get(labelPod) == "" && strings.Contains(get(labelContainer), exporter)) {
			return subject{}
		}
	}
	for _, name := range []string{labelPod, labelContainer} {
		if v := get(name); v != "" {
			s.label, s.value = name, v
			return s
		}
	}
	return s
}

func (s subject) String() string {
	var parts []string
	if s.namespace != "" {
		parts = append(parts, labelNamespace+"="+s.namespace)
	}
	if s.label != "" {
		parts = append(parts, s.label+"="+s.value)
	}
	return shorten(strings.Join(parts, ", "), maxTitle)
}

// maxCandidates is how many objects a signal can be about before their owners are known.
// With more, looking at only some of them could find one workload where there are several.
const maxCandidates = 100

// matcher finds out what the signals of one delivery are about.
type matcher struct {
	*Alerts

	clusters   map[string]*known
	namespaces map[string][]targetkind.Ref
	found      map[string]place

	// The cluster of alerts that don't name one, and the setting it is from.
	defaultCluster, defaultSetting string
}

// known is a cluster.
type known struct {
	id int64
	// objects is nil for a cluster without an agent.
	objects *snapshot.Reader
	// waiting is true until the agent has sent everything.
	waiting bool
}

// matcherFor returns a matcher that knows the settings of a receiver.
func (a *Alerts) matcherFor(receiver string) *matcher {
	m := a.newMatcher()
	if door := a.doors[receiver]; door != nil {
		if p, ok := door.receiver.(Placer); ok {
			m.defaultCluster, m.defaultSetting = p.DefaultCluster()
		}
	}
	return m
}

func (a *Alerts) newMatcher() *matcher {
	return &matcher{Alerts: a, clusters: map[string]*known{}, namespaces: map[string][]targetkind.Ref{}, found: map[string]place{}}
}

// match returns what a signal is about. An error is one of the database.
func (m *matcher) match(ctx context.Context, s integration.Signal) (place, error) {
	switch {
	case s.Restricted:
		return place{unmatched: unmatchedRestricted}, nil
	case s.Cluster == "":
		return place{unmatched: "The alert doesn't say which cluster it is from"}, nil
	}
	cluster, err := m.cluster(ctx, s.Cluster)
	if err != nil {
		return place{}, err
	}
	if cluster == nil && s.Cluster == m.defaultCluster {
		return place{unmatched: fmt.Sprintf("Sartor has no cluster %q, which %s names", shorten(s.Cluster, maxTitle), m.defaultSetting)}, nil
	}
	if cluster == nil {
		return place{unmatched: fmt.Sprintf("Sartor has no cluster %q", shorten(s.Cluster, maxTitle))}, nil
	}
	subject := subjectOf(s.Labels)
	key := fmt.Sprintf("%q %q %q %q", s.Cluster, subject.namespace, subject.label, subject.value)
	if p, ok := m.found[key]; ok {
		return p, nil
	}
	p := place{cluster: &cluster.id, name: s.Cluster}
	if err := m.workload(ctx, cluster, subject, &p); err != nil {
		return place{}, err
	}
	m.found[key] = p
	return p, nil
}

func (m *matcher) cluster(ctx context.Context, name string) (*known, error) {
	if c, ok := m.clusters[name]; ok {
		return c, nil
	}
	var c *known
	agent := false
	err := m.DB.Query(ctx, func(rows pgx.Rows) error {
		c = &known{}
		return rows.Scan(&c.id, &agent)
	}, "SELECT id, EXISTS (SELECT FROM agents WHERE cluster_id = c.id) FROM clusters c WHERE name = $1", name)
	if err != nil {
		return nil, err
	}
	if agent {
		c.objects, err = snapshot.Open(ctx, m.DB, c.id)
		c.waiting = errors.Is(err, snapshot.ErrNoSnapshot)
		if err != nil && !c.waiting {
			return nil, err
		}
	}
	m.clusters[name] = c
	return c, nil
}

func (m *matcher) workload(ctx context.Context, c *known, s subject, p *place) error {
	switch {
	case s.namespace == "" && s.label == "":
		p.unmatched = "No label says which workload it is about"
		return nil
	case s.namespace == "" || s.label == "":
		p.unmatched = "No workload found in labels: " + s.String()
		return nil
	case c.waiting:
		p.unmatched = "The agent of the cluster has not sent its workloads yet"
		return nil
	}
	candidates, err := m.candidates(ctx, c, s)
	if err != nil {
		return err
	}
	if len(candidates) > maxCandidates {
		p.unmatched = fmt.Sprintf("More than %d workloads match the labels: %s", maxCandidates, s)
		return nil
	}
	var targets []targetkind.Ref
	for _, candidate := range candidates {
		target, err := m.sized(ctx, c, candidate)
		if err != nil {
			return err
		}
		if target != nil && !slices.Contains(targets, *target) {
			targets = append(targets, *target)
		}
	}
	switch len(targets) {
	case 0:
		p.unmatched = "No workload found in labels: " + s.String()
	case 1:
		p.workload = targets[0]
	default:
		p.unmatched = fmt.Sprintf("%d workloads match the labels: %s", len(targets), s)
	}
	return nil
}

// candidates are the objects that the subject can be, before looking at their owners.
func (m *matcher) candidates(ctx context.Context, c *known, s subject) ([]targetkind.Ref, error) {
	if s.label == labelContainer {
		return m.withContainer(ctx, c, s)
	}
	all, err := m.objects(ctx, c, s.namespace)
	if err != nil {
		return nil, err
	}
	matches := func(r targetkind.Ref) bool { return m.creates(r, s.value) }
	if s.label != labelPod {
		i := slices.IndexFunc(workloadLabels, func(l struct{ label, group, kind string }) bool { return l.label == s.label })
		want := workloadLabels[i]
		matches = func(r targetkind.Ref) bool { return r.Group == want.group && r.Kind == want.kind && r.Name == s.value }
		if want.kind == kindJob {
			cron := cronJobRE.FindStringSubmatch(s.value)
			matches = func(r targetkind.Ref) bool {
				return r.Group == groupBatch && (r.Kind == kindJob && r.Name == s.value || r.Kind == kindCronJob && cron != nil && r.Name == cron[1])
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(all), func(r targetkind.Ref) bool { return !matches(r) }), nil
}

// objects returns what creates pods in a namespace.
func (m *matcher) objects(ctx context.Context, c *known, namespace string) ([]targetkind.Ref, error) {
	key := fmt.Sprint(c.id, " ", namespace)
	if list, ok := m.namespaces[key]; ok {
		return list, nil
	}
	list := []targetkind.Ref{}
	query := "SELECT DISTINCT api_group, kind, name FROM workloads WHERE cluster_id = $1 AND namespace = $2"
	args := []any{c.id, namespace}
	if c.objects != nil {
		groups, kinds := []string{}, []string{}
		for _, gk := range m.kinds() {
			groups, kinds = append(groups, gk.Group), append(kinds, gk.Kind)
		}
		query = `SELECT api_group, kind, name FROM cluster_objects
			WHERE cluster_id = $1 AND namespace = $2 AND (api_group, kind) IN (SELECT * FROM unnest($3::text[], $4::text[]))`
		args = append(args, groups, kinds)
	}
	err := m.DB.Query(ctx, func(rows pgx.Rows) error {
		r := targetkind.Ref{Namespace: namespace}
		if err := rows.Scan(&r.Group, &r.Kind, &r.Name); err != nil {
			return err
		}
		list = append(list, r)
		return nil
	}, query, args...)
	if err != nil {
		return nil, err
	}
	m.namespaces[key] = list
	return list, nil
}

// kinds are those that create pods, themselves or through others.
func (m *matcher) kinds() []schema.GroupKind {
	kinds := []schema.GroupKind{{Group: groupApps, Kind: kindDeployment}, {Group: groupApps, Kind: kindStatefulSet}, {Group: groupApps, Kind: kindDaemonSet}}
	if m.TargetKinds == nil {
		return kinds
	}
	for _, d := range m.TargetKinds.Definitions() {
		kinds = append(kinds, d.GroupKind())
	}
	for _, i := range m.TargetKinds.Intermediates() {
		kinds = append(kinds, i.GroupKind())
	}
	return kinds
}

// withContainer returns the workloads of a namespace that have a container, and not more
// than are needed to tell that there are too many.
func (m *matcher) withContainer(ctx context.Context, c *known, s subject) (list []targetkind.Ref, err error) {
	if c.objects == nil {
		return nil, nil
	}
	err = m.DB.Query(ctx, func(rows pgx.Rows) error {
		r := targetkind.Ref{Namespace: s.namespace}
		if err := rows.Scan(&r.Group, &r.Kind, &r.Name); err != nil {
			return err
		}
		list = append(list, r)
		return nil
	}, `SELECT api_group, kind, name FROM cluster_objects
		WHERE cluster_id = $1 AND api_group = $2 AND kind IN ($3, $4, $5) AND namespace = $6 AND content @>
			jsonb_build_object('spec', jsonb_build_object('template', jsonb_build_object('spec', jsonb_build_object('containers',
				jsonb_build_array(jsonb_build_object('name', $7::text))))))
		LIMIT $8`, c.id, groupApps, kindDeployment, kindStatefulSet, kindDaemonSet, s.namespace, s.value, maxCandidates+1)
	return list, err
}

// The names of pods as Kubernetes makes them. A random part has no vowels and no letters
// that look like others.
const random = `[bcdfghjklmnpqrstvwxz2456789]`

var (
	cronJobRE = regexp.MustCompile(`^(.+)-\d{8,10}$`)

	replicaSetPodRE = regexp.MustCompile(`^-` + random + `{5,10}-` + random + `{5}$`)
	daemonSetPodRE  = regexp.MustCompile(`^-` + random + `{5}$`)
	jobPodRE        = regexp.MustCompile(`^(-\d+)?-` + random + `{5}$`)
	cronJobPodRE    = regexp.MustCompile(`^-\d{8,10}(-\d+)?-` + random + `{5}$`)
	numberedPodRE   = regexp.MustCompile(`^-\d+$`)
	cutPodRE        = regexp.MustCompile(`^(-` + random + `{0,10}-?)?$`)
)

// longestPrefix is how much of the name of a workload fits into that of a pod with a
// random part.
const longestPrefix = 58

// creates tells whether a pod of this name can be one that the object creates, or that
// something creates for it.
func (m *matcher) creates(r targetkind.Ref, pod string) bool {
	pattern := m.podNames(r.GroupKind)
	if pattern == nil {
		return false
	}
	if rest, ok := strings.CutPrefix(pod, r.Name); ok && pattern.MatchString(rest) {
		return true
	}
	// Kubernetes cuts what is before the last random part when it is too long.
	if pattern != replicaSetPodRE || len(pod) != longestPrefix+5 {
		return false
	}
	prefix := pod[:longestPrefix]
	if strings.HasPrefix(r.Name, prefix) {
		return true
	}
	rest, ok := strings.CutPrefix(prefix, r.Name)
	return ok && cutPodRE.MatchString(rest)
}

// podNames returns what follows the name of an object in that of its pods, or nil when
// others create them.
func (m *matcher) podNames(gk schema.GroupKind) *regexp.Regexp {
	switch gk {
	case schema.GroupKind{Group: groupApps, Kind: kindDeployment}:
		return replicaSetPodRE
	case schema.GroupKind{Group: groupApps, Kind: kindStatefulSet}:
		return numberedPodRE
	case schema.GroupKind{Group: groupApps, Kind: kindDaemonSet}:
		return daemonSetPodRE
	case schema.GroupKind{Group: groupBatch, Kind: kindJob}:
		return jobPodRE
	case schema.GroupKind{Group: groupBatch, Kind: kindCronJob}:
		return cronJobPodRE
	}
	if m.TargetKinds == nil {
		return nil
	}
	d := m.TargetKinds.Lookup(gk)
	if d == nil {
		return numberedPodRE // an object between a resource and its pods, like a StatefulSet
	}
	for _, c := range d.Components {
		switch c.Pods.CreatedBy {
		case kindReplicaSet:
			return replicaSetPodRE
		case "":
			return numberedPodRE
		}
	}
	return nil
}

// sized returns the workload that is sized instead of the object, such as the resource
// of an operator, or nil if there is none.
func (m *matcher) sized(ctx context.Context, c *known, r targetkind.Ref) (*targetkind.Ref, error) {
	if c.objects == nil || m.TargetKinds == nil {
		return &r, nil
	}
	version := ""
	err := m.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&version) },
		"SELECT version FROM cluster_objects WHERE cluster_id = $1 AND api_group = $2 AND kind = $3 AND namespace = $4 AND name = $5",
		c.id, r.Group, r.Kind, r.Namespace, r.Name)
	if err != nil {
		return nil, err
	}
	get := targetkind.FromReader(c.objects)
	obj, err := get(ctx, r.WithVersion(version), types.NamespacedName{Namespace: r.Namespace, Name: r.Name})
	if err == nil {
		var owner *targetkind.Owner
		if owner, err = (&targetkind.Resolver{Registry: m.TargetKinds, Get: get}).Resolve(ctx, obj); err == nil {
			return owner.Target, nil
		}
	}
	if ctx.Err() != nil || errors.Is(err, database.ErrUnavailable) {
		return nil, err
	}
	// What owns it can't be told. The object itself is still what the alert is about, if it
	// is one that can be sized.
	if m.TargetKinds.Lookup(r.GroupKind) != nil || r.Group == groupApps && targetkind.Builtin(r.Kind) {
		return &r, nil
	}
	return nil, nil
}
