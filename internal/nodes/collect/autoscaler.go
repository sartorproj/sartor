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

package collect

import (
	"cmp"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

const autoscalerName = "cluster-autoscaler"

// autoscaler is a Cluster Autoscaler that was found, and where it writes its
// status.
type autoscaler struct {
	facts                      *agentv1.ClusterAutoscaler
	statusNamespace, statusMap string
}

// newAutoscaler returns nil if d doesn't run the Cluster Autoscaler. Nothing of
// its arguments leaves the cluster but the values that ClusterAutoscaler has.
func newAutoscaler(d *appsv1.Deployment) *autoscaler {
	if d.Spec.Replicas != nil && *d.Spec.Replicas == 0 {
		return nil
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		var words []string
		for _, part := range append(append([]string{}, c.Command...), c.Args...) {
			if strings.ContainsAny(part, " \n\t") && !strings.HasPrefix(part, "-") {
				words = append(words, strings.Fields(part)...) // for a shell
			} else {
				words = append(words, part)
			}
		}
		found := strings.HasPrefix(imageName(c.Image), autoscalerName)
		for _, word := range words {
			found = found || !strings.HasPrefix(word, "-") && path.Base(word) == autoscalerName
		}
		if !found {
			continue
		}
		a := &autoscaler{
			facts:           &agentv1.ClusterAutoscaler{Namespace: d.Namespace, Name: d.Name, Version: imageVersion(c.Image)},
			statusNamespace: "kube-system", statusMap: autoscalerName + "-status",
		}
		a.flags(words)
		return a
	}
	return nil
}

// flags reads the flags that decide what can be removed.
func (a *autoscaler) flags(words []string) {
	f := a.facts
	settings := map[string]func(string) bool{
		"cloud-provider":                          text(&f.CloudProvider),
		"namespace":                               text(&a.statusNamespace),
		"status-config-map-name":                  text(&a.statusMap),
		"scale-down-enabled":                      parsed(&f.ScaleDownEnabled, strconv.ParseBool),
		"scale-down-utilization-threshold":        parsed(&f.UtilizationThreshold, parseFloat),
		"scale-down-gpu-utilization-threshold":    parsed(&f.GpuUtilizationThreshold, parseFloat),
		"ignore-daemonsets-utilization":           parsed(&f.IgnoreDaemonsetsUtilization, strconv.ParseBool),
		"skip-nodes-with-system-pods":             parsed(&f.SkipNodesWithSystemPods, strconv.ParseBool),
		"skip-nodes-with-local-storage":           parsed(&f.SkipNodesWithLocalStorage, strconv.ParseBool),
		"skip-nodes-with-custom-controller-pods":  parsed(&f.SkipNodesWithCustomControllerPods, strconv.ParseBool),
		"blocking-system-pod-distruption-timeout": parsed(&f.SystemPodTimeoutSeconds, parseSeconds),
		"min-replica-count":                       parsed(&f.MinReplicaCount, parseInt32),
		"expendable-pods-priority-cutoff":         parsed(&f.ExpendablePriorityCutoff, parseInt32),
	}
	for i, word := range words {
		word = strings.Trim(word, `"'`)
		if !strings.HasPrefix(word, "-") {
			continue
		}
		name, value, assigned := strings.Cut(strings.TrimLeft(word, "-"), "=")
		name = strings.ReplaceAll(name, "_", "-")
		set := settings[name]
		if set == nil {
			continue
		}
		boolean := name == "scale-down-enabled" || name == "ignore-daemonsets-utilization" || strings.HasPrefix(name, "skip-nodes-")
		switch {
		case assigned:
		case boolean:
			value = "true"
		case i+1 < len(words):
			value = words[i+1]
		}
		value = strings.Trim(value, `"'`)
		// The last one counts if a flag is there twice.
		f.Unreadable = slices.DeleteFunc(f.Unreadable, func(s string) bool { return s == name })
		// The value of a variable isn't known.
		if strings.Contains(value, "$") {
			value = ""
		}
		if !set(value) {
			f.Unreadable = append(f.Unreadable, name)
		}
	}
}

func text(to *string) func(string) bool {
	usual := *to
	return func(s string) bool {
		*to = cmp.Or(s, usual)
		return s != ""
	}
}

func parsed[T any](to **T, parse func(string) (T, error)) func(string) bool {
	return func(s string) bool {
		v, err := parse(s)
		if err != nil {
			*to = nil
			return false
		}
		*to = &v
		return true
	}
}

func parseFloat(s string) (float64, error) { return strconv.ParseFloat(s, 64) }

func parseInt32(s string) (int32, error) {
	n, err := strconv.ParseInt(s, 10, 32)
	return int32(n), err
}

func parseSeconds(s string) (int64, error) {
	d, err := time.ParseDuration(s)
	return int64(d / time.Second), err
}

const (
	lastUpdated     = autoscalerName + ".kubernetes.io/last-updated"
	statusTimeShape = "2006-01-02 15:04:05.999999999 -0700 MST"
)

// The status was only for people before version 1.30.
var (
	oldGroupName  = regexp.MustCompile(`(?m)^  Name:\s+(\S+)`)
	oldGroupSizes = regexp.MustCompile(`cloudProviderTarget=(\d+) \(minSize=(\d+), maxSize=(\d+)\)`)
	oldTime       = regexp.MustCompile(`^Cluster-autoscaler status at (.+?):?\n`)
)

// addStatus reads the groups of nodes and their sizes.
func addStatus(to *agentv1.ClusterAutoscaler, m *corev1.ConfigMap) {
	content := m.Data["status"]
	var status struct {
		Time       string `json:"time"`
		NodeGroups []struct {
			Name   string `json:"name"`
			Health struct {
				Target int32 `json:"cloudProviderTarget"`
				Min    int32 `json:"minSize"`
				Max    int32 `json:"maxSize"`
			} `json:"health"`
		} `json:"nodeGroups"`
	}
	add := func(name string, minimum, maximum, target int32) {
		to.NodeGroups = append(to.NodeGroups, &agentv1.NodeGroup{Name: path.Base(name), MinSize: minimum, MaxSize: maximum, TargetSize: target})
	}
	written := []string{m.Annotations[lastUpdated]}
	if old := oldTime.FindStringSubmatch(content); old != nil {
		written = append(written, old[1])
		names := oldGroupName.FindAllStringSubmatchIndex(content, -1)
		for i, at := range names {
			end := len(content)
			if i+1 < len(names) {
				end = names[i+1][0]
			}
			if sizes := oldGroupSizes.FindStringSubmatch(content[at[1]:end]); sizes != nil {
				target, _ := parseInt32(sizes[1])
				minimum, _ := parseInt32(sizes[2])
				maximum, _ := parseInt32(sizes[3])
				add(content[at[2]:at[3]], minimum, maximum, target)
			}
		}
	} else if yaml.Unmarshal([]byte(content), &status) == nil {
		written = append(written, status.Time)
		for _, g := range status.NodeGroups {
			add(g.Name, g.Health.Min, g.Health.Max, g.Health.Target)
		}
	}
	for _, s := range written {
		if t, err := time.Parse(statusTimeShape, s); err == nil {
			to.StatusAt = t.Unix()
			return
		}
	}
}

// newNodePool reduces a NodePool of Karpenter.
func newNodePool(u *unstructured.Unstructured) *agentv1.NodePool {
	get := func(m map[string]any, fields ...string) string {
		s, _, _ := unstructured.NestedString(m, fields...)
		return s
	}
	replicas, static, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "replicas")
	out := &agentv1.NodePool{
		Name: u.GetName(), Static: static && replicas != nil,
		ConsolidateAfter:    get(u.Object, "spec", "disruption", "consolidateAfter"),
		ConsolidationPolicy: get(u.Object, "spec", "disruption", "consolidationPolicy"),
	}
	budgets, _, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "disruption", "budgets")
	list, _ := budgets.([]any)
	for _, b := range list {
		b, ok := b.(map[string]any)
		if !ok {
			continue
		}
		reasons, _, _ := unstructured.NestedStringSlice(b, "reasons")
		out.Budgets = append(out.Budgets, &agentv1.NodePoolBudget{
			Nodes: get(b, "nodes"), Schedule: get(b, "schedule"), Duration: get(b, "duration"), Reasons: reasons,
		})
	}
	return out
}
