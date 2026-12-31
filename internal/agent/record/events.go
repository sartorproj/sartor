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

package record

import (
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/sartorproj/sartor/internal/agentlink"
)

// events are the warnings of Kubernetes, which it keeps for an hour.
type events struct{ *Recorder }

func (w events) known(fn func(agentlink.Key)) {
	for k := range w.events {
		fn(k)
	}
}

func (w events) deleted(k agentlink.Key) { delete(w.events, k) }

func (w events) seen(o *unstructured.Unstructured, live bool) {
	k := keyOf(o)
	count, _, _ := unstructured.NestedInt64(o.Object, "count")
	if n, _, _ := unstructured.NestedInt64(o.Object, "series", "count"); n > count {
		count = n
	}
	count = max(count, 1)
	old := w.events[k]
	w.events[k] = count
	if !live || count <= old {
		return
	}
	text := func(path ...string) string {
		s, _, _ := unstructured.NestedString(o.Object, path...)
		return s
	}
	about := agentlink.Key{Kind: text("involvedObject", "kind"), Namespace: text("involvedObject", "namespace"), Name: text("involvedObject", "name")}
	if group, _, ok := strings.Cut(text("involvedObject", "apiVersion"), "/"); ok {
		about.Group = group
	}
	workload := w.workloadOf(about)
	if about.Kind != "Pod" && about.Kind != kindNode && workload == nil {
		return
	}
	at := time.Time{}
	for _, value := range []string{text("lastTimestamp"), text("eventTime"), text("series", "lastObservedTime")} {
		if t, err := time.Parse(time.RFC3339, value); err == nil && t.After(at) {
			at = t
		}
	}
	const kubeletName = "kubelet"
	kubelet := text("source", "component") == kubeletName || text("reportingComponent") == kubeletName
	c := changeOf(kubernetes, w.timeOf(at), about, workload)
	c.Reason, c.Message = cut(text("reason"), 128), warningOf(text("reason"), text("message"), kubelet)
	of := about
	if workload != nil {
		of = *workload // Many pods with one problem are one record.
	}
	w.again("event/"+of.Group+"/"+of.String()+"/"+c.GetReason()+"/"+beginning(c.GetMessage()), c, uint32(min(count-old, 1<<20)))
}

func cut(s string, n int) string { return strings.ToValidUTF8(s[:min(len(s), n)], "") }

var digitsRE = regexp.MustCompile(`[0-9]+`)

// beginning tells one problem from another with the same reason, such as an image that
// can't be pulled from a container that crashes. What follows names pods and times.
func beginning(message string) string {
	words := strings.Fields(cut(message, 100))
	return digitsRE.ReplaceAllString(strings.Join(words[:min(len(words), 3)], " "), "#")
}

var (
	// The names that Kubernetes generates have only these characters.
	podRE = regexp.MustCompile(`^(.+)-([bcdfghjklmnpqrstvwxz2456789]{5})$`)
	// That of a ReplicaSet is hardly ever shorter. Then no workload is better than a wrong one.
	hashRE     = regexp.MustCompile(`^(.+)-[bcdfghjklmnpqrstvwxz2456789]{8,10}$`)
	numberedRE = regexp.MustCompile(`^(.+)-[0-9]+$`)
	// The Jobs of a CronJob have the minutes since 1970.
	minutesRE = regexp.MustCompile(`^(.+)-[0-9]{8,9}$`)
)

// workloadOf returns the workload that an object belongs to, or nil if that isn't known.
// It goes by the names that Kubernetes generates, because watching all pods for it would
// be far more work than everything else.
func (r *Recorder) workloadOf(k agentlink.Key) *agentlink.Key {
	find := func(name string, kind func(string) bool) *agentlink.Key {
		for _, w := range r.watches {
			of := agentlink.Key{Group: w.collector.Group, Kind: w.collector.Kind, Namespace: k.Namespace, Name: name}
			if r.workloads[of] != nil && kind(of.Kind) {
				return &of
			}
		}
		return nil
	}
	parent := func(re *regexp.Regexp, name string, kind func(string) bool) *agentlink.Key {
		if m := re.FindStringSubmatch(name); m != nil {
			return find(m[1], kind)
		}
		return nil
	}
	replicated := func(kind string) bool { return kind == kindDeployment || kind == "Rollout" }
	cron := func(kind string) bool { return kind == "CronJob" }
	numbered := func(kind string) bool { return !replicated(kind) && !cron(kind) && kind != kindDaemonSet }
	named := func(kind string) bool { return !replicated(kind) && !cron(kind) && kind != kindStatefulSet }
	if r.workloads[k] != nil {
		return &k
	}
	if a := r.autoscalers[k]; a != nil {
		return &a.target
	}
	switch k.Kind {
	case "ReplicaSet":
		return parent(hashRE, k.Name, replicated)
	case "Job":
		if of := parent(minutesRE, k.Name, cron); of != nil {
			return of
		}
		return &k
	case "Pod":
		if of := parent(numberedRE, k.Name, numbered); of != nil {
			return of
		}
		m := podRE.FindStringSubmatch(k.Name)
		if m == nil {
			return nil
		}
		if of := find(m[1], named); of != nil {
			return of
		}
		if of := parent(hashRE, m[1], replicated); of != nil {
			return of
		}
		return parent(minutesRE, m[1], cron)
	}
	return nil
}
