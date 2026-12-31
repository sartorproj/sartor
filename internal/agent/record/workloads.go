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
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unique"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/redact"
)

const (
	revisionAnnotation = "deployment.kubernetes.io/revision"
	deadlineExceeded   = "ProgressDeadlineExceeded"

	// maxKept is how many fields of an object are told apart. Only operators have
	// objects with more.
	maxKept = 2000

	// backfillFor is how far back rollouts are looked for when the server has nothing of
	// the cluster, and maxBackfill how many are sent.
	backfillFor = 7 * 24 * time.Hour
	maxBackfill = 2000
	// backfillAgain is how much before the last change that the server has. The agent can
	// have stopped before it sent an earlier one.
	backfillAgain = time.Hour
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
	late    bool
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
		next.configs = configsOf(o.Object["spec"])
	}
	manager, touched := managerOf(o)
	next.touched = touched
	w.workloads[k] = next
	switch {
	case old == nil:
		next.revision, next.rolledOut = o.GetAnnotations()[revisionAnnotation], imagesOf(next.fields)
		if !live {
			// The end of a rollout that goes on is still to come.
			updated, _, _ := unstructured.NestedInt64(o.Object, "status", "updatedReplicas")
			if all, _, _ := unstructured.NestedInt64(o.Object, "status", "replicas"); k.Kind == kindDeployment && all > updated {
				next.rolling = next.revision
			}
			// The images can be those of a rollout that has not started yet. Which ones it
			// replaces isn't known then.
			observed, _, _ := unstructured.NestedInt64(o.Object, "status", "observedGeneration")
			if paused, _, _ := unstructured.NestedBool(o.Object, "spec", "paused"); paused || observed < o.GetGeneration() {
				next.rolledOut = nil
			}
			return
		}
		next.rolledOut = nil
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
	wanted, done, message := number("spec", "replicas"), false, ""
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
	end := func(reason string) {
		c := changeOf(rollout, r.now(), k, &k)
		c.Id, c.Revision, c.Reason, c.Message = rolloutID(o.GetUID(), w.rolling, reason), w.rolling, reason, textOf(message)
		available := "availableReplicas"
		if k.Kind == kindDaemonSet {
			available = "numberAvailable"
		}
		value := strconv.FormatInt(number("status", available), 10)
		c.Fields = withReplicas([]*agentv1.FieldChange{{Path: "status." + available, After: &value}}, w.fields)
		r.put(c)
	}
	switch {
	case done:
		message = ""
		end("Completed")
		w.rolling = ""
	case message != "" && !w.late:
		w.late = true
		end(deadlineExceeded)
	}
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

// maxText is how long a message can be.
const maxText = 512

// textOf returns a message without what may be a credential or personal. Names of Secrets
// stay: a missing one is often why a rollout fails.
func textOf(message string) string {
	if len(message) > 8<<10 {
		message = message[:8<<10]
	}
	message, _ = redact.Log(strings.ToValidUTF8(message, "\uFFFD"))
	if len(message) <= maxText {
		return message
	}
	const more = "…"
	return strings.ToValidUTF8(message[:maxText-len(more)], "") + more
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
	}
	images := imagesOf(w.hasher.fieldsOf(owner.Kind, "spec", mapAt(o.Object, "data", "spec")))
	w.rollout(owner, uid, of, strconv.FormatInt(revision, 10), images, w.now())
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

// Backfill looks for the rollouts since the last change that the server has, once for
// every process. known is nil when it has none.
func (r *Recorder) Backfill(known *time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.backfilled {
		return
	}
	since := r.now().Add(-backfillFor)
	if known != nil && known.Add(-backfillAgain).After(since) {
		since = known.Add(-backfillAgain)
	}
	r.look(since)
	r.backfilled = true
}

// backfill records the rollouts since then from the objects they left. It returns false
// when it has to be tried again.
func (r *Recorder) backfill(ctx context.Context, since time.Time) (ok bool) {
	var found []*agentv1.RecordedChange
	for _, resource := range []string{"replicasets", "controllerrevisions"} {
		client := r.client.Resource(schema.GroupVersionResource{Group: groupApps, Version: "v1", Resource: resource})
		for next := ""; ; {
			list, err := client.List(ctx, metav1.ListOptions{Limit: 250, Continue: next})
			switch {
			case apierrors.IsForbidden(err):
				r.log.Info("Can't look for earlier rollouts: missing permission", "kind", resource)
				list = &unstructured.UnstructuredList{}
			case err != nil:
				r.log.V(1).Info("Can't look for earlier rollouts, trying again", "kind", resource, "reason", err.Error())
				return false
			}
			for i := range list.Items {
				if c := r.earlier(&list.Items[i], since); c != nil {
					found = append(found, c)
				}
			}
			if next = list.GetContinue(); next == "" {
				break
			}
		}
	}
	slices.SortFunc(found, func(a, b *agentv1.RecordedChange) int { return a.GetAt().AsTime().Compare(b.GetAt().AsTime()) })
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range found[max(0, len(found)-maxBackfill):] {
		r.put(c)
	}
	return true
}

func (r *Recorder) earlier(o *unstructured.Unstructured, since time.Time) *agentv1.RecordedChange {
	at := o.GetCreationTimestamp().Time
	owner, uid, ok := ownerOf(o)
	if !ok || at.Before(since) {
		return nil
	}
	revision, template := o.GetAnnotations()[revisionAnnotation], mapAt(o.Object, "spec", "template")
	if o.GetKind() == "ControllerRevision" {
		n, _, _ := unstructured.NestedInt64(o.Object, "revision")
		revision, template = strconv.FormatInt(n, 10), mapAt(o.Object, "data", "spec", "template")
	}
	if revision == "" {
		return nil
	}
	c := &agentv1.RecordedChange{
		Id: rolloutID(uid, revision, "start"), At: timestamppb.New(at), Kind: rollout, Object: owner.Proto(), Workload: owner.Proto(),
		Revision: revision, Reason: "Started", Backfilled: true,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c.Fields = imageFields(nil, imagesOf(r.hasher.fieldsOf(owner.Kind, "spec.template", template)))
	return c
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

// ownConfigs are ConfigMaps that Kubernetes writes itself, one for every namespace or all
// the time.
var ownConfigs = map[string]bool{"kube-root-ca.crt": true, "openshift-service-ca.crt": true, "cluster-autoscaler-status": true}

const leaderAnnotation = "control-plane.alpha.kubernetes.io/leader"

func (w configMaps) known(fn func(agentlink.Key)) {
	for k := range w.configMaps {
		fn(k)
	}
}

func (w configMaps) deleted(k agentlink.Key) {
	if _, ok := w.configMaps[k]; !ok {
		return
	}
	delete(w.configMaps, k)
	w.record(k, reasonDeleted, "", nil, w.now())
}

func (w configMaps) seen(o *unstructured.Unstructured, live bool) {
	k := keyOf(o)
	if _, elects := o.GetAnnotations()[leaderAnnotation]; elects || ownConfigs[k.Name] {
		return
	}
	old, known := w.configMaps[k]
	next := append(w.hasher.fieldsOf(kindConfigMap, "binaryData", o.Object["binaryData"]), w.hasher.fieldsOf(kindConfigMap, "data", o.Object["data"])...)
	w.configMaps[k] = next
	manager, touched := managerOf(o)
	switch {
	case !known && live:
		w.record(k, reasonCreated, manager, nil, w.timeOf(o.GetCreationTimestamp().Time))
	case known:
		if fields := diff(old, next); len(fields) > 0 {
			at := w.now()
			if at.Sub(touched) < time.Minute {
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
