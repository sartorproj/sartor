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
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unique"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agentlink"
)

const (
	revisionAnnotation = "deployment.kubernetes.io/revision"
	deadlineExceeded   = "ProgressDeadlineExceeded"

	// maxKept is how many fields of an object are told apart. Only operators have
	// objects with more.
	maxKept = 2000
	// maxConfigFields is how many keys of all ConfigMaps are told apart. Of what is more,
	// only a hash of each ConfigMap is kept.
	maxConfigFields = 200_000
)

// workload is what is kept of a workload.
type workload struct {
	version    string
	generation int64
	fields     []field
	// touched is when the last manager changed it.
	touched time.Time
	// configs are the ConfigMaps that it uses.
	configs []unique.Handle[string]

	revision string
	// rolledOut are the images of the last rollout.
	rolledOut []field
	// rolling is the revision that is being rolled out, or empty.
	rolling string
	// ruledBy is the version of the ControllerRevision that began it, or empty.
	ruledBy string
	// template is a hash of that of its pods, and ruled the one of that ControllerRevision.
	template, ruled uint64
	// done is whether the last version seen was finished rolling out, and available
	// how many were available in it. A ControllerRevision that arrives later can
	// end the rollout with them.
	done      bool
	available int64
	late      bool
}

// early is the rollout of a workload that wasn't seen yet, because its ControllerRevision
// came first.
type early struct {
	*workload
	uid types.UID
	at  time.Time
}

// waitFor is how long a rollout waits for its workload.
const waitFor = time.Hour

// join gives a workload that is seen for the first time the rollout that waits for it.
func (r *Recorder) join(k agentlink.Key, o *unstructured.Unstructured, w *workload) {
	if first, ok := r.waiting[k]; ok && first.uid == o.GetUID() {
		w.rolledOut, w.rolling, w.ruledBy, w.ruled = first.rolledOut, first.rolling, first.ruledBy, first.ruled
	}
	delete(r.waiting, k)
}

type workloads struct {
	*Recorder
	collector *collect.Collector
}

func keyOf(o *unstructured.Unstructured) agentlink.Key {
	return agentlink.Key{Group: o.GroupVersionKind().Group, Kind: o.GetKind(), Namespace: o.GetNamespace(), Name: o.GetName()}
}

func (w workloads) known(fn func(agentlink.Key)) {
	for k := range w.workloads {
		if k.Group == w.collector.Group && k.Kind == w.collector.Kind {
			fn(k)
		}
	}
}

func (w workloads) deleted(k agentlink.Key) {
	if w.workloads[k] == nil {
		return
	}
	delete(w.workloads, k)
	c := changeOf(spec, w.now(), k, &k)
	c.Reason = reasonDeleted
	w.put(c)
}

func (w workloads) seen(o *unstructured.Unstructured, live bool) {
	k := keyOf(o)
	old := w.workloads[k]
	if old != nil && !newer(o.GetResourceVersion(), old.version) {
		return
	}
	next := &workload{}
	if old != nil {
		*next = *old
	}
	next.version = o.GetResourceVersion()
	if old == nil || o.GetGeneration() == 0 || o.GetGeneration() != old.generation {
		next.generation = o.GetGeneration()
		next.fields = w.fieldsOfSpec(o)
		next.template = w.templateOf(mapAt(o.Object, "spec"))
		next.configs = configsOf(o.Object["spec"])
	}
	manager, touched := managerOf(o)
	next.touched = touched
	next.done, next.available, _ = finished(k, o)
	w.workloads[k] = next
	switch {
	case old == nil:
		next.revision, next.rolledOut = o.GetAnnotations()[revisionAnnotation], imagesOf(next.fields)
		if !live {
			// The end of a rollout that goes on is still to come.
			updated, _, _ := unstructured.NestedInt64(o.Object, "status", "updatedReplicas")
			if all, _, _ := unstructured.NestedInt64(o.Object, "status", "replicas"); k.Kind == kindDeployment && (all > updated || unfinished(o)) {
				next.rolling = next.revision
				// A failure that was already there at the first list isn't recorded
				// at the next status change, with that time.
				if conditionOf(o, "Progressing")["reason"] == deadlineExceeded {
					next.late = true
				}
			}
			// The images can be those of a rollout that has not started yet. Which ones it
			// replaces isn't known then.
			observed, _, _ := unstructured.NestedInt64(o.Object, "status", "observedGeneration")
			if paused, _, _ := unstructured.NestedBool(o.Object, "spec", "paused"); paused || observed < o.GetGeneration() {
				next.rolledOut = nil
			}
			w.join(k, o, next)
			if next.ruledBy != "" {
				w.progress(k, o, next)
			}
			return
		}
		next.rolledOut = nil
		w.join(k, o, next)
		c := changeOf(spec, w.timeOf(o.GetCreationTimestamp().Time), k, &k)
		c.Reason, c.Manager = reasonCreated, manager
		w.put(c)
		if next.revision != "" && k.Kind == kindDeployment {
			w.rollout(k, o.GetUID(), next, next.revision, imagesOf(next.fields), w.now())
		}
	case next.generation != old.generation || next.generation == 0:
		if fields := diff(old.fields, next.fields); len(fields) > 0 {
			at, by := w.now(), scalerOf(o, fields)
			if touched.After(old.touched) {
				at, by = w.timeOf(touched), manager
			}
			c := changeOf(spec, at, k, &k)
			c.Fields, c.Manager = fields, by
			w.put(c)
		}
	}
	if k.Group != groupApps {
		return
	}
	if revision := o.GetAnnotations()[revisionAnnotation]; old != nil && k.Kind == kindDeployment && revision != old.revision && revision != "" {
		next.revision = revision
		w.rollout(k, o.GetUID(), next, revision, imagesOf(next.fields), w.now())
	}
	w.progress(k, o, next)
}

func (r *Recorder) fieldsOfSpec(o *unstructured.Unstructured) []field {
	fields := r.hasher.fieldsOf(o.GetKind(), "spec", o.Object["spec"])
	if len(fields) > maxKept {
		return []field{{path: unique.Make("spec"), hash: r.hasher.sumOf(o.Object["spec"])}}
	}
	return fields
}

// templateOf returns a hash of the template in the spec of a workload, which is the same
// for its ControllerRevision.
func (r *Recorder) templateOf(spec map[string]any) uint64 {
	template := maps.Clone(mapAt(spec, "template"))
	delete(template, "$patch")
	if metadata := maps.Clone(mapAt(template, "metadata")); metadata != nil {
		// Some versions of Kubernetes write it, and others leave it out.
		if metadata["creationTimestamp"] == nil {
			delete(metadata, "creationTimestamp")
		}
		template["metadata"] = metadata
	}
	return r.hasher.sumOf(template)
}

// timeOf returns at, unless it can't be when something happened that was seen just now.
func (r *Recorder) timeOf(at time.Time) time.Time {
	now := r.now()
	if at.IsZero() || at.After(now) {
		return now
	}
	return at
}

// managerOf returns who changed an object last, apart from its status, and when. Only
// names of programs are returned.
func managerOf(o *unstructured.Unstructured) (manager string, at time.Time) {
	for _, m := range o.GetManagedFields() {
		if m.Subresource == "status" || m.Time == nil || m.Time.Time.Before(at) {
			continue
		}
		manager, at = m.Manager, m.Time.Time
	}
	return program(manager), at
}

// program returns the name of a manager. A person can choose any, but an address is
// certainly one of a person.
func program(manager string) string {
	if strings.Contains(manager, "@") {
		return ""
	}
	return manager
}

// scalerOf returns who scaled a workload, or "" if that isn't known. Kubernetes doesn't
// note when that was, and for some clients not even who.
func scalerOf(o *unstructured.Unstructured, fields []*agentv1.FieldChange) string {
	if len(fields) != 1 || fields[0].GetPath() != "spec.replicas" {
		return ""
	}
	for _, m := range o.GetManagedFields() {
		if m.Subresource == "scale" {
			return program(m.Manager)
		}
	}
	return ""
}

var containerImageRE = regexp.MustCompile(`^spec\.template\.spec\.(initContainers|containers)\[[^]]*\]\.image$`)

func imagesOf(fields []field) (out []field) {
	for _, f := range fields {
		if f.value != withheld && containerImageRE.MatchString(f.path.Value()) {
			out = append(out, f)
		}
	}
	return out
}

// configsOf returns the names of the ConfigMaps in a pod specification anywhere in v.
func configsOf(v any) []unique.Handle[string] {
	found := map[string]bool{}
	var look func(any)
	look = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for key, item := range v {
				if key == "configMap" || key == "configMapRef" || key == "configMapKeyRef" {
					if o, ok := item.(map[string]any); ok {
						if name, ok := o["name"].(string); ok {
							found[name] = true
						}
					}
				}
				look(item)
			}
		case []any:
			for _, item := range v {
				look(item)
			}
		}
	}
	look(v)
	out := make([]unique.Handle[string], 0, len(found))
	for name := range found {
		out = append(out, unique.Make(name))
	}
	return slices.Clip(out)
}

// rolloutID is the same for everybody who sees the rollout, so that one that is found
// again later isn't there twice.
func rolloutID(owner types.UID, revision, what string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("sartor:rollout/"+string(owner)+"/"+revision+"/"+what)).String()
}

func (r *Recorder) rollout(k agentlink.Key, uid types.UID, w *workload, revision string, images []field, at time.Time) {
	c := changeOf(rollout, at, k, &k)
	c.Id, c.Revision, c.Reason = rolloutID(uid, revision, "start"), revision, "Started"
	c.Fields = withReplicas(imageFields(w.rolledOut, images), w.fields)
	w.rolledOut, w.rolling, w.late = images, revision, false
	if !r.relisting.IsZero() {
		r.missed[c.GetId()] = missed{c, r.relisting}
		return
	}
	r.put(c)
}

// imageFields returns all images, with those they replace.
func imageFields(before, after []field) []*agentv1.FieldChange {
	out := make([]*agentv1.FieldChange, 0, len(after)+1)
	for i := range after {
		f := &agentv1.FieldChange{Path: after[i].path.Value(), After: valueOf(&after[i])}
		for j := range before {
			if before[j].path == after[i].path {
				f.Before = valueOf(&before[j])
			}
		}
		out = append(out, f)
	}
	return out
}

func withReplicas(out []*agentv1.FieldChange, fields []field) []*agentv1.FieldChange {
	path := unique.Make("spec.replicas")
	for i := range fields {
		if fields[i].path == path && fields[i].value != withheld {
			v := fields[i].value.Value()
			out = append(out, &agentv1.FieldChange{Path: path.Value(), Before: &v, After: &v})
		}
	}
	return out
}

// progress records how a rollout ended.
func (r *Recorder) progress(k agentlink.Key, o *unstructured.Unstructured, w *workload) {
	number := func(path ...string) int64 {
		n, _, _ := unstructured.NestedInt64(o.Object, path...)
		return n
	}
	if w.rolling == "" || number("status", "observedGeneration") < o.GetGeneration() {
		return
	}
	// The controller makes the revision before it writes the status of the rollout, and
	// they are watched on their own. In an older object everything can still be ready.
	if w.ruledBy != "" && (!newer(o.GetResourceVersion(), w.ruledBy) || !w.shows()) {
		return
	}
	done, _, message := finished(k, o)
	switch {
	case done:
		r.endRollout(k, o.GetUID(), w, "Completed", "")
		w.rolling = ""
	case message != "" && !w.late:
		w.late = true
		r.endRollout(k, o.GetUID(), w, deadlineExceeded, message)
	}
}

// shows tells whether the last version seen is of the revision that is being rolled out.
// The next revision can already have taken its place, and its status is then of that one.
func (w *workload) shows() bool { return w.template == w.ruled }

// finished tells whether o shows its rollout finished, how many are available in it,
// and why it failed, or "".
func finished(k agentlink.Key, o *unstructured.Unstructured) (done bool, available int64, message string) {
	number := func(path ...string) int64 {
		n, _, _ := unstructured.NestedInt64(o.Object, path...)
		return n
	}
	if number("status", "observedGeneration") < o.GetGeneration() {
		return false, number("status", availableOf(k)), ""
	}
	wanted := number("spec", "replicas")
	switch k.Kind {
	case kindDeployment:
		done = number("status", "updatedReplicas") == wanted && number("status", "replicas") == wanted && number("status", "availableReplicas") == wanted
		if c := conditionOf(o, "Progressing"); c != nil && c["reason"] == deadlineExceeded {
			message, _ = c["message"].(string)
		}
	case kindStatefulSet:
		current, _, _ := unstructured.NestedString(o.Object, "status", "currentRevision")
		updated, _, _ := unstructured.NestedString(o.Object, "status", "updateRevision")
		done = current == updated && number("status", "readyReplicas") == wanted
	case kindDaemonSet:
		wanted = number("status", "desiredNumberScheduled")
		done = number("status", "updatedNumberScheduled") == wanted && number("status", "numberAvailable") == wanted
	}
	return done, number("status", availableOf(k)), message
}

// availableOf is the status field that tells how many of a workload are available.
func availableOf(k agentlink.Key) string {
	if k.Kind == kindDaemonSet {
		return "numberAvailable"
	}
	return "availableReplicas"
}

// endRollout records how the rollout that w is rolling out ended, with what the last
// version seen had available.
func (r *Recorder) endRollout(k agentlink.Key, uid types.UID, w *workload, reason, message string) {
	c := changeOf(rollout, r.now(), k, &k)
	c.Id, c.Revision, c.Reason, c.Message = rolloutID(uid, w.rolling, reason), w.rolling, reason, textOf(message)
	value := strconv.FormatInt(w.available, 10)
	c.Fields = withReplicas([]*agentv1.FieldChange{{Path: "status." + availableOf(k), After: &value}}, w.fields)
	r.put(c)
}

// unfinished tells whether a Deployment is in a rollout. Its pods can also be unavailable
// long after one, and then the reason is still that of its end.
func unfinished(o *unstructured.Unstructured) bool {
	switch conditionOf(o, "Progressing")["reason"] {
	case "NewReplicaSetCreated", "FoundNewReplicaSet", "ReplicaSetUpdated", "ReplicaSetCreateError", deadlineExceeded:
		return true
	}
	return false
}

func conditionOf(o *unstructured.Unstructured, name string) map[string]any {
	list, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, item := range list {
		if c, ok := item.(map[string]any); ok && c["type"] == name {
			return c
		}
	}
	return nil
}

// revisions are those of StatefulSets and DaemonSets, which their objects don't have.
type revisions struct{ *Recorder }

func (w revisions) known(fn func(agentlink.Key)) {
	for k := range w.revisions {
		fn(k)
	}
}

func (w revisions) deleted(k agentlink.Key) { delete(w.revisions, k) }

func (w revisions) seen(o *unstructured.Unstructured, live bool) {
	k := keyOf(o)
	revision, _, _ := unstructured.NestedInt64(o.Object, "revision")
	old := w.revisions[k]
	w.revisions[k] = revision
	owner, uid, ok := ownerOf(o)
	// A rollback makes the old one the newest again.
	if !live || !ok || revision <= old {
		return
	}
	of := w.workloads[owner]
	if of == nil {
		of = &workload{}
		if first, ok := w.waiting[owner]; ok && first.uid == uid {
			of = first.workload
		}
		w.waiting[owner] = early{of, uid, w.now()}
	}
	data := mapAt(o.Object, "data", "spec")
	images := imagesOf(w.hasher.fieldsOf(owner.Kind, "spec", data))
	w.rollout(owner, uid, of, strconv.FormatInt(revision, 10), images, w.now())
	of.ruledBy, of.ruled = o.GetResourceVersion(), w.templateOf(data)
	// The workload can already be finished, before this revision was seen.
	if of.done && newer(of.version, of.ruledBy) && of.shows() && w.relisting.IsZero() {
		w.endRollout(owner, uid, of, "Completed", "")
		of.rolling = ""
	}
}

func mapAt(o map[string]any, path ...string) map[string]any {
	for _, key := range path {
		o, _ = o[key].(map[string]any)
	}
	return o
}

// ownerOf returns the workload that has a ReplicaSet or ControllerRevision.
func ownerOf(o *unstructured.Unstructured) (agentlink.Key, types.UID, bool) {
	ref := metav1.GetControllerOf(o)
	if ref == nil || !strings.HasPrefix(ref.APIVersion, groupApps+"/") {
		return agentlink.Key{}, "", false
	}
	return agentlink.Key{Group: groupApps, Kind: ref.Kind, Namespace: o.GetNamespace(), Name: ref.Name}, ref.UID, true
}

// autoscaler is what is kept of a HorizontalPodAutoscaler or ScaledObject.
type autoscaler struct {
	version    string
	generation int64
	fields     []field
	touched    time.Time
	target     agentlink.Key
}

type autoscalers struct {
	*Recorder
	collector *collect.Collector
}

func (w autoscalers) known(fn func(agentlink.Key)) {
	for k := range w.autoscalers {
		if k.Kind == w.collector.Kind {
			fn(k)
		}
	}
}

func (w autoscalers) deleted(k agentlink.Key) {
	old := w.autoscalers[k]
	if old == nil {
		return
	}
	delete(w.autoscalers, k)
	c := changeOf(spec, w.now(), k, &old.target)
	c.Reason = reasonDeleted
	w.put(c)
}

func (w autoscalers) seen(o *unstructured.Unstructured, live bool) {
	k := keyOf(o)
	old := w.autoscalers[k]
	if old != nil && !newer(o.GetResourceVersion(), old.version) {
		return
	}
	manager, touched := managerOf(o)
	next := &autoscaler{version: o.GetResourceVersion(), generation: o.GetGeneration(), touched: touched, target: targetOf(o)}
	w.autoscalers[k] = next
	// Not every version of Kubernetes counts the generations of these.
	if old != nil && old.generation == next.generation && next.generation != 0 {
		next.fields = old.fields
		return
	}
	next.fields = w.fieldsOfSpec(o)
	switch {
	case old == nil && live:
		c := changeOf(spec, w.timeOf(o.GetCreationTimestamp().Time), k, &next.target)
		c.Reason, c.Manager, c.Fields = reasonCreated, manager, onlyValues(diff(nil, next.fields))
		w.put(c)
	case old != nil:
		fields := diff(old.fields, next.fields)
		if len(fields) == 0 {
			return
		}
		at, by := w.now(), ""
		if touched.After(old.touched) {
			at, by = w.timeOf(touched), manager
		}
		c := changeOf(spec, at, k, &next.target)
		c.Fields, c.Manager = fields, by
		w.put(c)
	}
}

func onlyValues(fields []*agentv1.FieldChange) []*agentv1.FieldChange {
	return slices.DeleteFunc(fields, func(f *agentv1.FieldChange) bool { return f.GetValueWithheld() })
}

func targetOf(o *unstructured.Unstructured) agentlink.Key {
	ref := mapAt(o.Object, "spec", "scaleTargetRef")
	text := func(key, fallback string) string {
		if v, ok := ref[key].(string); ok && v != "" {
			return v
		}
		return fallback
	}
	version := text("apiVersion", "apps/v1")
	group, _, ok := strings.Cut(version, "/")
	if !ok {
		group = ""
	}
	return agentlink.Key{Group: group, Kind: text("kind", kindDeployment), Namespace: o.GetNamespace(), Name: text("name", "")}
}

type configMaps struct{ *Recorder }

// wholeConfig is the path of the only field of a ConfigMap of which only one hash is kept.
var wholeConfig = unique.Make("data")

// ownConfigs are ConfigMaps that Kubernetes writes itself, one for every namespace or all
// the time.
var ownConfigs = map[string]bool{"kube-root-ca.crt": true, "openshift-service-ca.crt": true, "cluster-autoscaler-status": true}

func (w configMaps) known(fn func(agentlink.Key)) {
	for k := range w.configMaps {
		fn(k)
	}
}

func (w configMaps) deleted(k agentlink.Key) {
	if _, ok := w.configMaps[k]; !ok {
		return
	}
	w.configFields -= len(w.configMaps[k])
	delete(w.configMaps, k)
	w.record(k, reasonDeleted, "", nil, w.now())
}

func (w configMaps) seen(o *unstructured.Unstructured, live bool) {
	k := keyOf(o)
	if ownConfigs[k.Name] || w.ignored[k] {
		return
	}
	old, known := w.configMaps[k]
	var next []field
	for _, name := range []string{"binaryData", "data"} {
		if m := mapAt(o.Object, name); len(m) > 0 {
			next = append(next, w.hasher.fieldsOf(kindConfigMap, name, m)...)
		}
	}
	kept := next
	w.configFields -= len(old)
	wasWhole := len(old) == 1 && old[0].path == wholeConfig
	tooMany := len(next) > maxKept || w.configFields+len(next) > w.maxConfigFields
	if wasWhole || tooMany {
		whole := []field{{path: wholeConfig, hash: w.hasher.sumOf([]any{o.Object["binaryData"], o.Object["data"]})}}
		if wasWhole {
			next = whole
		}
		if tooMany {
			kept = whole
		}
	}
	w.configMaps[k] = kept
	w.configFields += len(kept)
	manager, touched := managerOf(o)
	switch {
	case !known && live:
		w.record(k, reasonCreated, manager, nil, w.timeOf(o.GetCreationTimestamp().Time))
	case known:
		if fields := diff(old, next); len(fields) > 0 {
			at := w.now()
			if at.Sub(touched) < time.Minute || !w.relisting.IsZero() && !touched.Before(w.relisting.Truncate(time.Second)) {
				at = w.timeOf(touched)
			}
			w.record(k, "", manager, fields, at)
		}
	}
}

func (w configMaps) record(k agentlink.Key, reason, manager string, fields []*agentv1.FieldChange, at time.Time) {
	name := unique.Make(k.Name)
	var users []agentlink.Key
	for of, workload := range w.workloads {
		if of.Namespace == k.Namespace && slices.Contains(workload.configs, name) {
			users = append(users, of)
		}
	}
	slices.SortFunc(users, func(a, b agentlink.Key) int { return strings.Compare(a.Kind+a.Name, b.Kind+b.Name) })
	c := changeOf(config, at, k, nil)
	c.Reason, c.Manager, c.Fields = reason, manager, fields
	if len(users) == 1 {
		c.Workload = users[0].Proto()
	} else if len(users) > 1 {
		names := make([]string, 0, 5)
		for _, of := range users[:min(len(users), 5)] {
			names = append(names, of.Kind+" "+of.Name)
		}
		c.Message = "Used by " + strings.Join(names, ", ")
		if more := len(users) - len(names); more > 0 {
			c.Message += fmt.Sprintf(" and %d others", more)
		}
	}
	w.again("config/"+k.Namespace+"/"+k.Name+"/"+reason, c, 1)
}
