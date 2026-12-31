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

package datadog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/safehttp"
)

// Tags that the Agent adds to the metrics of Kubernetes.
const (
	tagNamespace = "kube_namespace"
	tagContainer = "kube_container_name"
	tagPod       = "pod_name"
	tagReason    = "reason"
	tagCluster   = "kube_cluster_name"
)

const (
	metricCPU       = "kubernetes.cpu.usage.total" // in nanocores
	metricMemory    = "kubernetes.memory.working_set"
	metricPeriods   = "kubernetes.cpu.cfs.periods"
	metricThrottled = "kubernetes.cpu.cfs.throttled.periods"
	metricPods      = "kubernetes.pods.running"

	nanocores   = 1e9
	bytesPerMiB = 1 << 20

	// analysisStep is the resolution of the percentiles, as with other sources.
	analysisStep = 5 * time.Minute
	// maxTag is how long a tag can be, with its name. Longer ones are cut off.
	maxTag = 200

	// nowhere can't be the name of a cluster, because of its dots. It finds nothing, where
	// no filter would find everything.
	nowhere = "no..cluster"

	day = 24 * time.Hour
	// retention is more than the 15 months for which Datadog keeps metrics.
	retention = 460 * day
)

// ErrSeveralClusters means that the organization has several clusters, and that nothing
// says which one is meant. Workloads can have the same name in all of them.
var ErrSeveralClusters = errors.New("this Datadog organization has the metrics of several clusters: " +
	"set metricsSource.datadog.clusterTag in the Atelier, and the cluster of the workload")

// ErrNoCluster means that metrics don't say from which cluster they are. Those of several
// clusters look like one then.
var ErrNoCluster = errors.New("the metrics in Datadog don't say from which cluster they are")

// noCluster says which setting is missing.
func noCluster(tag string) error {
	how := "add it to the Agents"
	if tag == tagCluster {
		how = "set DD_CLUSTER_NAME in the Agents and the Cluster Agent"
	}
	return fmt.Errorf("%w, because they have no tag %s: %s", ErrNoCluster, tag, how)
}

var errWindow = errors.New("window must be positive")

// Config says where the metrics are. The credentials are in Keys.
type Config struct {
	Site string
	Keys Keys
	// ClusterTag has the name of the cluster, such as kube_cluster_name. It is empty if
	// the organization has only one.
	ClusterTag string
}

// Client reads usage metrics. It is safe for concurrent use.
type Client struct {
	api        *api
	clusterTag string
	now        func() time.Time

	mu    sync.Mutex
	parts map[string]*part
	// cluster is the name of the only one, once it is known.
	cluster string
	// inDays is true once more points than those of a day had a larger interval.
	inDays bool
}

// NewClient returns a client for the metrics of an organization. It sends nothing.
func NewClient(client *safehttp.Client, c Config) (*Client, error) {
	a, err := newAPI(client, c.Site, c.Keys)
	if err != nil {
		return nil, err
	}
	if c.ClusterTag != "" && !tagNameRE.MatchString(c.ClusterTag) {
		return nil, fmt.Errorf("invalid cluster tag %q", c.ClusterTag)
	}
	return &Client{api: a, clusterTag: c.ClusterTag, now: time.Now, parts: map[string]*part{}}, nil
}

var (
	tagNameRE = regexp.MustCompile(`^[a-z][a-z0-9_./-]*$`)
	// tagValueRE has no characters that mean something in a query, such as * and spaces.
	tagValueRE = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)
)

// ValidateCluster checks the name of the cluster tag, and that a workload has a cluster
// if and only if there is one.
func ValidateCluster(tag, cluster string) error {
	const field = "metricsSource.datadog.clusterTag"
	switch {
	case tag == "" && cluster != "":
		return fmt.Errorf("target cluster %q is set but the Atelier sets no %s", cluster, field)
	case tag == "":
		return nil
	case !tagNameRE.MatchString(tag):
		return fmt.Errorf("invalid cluster tag %q", tag)
	case cluster == "":
		return fmt.Errorf("a target cluster is required when the Atelier sets %s (%s)", field, tag)
	case !tagValueRE.MatchString(cluster) || len(tag)+1+len(cluster) > maxTag:
		return fmt.Errorf("the cluster %q can't be the value of a tag", cluster)
	}
	return nil
}

// CheckConnection asks for something small that needs the same rights as everything else.
func (c *Client) CheckConnection(ctx context.Context) error {
	_, err := c.only(ctx, day, time.Hour)
	return err
}

// only returns the name of the only cluster in the time until now, or nothing if there is
// none or if the workloads say which one they are in. It fails if those of several could
// be mixed up.
func (c *Client) only(ctx context.Context, window, step time.Duration) (string, error) {
	tag := cmp.Or(c.clusterTag, tagCluster)
	to := c.now().Truncate(step).Add(step)
	by := []string{tag}
	// Each of them can be excluded in Datadog.
	queries := []query{
		{metric: metricPods, scope: "*", by: by, space: aggMax, time: aggMax},
		{metric: metricMemory, scope: "*", by: by, space: aggMax, time: aggMax},
		{metric: metricCPU, scope: "*", by: by, space: aggMax, time: aggMax},
	}
	got, err := c.ask(ctx, queries, to.Add(-window), to, step)
	if err != nil {
		return "", err
	}
	var names []string
	for _, s := range slices.Concat(got.series...) {
		names = append(names, s.tags[tag])
	}
	slices.Sort(names)
	names = slices.Compact(names)
	switch {
	case len(names) == 0:
		return "", nil
	case len(names) == 1 && names[0] == "":
		return "", noCluster(tag)
	case c.clusterTag != "":
		return "", nil
	case names[0] == "":
		return "", fmt.Errorf("%w. Some have no name: %w", ErrSeveralClusters, noCluster(tag))
	case len(names) > 1:
		return "", ErrSeveralClusters
	}
	return names[0], nil
}

// scope returns the filter for the cluster. Without a cluster tag it is the only one of the
// last day, because there can be older metrics of others.
func (c *Client) scope(ctx context.Context, cluster string) (string, error) {
	if err := ValidateCluster(c.clusterTag, cluster); err != nil {
		return "", err
	}
	if c.clusterTag != "" {
		// Datadog converts the values of tags to lower case.
		return c.clusterTag + ":" + strings.ToLower(cluster), nil
	}
	c.mu.Lock()
	name := c.cluster
	c.mu.Unlock()
	if name == "" {
		var err error
		if name, err = c.only(ctx, day, time.Hour); err == nil && name == "" {
			name, err = c.only(ctx, retention, day)
		}
		if err != nil {
			return "", err
		}
		if name == "" {
			return tagCluster + ":" + nowhere, nil
		}
		if err := ValidateCluster(tagCluster, name); err != nil {
			return "", err
		}
		c.mu.Lock()
		c.cluster = name
		c.mu.Unlock()
	}
	return tagCluster + ":" + name, nil
}

// kindRollout is that of Argo Rollouts.
const kindRollout = "Rollout"

// ownerTags are the tags with the name of what created a pod.
var ownerTags = map[string]string{
	metrics.KindDeployment: "kube_deployment", metrics.KindStatefulSet: "kube_stateful_set", metrics.KindDaemonSet: "kube_daemon_set",
	kindRollout: "kube_argo_rollout",
}

// workloadScope returns the filter for the pods of a workload. Pods are found by their
// owner, and not by their name.
func (c *Client) workloadScope(ctx context.Context, namespace string, w metrics.Workload, container string) (string, error) {
	if err := metrics.ValidateQueryTarget(namespace, w, container); err != nil {
		return "", err
	}
	owner := ownerTags[w.Kind]
	if custom := w.Pods != ""; owner == "" || custom != (w.Kind == kindRollout) {
		return "", fmt.Errorf("%w: Datadog has no tag that tells which pods belong to a %s", metrics.ErrNotSupported, w.Kind)
	}
	names := w.Names()
	for _, name := range names {
		if len(owner)+1+len(name) > maxTag {
			return "", fmt.Errorf("%w: Datadog cuts off the name of the workload, because it is too long for a tag", metrics.ErrNotSupported)
		}
	}
	cluster, err := c.scope(ctx, w.Cluster)
	if err != nil {
		return "", err
	}
	filter := []string{tagNamespace + ":" + namespace, owner + ":" + names[0], cluster}
	if len(names) > 1 {
		filter[1] = owner + " IN (" + strings.Join(names, ",") + ")"
	}
	if container != "" {
		filter = append(filter, tagContainer+":"+container)
	}
	return strings.Join(filter, " AND "), nil
}

// byTag returns the series by the value of a tag, without those that don't have it.
func byTag(all []series, tag string) map[string][]series {
	out := map[string][]series{}
	for _, s := range all {
		if value := s.tags[tag]; value != "" {
			out[value] = append(out[value], s)
		}
	}
	return out
}

// containers returns the only series of each container. If there is usage, but none that
// says of which container, then something is wrong with the tags, and nothing is not the
// right answer.
func containers(all []series) (map[string]series, error) {
	out := map[string]series{}
	for name, s := range byTag(all, tagContainer) {
		out[name] = s[0]
	}
	if len(out) == 0 && slices.ContainsFunc(all, func(s series) bool { return len(s.points) > 0 }) {
		return nil, fmt.Errorf("the metrics in Datadog have no tag %s", tagContainer)
	}
	return out, nil
}
