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

// Package collect keeps a reduced copy of the objects in a cluster that an
// analysis needs. It only reads, and what it leaves out never leaves this package:
// environment variables, commands, arguments and everything that isn't listed
// here.
package collect

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/gitops/owner"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// What collectors are for. A name changes when the server can't do with the old
// content what it could with the new one.
const (
	CapabilityWorkload     = "collector.workload/v1"
	CapabilityTargetKind   = "collector.target-kind/v1"
	CapabilityQuota        = "collector.quota/v1"
	CapabilityHPA          = "collector.hpa-spec/v1"
	CapabilityHPAStatus    = "collector.hpa-status/v1"
	CapabilityVPA          = "collector.vpa/v1"
	CapabilityScaledObject = "collector.scaled-object/v1"
	CapabilityTailoring    = "collector.tailoring/v1"
	CapabilityFlux         = "collector.flux/v1"
	// CapabilityTailoringStatus is what a controller has left in the status.
	CapabilityTailoringStatus = "collector.tailoring-status/v1"
	CapabilityNamespace       = "collector.namespace/v1"
	// CapabilityApplied is about changes in the cluster. Only an agent that makes them
	// has it.
	CapabilityApplied = "collector.applied/v1"
)

// Capabilities are all of them, also when the agent doesn't have the collectors of
// Kargo turned on.
func Capabilities() []string {
	return []string{
		CapabilityWorkload, CapabilityTargetKind, CapabilityQuota, CapabilityHPA, CapabilityHPAStatus, CapabilityVPA,
		CapabilityScaledObject, CapabilityTailoring, CapabilityFlux, CapabilityNamespace, CapabilityTailoringStatus,
		agentlink.CapabilityKargo,
	}
}

const (
	groupApps   = "apps"
	groupSartor = "autoscaling.sartorproj.io"
)

// Collector keeps the objects of one kind.
type Collector struct {
	targetkind.Object
	Capability string

	// pageSize is how many objects are listed at once, or 0 for the default, which can
	// be all of them.
	pageSize int64
	// selector limits by fields which objects are read.
	selector string
	observer Observer
	// paged is for collectors that keep nothing: the observer gets one page after the other.
	paged  bool
	reduce func(*unstructured.Unstructured) reduced
	// skip is true for objects that are never sent.
	skip func(*unstructured.Unstructured) bool

	// sink gets the objects of the reflector. Nil means the Collector itself.
	sink cache.TransformingStore

	mu      sync.Mutex
	status  Status
	objects map[agentlink.Key]*Item
	omitted map[agentlink.Key]bool
}

// Observer sees the objects as they are in the cluster, with everything that isn't sent.
// It is never called twice at once for a collector, and must not keep the objects.
type Observer interface {
	// Seen is called for every object of a list, and for every one that is new or changed.
	Seen(*unstructured.Unstructured)
	Deleted(agentlink.Key)
	// Listed is called after everything was listed. What isn't in there is gone.
	Listed(there map[agentlink.Key]bool)
	// Watching is called with false when a watch ended, and before every new one, and with
	// true when that goes on where the last one ended. The API server accepts a watch before
	// it finds out that it can't go on from there, so true comes a little later.
	Watching(ok bool)
}

// Observe passes on what the collector reads. It must be called before the collector is
// used.
func (c *Collector) Observe(o Observer) { c.observer = o }

// Observed returns a collector for the objects with these fields, or for all if selector is
// empty. It keeps and sends nothing itself. At most pageSize objects are in memory at once
// while they are listed.
func Observed(o targetkind.Object, capability, selector string, pageSize int64, observer Observer) *Collector {
	c := newCollector(o, capability, fields())
	c.skip = func(*unstructured.Unstructured) bool { return true }
	c.pageSize, c.selector, c.observer, c.paged = pageSize, selector, observer, true
	return c
}

// Status is what a collector is doing.
type Status struct {
	State   agentv1.CollectorState
	Version string
	Message string
	Count   int
	Omitted int
	// Settled is true after the first attempt to read the kind.
	Settled bool
}

// Item is an object as it is sent.
type Item struct {
	metav1.ObjectMeta // for the store of the reflector

	Key    agentlink.Key
	Object *agentv1.Object
	// Stable changes when something else than the volatile parts of the object
	// changes.
	Stable [sha256.Size]byte
	// Size is that of Object. An item without Object is too large.
	Size int

	skipped bool
}

// All returns the collectors for the kinds that Sartor knows, except those of Kargo.
func All(registry *targetkind.Registry) []*Collector {
	v := variables(registry.Variables())
	simple := func(capability, group, kind, resource string, reduce func(*unstructured.Unstructured) reduced, versions ...string) *Collector {
		return newCollector(targetkind.Object{Group: group, Kind: kind, Resource: resource, Versions: versions}, capability, reduce)
	}
	out := slices.Grow([]*Collector{
		simple(CapabilityWorkload, groupApps, "Deployment", "deployments", v.workload, "v1"),
		simple(CapabilityWorkload, groupApps, "StatefulSet", "statefulsets", v.workload, "v1"),
		simple(CapabilityWorkload, groupApps, "DaemonSet", "daemonsets", v.workload, "v1"),
		simple(CapabilityNamespace, "", "Namespace", "namespaces", fields(), "v1"),
		simple(CapabilityQuota, "", "ResourceQuota", "resourcequotas", changing([]string{fieldStatus}, fieldSpec), "v1"),
		simple(CapabilityQuota, "", "LimitRange", "limitranges", fields(fieldSpec), "v1"),
		simple(CapabilityHPA, "autoscaling", "HorizontalPodAutoscaler", "horizontalpodautoscalers",
			changing([]string{fieldStatus}, fieldSpec), "v2"),
		simple(CapabilityVPA, "autoscaling.k8s.io", "VerticalPodAutoscaler", "verticalpodautoscalers",
			fields("spec.targetRef", "spec.updatePolicy", "spec.resourcePolicy"), "v1"),
		simple(CapabilityScaledObject, "keda.sh", "ScaledObject", "scaledobjects", scaledObject, "v1alpha1"),
		simple(CapabilityTailoring, groupSartor, "Tailoring", "tailorings", fields(fieldSpec), "v1alpha1"),
		simple(CapabilityTailoring, groupSartor, "FitProfile", "fitprofiles", fields(fieldSpec), "v1alpha1"),
	}, len(registry.Definitions())+len(registry.Intermediates())+len(owner.FluxKinds))
	// It is another object than the Tailoring, because it changes with each analysis
	// of a controller, and hardly ever without one.
	left := simple(CapabilityTailoringStatus, groupSartor, agentlink.KindTailoringStatus, "tailorings", controllerStatus, "v1alpha1")
	left.skip = func(obj *unstructured.Unstructured) bool { return ControllerMark(obj) == "" }
	out = append(out, left)
	for _, d := range registry.Definitions() {
		c := newCollector(d.Object, CapabilityTargetKind, v.target(d))
		if d.Group == "batch" && d.Kind.Kind == "Job" {
			// A CronJob makes new ones all the time, and is the target itself.
			c.skip = func(obj *unstructured.Unstructured) bool { return metav1.GetControllerOf(obj) != nil }
		}
		out = append(out, c)
	}
	for _, i := range registry.Intermediates() {
		out = append(out, newCollector(i.Object, CapabilityTargetKind, v.intermediate(i)))
	}
	for _, k := range owner.FluxKinds {
		out = append(out, newCollector(k, CapabilityFlux, flux))
	}
	return out
}

// Applied returns the collector for what the agent has changed in the cluster.
func Applied() *Collector {
	return newCollector(targetkind.Object{Group: groupSartor, Kind: "AppliedResources", Resource: "appliedresources", Versions: []string{"v1alpha1"}},
		CapabilityApplied, fields("stopped", "stoppedBy", "paused", "pausedBy", "agentPaused", "brakeRevision", "undoneAt", "notices", "workloads"))
}

func newCollector(o targetkind.Object, capability string, reduce func(*unstructured.Unstructured) reduced) *Collector {
	return &Collector{
		Object: o, Capability: capability, reduce: reduce, skip: func(*unstructured.Unstructured) bool { return false },
		objects: map[agentlink.Key]*Item{}, omitted: map[agentlink.Key]bool{},
	}
}

// Status returns what the collector is doing.
func (c *Collector) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.status
	s.Count, s.Omitted = len(c.objects)+len(c.omitted), len(c.omitted)
	return s
}

// Items calls fn for every object that can be sent.
func (c *Collector) Items(fn func(*Item)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, i := range c.objects {
		fn(i)
	}
}

// set changes the status, and forgets the objects if drop is true.
func (c *Collector) set(state agentv1.CollectorState, version, message string, drop bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status.State, c.status.Version, c.status.Message, c.status.Settled = state, version, message, true
	if drop {
		clear(c.objects)
		clear(c.omitted)
	}
}

func (c *Collector) empty(obj *unstructured.Unstructured) *Item {
	return &Item{
		Key:        agentlink.Key{Group: c.Group, Kind: c.Kind, Namespace: obj.GetNamespace(), Name: obj.GetName()},
		ObjectMeta: metav1.ObjectMeta{Namespace: obj.GetNamespace(), Name: obj.GetName()},
	}
}

// item reduces an object. It returns an error for one that is not sent at all.
func (c *Collector) item(obj *unstructured.Unstructured) (*Item, error) {
	i := c.empty(obj)
	key := i.Key
	r := c.reduce(obj)
	kept := withMetadata(obj, r.content)
	if r.bare {
		unstructured.RemoveNestedField(kept, "metadata", "labels")
		unstructured.RemoveNestedField(kept, "metadata", "ownerReferences")
	}
	content, err := encode(kept)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	o := &agentv1.Object{Key: key.Proto(), Version: obj.GroupVersionKind().Version, Content: content, Memory: r.memory}
	hash, err := hashOf(o)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	o.Hash = hash[:]
	if i.Size = proto.Size(o); i.Size > agentlink.MaxObject {
		return i, nil
	}
	i.Object, i.Stable = o, hash
	if len(r.volatile) > 0 {
		stable, err := encode(r.withoutVolatile())
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if i.Stable, err = hashOf(&agentv1.Object{Content: stable, Memory: r.memory}); err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	return i, nil
}

// Own returns a collector for objects that the agent makes itself, with Set.
func Own(capability, group, kind string) *Collector {
	c := newCollector(targetkind.Object{Group: group, Kind: kind}, capability, nil)
	c.set(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE, ownVersion, "", false)
	return c
}

const ownVersion = "v1alpha1"

// OwnObject is one of them. A change of something else than Stable isn't sent at once.
type OwnObject struct{ Content, Stable any }

// Set replaces all objects.
func (c *Collector) Set(objects map[agentlink.Key]OwnObject) error {
	items := make(map[agentlink.Key]*Item, len(objects))
	for key, o := range objects {
		content, err := encode(o.Content)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		stable, err := encode(o.Stable)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		i, err := itemWith(key, ownVersion, content)
		if err != nil {
			return err
		}
		i.Stable = sha256.Sum256(stable)
		items[key] = i
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.objects = items
	return nil
}

// itemWith returns an object that isn't one of the cluster.
func itemWith(key agentlink.Key, version string, content []byte) (*Item, error) {
	o := &agentv1.Object{Key: key.Proto(), Version: version, Content: content}
	hash, err := hashOf(o)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	o.Hash = hash[:]
	return &Item{Key: key, Object: o, Stable: hash, Size: proto.Size(o)}, nil
}

func hashOf(o *agentv1.Object) ([sha256.Size]byte, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(o)
	return sha256.Sum256(data), err
}

// encode returns v as JSON that PostgreSQL can keep, which has no NUL characters.
func encode(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil || !bytes.Contains(data, []byte(`\u0000`)) {
		return data, err
	}
	return json.Marshal(withoutNUL(v))
}

func withoutNUL(v any) any {
	clean := func(s string) string { return strings.ReplaceAll(s, "\x00", "\uFFFD") }
	switch v := v.(type) {
	case string:
		return clean(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[clean(k)] = withoutNUL(item)
		}
		return out
	case []any:
		out := slices.Clone(v)
		for i := range out {
			out[i] = withoutNUL(out[i])
		}
		return out
	}
	return v
}

// store lets a reflector write into a Collector.
type store struct{ *Collector }

var _ cache.TransformingStore = store{}

// Transformer implements cache.TransformingStore, so that the objects of a long
// list are reduced one by one.
func (s store) Transformer() cache.TransformFunc { return s.transform }

// transform returns an Item, also for an object that is skipped.
func (s store) transform(obj any) (any, error) {
	if o, ok := obj.(*metav1.PartialObjectMetadata); ok { // from pages
		i := &Item{Key: agentlink.Key{Group: s.Group, Kind: s.Kind, Namespace: o.Namespace, Name: o.Name}, skipped: true}
		i.ObjectMeta = metav1.ObjectMeta{Namespace: o.Namespace, Name: o.Name}
		return i, nil
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return obj, nil // It was transformed already.
	}
	if s.observer != nil {
		s.observer.Seen(u)
	}
	if s.skip(u) {
		i := s.empty(u)
		i.skipped = true
		return i, nil
	}
	return s.item(u)
}

func (s store) Add(obj any) error {
	v, err := s.transform(obj)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(v.(*Item))
	return nil
}

func (s store) Update(obj any) error { return s.Add(obj) }

func (s store) put(i *Item) {
	delete(s.objects, i.Key)
	delete(s.omitted, i.Key)
	switch {
	case i.skipped:
	case i.Object == nil:
		s.omitted[i.Key] = true
	default:
		s.objects[i.Key] = i
	}
}

func (s store) Delete(obj any) error {
	o, ok := obj.(metav1.Object)
	if !ok {
		return fmt.Errorf("unexpected object %T", obj)
	}
	k := agentlink.Key{Group: s.Group, Kind: s.Kind, Namespace: o.GetNamespace(), Name: o.GetName()}
	if s.observer != nil {
		s.observer.Deleted(k)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, k)
	delete(s.omitted, k)
	return nil
}

func (s store) Replace(list []any, _ string) error {
	items := make([]*Item, 0, len(list))
	for _, obj := range list {
		v, err := s.transform(obj)
		if err != nil {
			return err
		}
		items = append(items, v.(*Item))
	}
	s.mu.Lock()
	clear(s.objects)
	clear(s.omitted)
	for _, i := range items {
		s.put(i)
	}
	version := s.status.Version
	s.mu.Unlock()
	s.set(agentv1.CollectorState_COLLECTOR_STATE_ACTIVE, version, "", false)
	if s.observer != nil {
		there := make(map[agentlink.Key]bool, len(items))
		for _, i := range items {
			there[i.Key] = true
		}
		s.observer.Listed(there)
	}
	return nil
}

func (s store) Resync() error { return nil }
