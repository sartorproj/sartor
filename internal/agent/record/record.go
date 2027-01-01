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

// Package record notes what changes in a cluster: rollouts, settings of workloads and
// autoscalers, ConfigMaps, nodes and the warnings of Kubernetes. It says what changed and
// only for a few fields how. Values of environment variables, arguments and ConfigMaps
// never leave it.
package record

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	rollout    = agentv1.ChangeKind_CHANGE_KIND_ROLLOUT
	spec       = agentv1.ChangeKind_CHANGE_KIND_SPEC
	config     = agentv1.ChangeKind_CHANGE_KIND_CONFIG
	kubernetes = agentv1.ChangeKind_CHANGE_KIND_KUBERNETES_EVENT
	oomPatch   = agentv1.ChangeKind_CHANGE_KIND_OOM_PATCH
	node       = agentv1.ChangeKind_CHANGE_KIND_NODE
)

const (
	groupApps        = "apps"
	kindDeployment   = "Deployment"
	kindStatefulSet  = "StatefulSet"
	kindDaemonSet    = "DaemonSet"
	kindHPA          = "HorizontalPodAutoscaler"
	kindScaledObject = "ScaledObject"
	kindConfigMap    = "ConfigMap"
	kindNode         = "Node"
)

// The reasons of changes that Kubernetes has no word for.
const (
	reasonCreated = "Created"
	reasonDeleted = "Deleted"
)

const (
	// alive is how often the server hears that nothing changed.
	alive = time.Minute

	// page is how many objects are listed at once, and largePage how many ConfigMaps, which
	// can have 1 MiB each.
	page      = 250
	largePage = 10

	// eventsKept is after how long a break events can be missing in a new list. Kubernetes
	// keeps them for an hour, unless that was changed.
	eventsKept = 30 * time.Minute
)

// Recorder records changes. Its collectors have to run, and Run too.
type Recorder struct {
	client  dynamic.Interface
	configs bool
	log     logr.Logger
	now     func() time.Time
	// tick is how often it looks for what is due.
	tick time.Duration

	// own are the collectors that only the recorder needs.
	own     []*collect.Collector
	mu      sync.Mutex
	hasher  hasher
	watches []*watched
	buffer  buffer
	repeats map[string]*repeat
	// since is when everything was being watched, or the zero time.
	since time.Time
	gaps  []*gap
	// sentAt is when the last batch was sent on this connection.
	sentAt time.Time
	// pendingSent is what that batch said about changes that were still to come, or nil.
	pendingSent *agentv1.RecordingGap

	workloads   map[agentlink.Key]*workload
	waiting     map[agentlink.Key]early
	revisions   map[agentlink.Key]int64
	autoscalers map[agentlink.Key]*autoscaler
	configMaps  map[agentlink.Key][]field
	// configFields is how many fields are in configMaps, and maxConfigFields how many can be.
	configFields, maxConfigFields int
	events                        map[agentlink.Key]int64
	nodes                         map[string]nodeState

	// relisting is since when the watch was broken of which everything is listed again now,
	// or the zero time.
	relisting time.Time
	// missed are the rollouts that were found that way. Backfill knows when they were.
	missed map[string]missed
	// ignored are the ConfigMaps of the agent.
	ignored map[agentlink.Key]bool
	// lookSince is since when to look for rollouts, or nil when there is no need.
	lookSince  *time.Time
	backfilled bool
	// knownAt is when the last change that the server has happened, or the zero time.
	knownAt time.Time
}

// New returns a recorder that also watches the collectors of workloads and autoscalers
// in others. configs says whether to record which keys of ConfigMaps change.
func New(client dynamic.Interface, others []*collect.Collector, configs bool, log logr.Logger) *Recorder {
	r := &Recorder{
		client: client, configs: configs, log: log, now: time.Now, tick: 5 * time.Second,
		hasher: newHasher(), buffer: newBuffer(), repeats: map[string]*repeat{},
		workloads: map[agentlink.Key]*workload{}, waiting: map[agentlink.Key]early{}, revisions: map[agentlink.Key]int64{}, autoscalers: map[agentlink.Key]*autoscaler{},
		configMaps: map[agentlink.Key][]field{}, events: map[agentlink.Key]int64{}, nodes: map[string]nodeState{}, missed: map[string]missed{},
		maxConfigFields: maxConfigFields, ignored: map[agentlink.Key]bool{},
	}
	for _, c := range others {
		switch {
		case c.Kind == kindHPA || c.Kind == kindScaledObject:
			r.watch(c, autoscalers{r, c}, spec)
		case c.Group == groupApps && c.Capability == collect.CapabilityWorkload:
			r.watch(c, workloads{r, c}, rollout, spec)
		// Jobs come and go all the time, and don't change.
		case c.Capability == collect.CapabilityTargetKind && c.Kind != "Job":
			r.watch(c, workloads{r, c}, spec)
		}
	}
	r.add(targetkind.Object{Group: groupApps, Kind: "ControllerRevision", Resource: "controllerrevisions"}, "", page, revisions{r}, rollout)
	r.add(targetkind.Object{Kind: "Event", Resource: "events"}, "type=Warning", page, events{r}, kubernetes).keeps = eventsKept
	r.add(targetkind.Object{Kind: kindNode, Resource: "nodes"}, "", page, nodes{r}, node)
	if configs {
		r.add(targetkind.Object{Kind: kindConfigMap, Resource: "configmaps"}, "", largePage, configMaps{r}, config)
	}
	return r
}

func (r *Recorder) watch(c *collect.Collector, h handler, kinds ...agentv1.ChangeKind) *watched {
	w := &watched{r: r, collector: c, handler: h, kinds: kinds}
	r.watches = append(r.watches, w)
	c.Observe(w)
	return w
}

func (r *Recorder) add(o targetkind.Object, selector string, pageSize int64, h handler, kinds ...agentv1.ChangeKind) *watched {
	o.Versions = []string{"v1"}
	c := collect.Observed(o, agentlink.CapabilityChanges, selector, pageSize, nil)
	r.own = append(r.own, c)
	return r.watch(c, h, kinds...)
}

// IgnoreConfigMaps leaves out those in which the agent keeps something, because they change
// all the time. It goes by their names, because anybody who can edit a ConfigMap can label it.
func (r *Recorder) IgnoreConfigMaps(namespace string, names ...string) {
	for _, name := range names {
		r.ignored[agentlink.Key{Kind: kindConfigMap, Namespace: namespace, Name: name}] = true
	}
}

// Collectors returns those that only the recorder needs.
func (r *Recorder) Collectors() []*collect.Collector { return r.own }

// Run does what doesn't happen by itself until ctx is done.
func (r *Recorder) Run(ctx context.Context) {
	ticker := time.NewTicker(r.tick)
	defer ticker.Stop()
	for {
		r.mu.Lock()
		r.settle()
		r.flush()
		since := r.lookSince
		if r.since.IsZero() {
			since = nil // The images of workloads aren't known yet.
		} else {
			r.lookSince = nil
		}
		r.mu.Unlock()
		if since != nil && !r.backfill(ctx, *since) {
			r.mu.Lock()
			r.look(*since)
			r.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// look makes Run look for rollouts since then.
func (r *Recorder) look(since time.Time) {
	if r.lookSince == nil || since.Before(*r.lookSince) {
		r.lookSince = &since
	}
}

// settle notes when every kind was read once, or couldn't be.
func (r *Recorder) settle() {
	if !r.since.IsZero() {
		return
	}
	for _, w := range r.watches {
		if !w.collector.Status().Settled {
			return
		}
	}
	// PostgreSQL keeps no nanoseconds, and the server compares it.
	r.since = r.now().Truncate(time.Millisecond)
	if !r.configs {
		r.gaps = append(r.gaps, &gap{from: r.since, kinds: []agentv1.ChangeKind{config}, reason: reasonOff})
	}
	for _, w := range r.watches {
		switch {
		case w.collector.Status().State == agentv1.CollectorState_COLLECTOR_STATE_NOT_INSTALLED:
			w.listed, w.broken = true, time.Time{} // What comes later is new.
		case !w.listed || !w.broken.IsZero():
			w.broken = r.since
		}
	}
	r.log.Info("Recording changes in the cluster", "configMaps", r.configs)
}

// handler records the changes of a kind.
type handler interface {
	// seen gets every object. live is false while everything is listed for the first
	// time, when nothing is a change.
	seen(o *unstructured.Unstructured, live bool)
	deleted(k agentlink.Key)
	// known calls fn for all objects that were seen.
	known(fn func(agentlink.Key))
}

// watched passes on the objects of a collector, and notes when it lost some.
type watched struct {
	r         *Recorder
	collector *collect.Collector
	handler   handler
	kinds     []agentv1.ChangeKind

	listed bool
	// active is when the watch worked for sure.
	active time.Time
	// broken is since when it doesn't, or the zero time.
	broken time.Time
	// gap is the one that the server is told about, or nil.
	gap *gap
	// keeps is after how long a break something can be missing in a new list, or 0 if it
	// always can.
	keeps time.Duration
}

var _ collect.Observer = (*watched)(nil)

func (w *watched) Seen(o *unstructured.Unstructured) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	if w.listed {
		w.r.relisting = w.broken
	}
	w.handler.seen(o, w.listed)
	w.r.relisting = time.Time{}
}

func (w *watched) Deleted(k agentlink.Key) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	w.active = w.r.now()
	w.handler.deleted(k)
}

func (w *watched) Listed(there map[agentlink.Key]bool) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	var gone []agentlink.Key
	w.handler.known(func(k agentlink.Key) {
		if !there[k] {
			gone = append(gone, k)
		}
	})
	for _, k := range gone {
		w.handler.deleted(k)
	}
	if w.listed && slices.Contains(w.kinds, rollout) {
		from := w.active
		if !w.broken.IsZero() {
			from = w.broken
		}
		w.r.look(from)
	}
	lost := w.listed || w.gap != nil
	if away := w.r.now().Sub(w.broken); w.listed && away >= 0 && away < w.keeps {
		lost = false
	}
	w.back(lost)
	w.listed, w.active = true, w.r.now()
}

func (w *watched) Watching(ok bool) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	switch {
	case ok:
		w.back(false)
		w.active = w.r.now()
	case w.broken.IsZero():
		w.broken = w.r.now().Truncate(time.Millisecond)
	}
}

// repeat is something that happens again and again. The first one is recorded at once,
// and those within some time after it as one more.
type repeat struct {
	until time.Time
	// since is when the first of change was.
	since  time.Time
	change *agentv1.RecordedChange
	count  uint32
	// more is how many fields change doesn't have, and atLeast that there can be others.
	more    int
	atLeast bool
}

// repeatWithin is how long the same is recorded once.
const repeatWithin = 5 * time.Minute

// maxRepeats is how many different things can be repeated at once.
const maxRepeats = 20_000

// again records c, which happened count times, unless the same with this key was there
// shortly before.
func (r *Recorder) again(key string, c *agentv1.RecordedChange, count uint32) {
	w := r.repeats[key]
	if w == nil {
		if len(r.repeats) < maxRepeats {
			r.repeats[key] = &repeat{until: r.now().Add(repeatWithin)}
		}
		c.Count = count
		r.put(c)
		return
	}
	if at := c.GetAt().AsTime(); w.change == nil || at.Before(w.since) {
		w.since = at
	}
	c.Fields = union(w.change.GetFields(), c.GetFields())
	if more := len(c.GetFields()) - maxFields; more > 0 {
		// Those that were left out before can be the same.
		w.atLeast = w.atLeast || w.more > 0
		w.more, c.Fields = max(w.more, more), slices.Clone(c.GetFields()[:maxFields])
	}
	w.change, w.count = c, w.count+count
}

func union(a, b []*agentv1.FieldChange) []*agentv1.FieldChange {
	for _, f := range a {
		if !slices.ContainsFunc(b, func(o *agentv1.FieldChange) bool { return o.GetPath() == f.GetPath() }) {
			b = append(b, f)
		}
	}
	slices.SortFunc(b, func(x, y *agentv1.FieldChange) int { return strings.Compare(x.GetPath(), y.GetPath()) })
	return b
}

// flush records what was repeated for long enough.
func (r *Recorder) flush() {
	now := r.now()
	maps.DeleteFunc(r.waiting, func(_ agentlink.Key, w early) bool { return now.Sub(w.at) >= waitFor })
	for key, w := range r.repeats {
		if now.Before(w.until) {
			continue
		}
		if w.count == 0 {
			delete(r.repeats, key)
			continue
		}
		w.change.Count = w.count
		if w.more > 0 {
			note := otherFields(w.more)
			if w.atLeast {
				note = "at least " + note
			}
			w.change.Message = strings.TrimSpace(w.change.GetMessage() + " " + note)
		}
		r.put(w.change)
		*w = repeat{until: now.Add(repeatWithin)}
	}
}

// changeOf returns a change that is new.
func changeOf(kind agentv1.ChangeKind, at time.Time, object agentlink.Key, workload *agentlink.Key) *agentv1.RecordedChange {
	c := &agentv1.RecordedChange{Id: uuid.NewString(), At: timestamppb.New(at), Kind: kind, Object: object.Proto()}
	if workload != nil {
		c.Workload = workload.Proto()
	}
	return c
}

func (r *Recorder) put(c *agentv1.RecordedChange) {
	fields, more := limitFields(c.GetFields())
	c.Fields = fields
	if more != "" {
		c.Message = strings.TrimSpace(c.GetMessage() + " " + more)
	}
	r.buffer.add(c)
}

// OOMPatched records that the agent raised the memory limit of a container.
func (r *Recorder) OOMPatched(namespace, kind, name, container, before, after string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := agentlink.Key{Group: groupApps, Kind: kind, Namespace: namespace, Name: name}
	c := changeOf(oomPatch, r.now(), k, &k)
	f := &agentv1.FieldChange{Path: "spec.template.spec.containers[name=" + container + "].resources.limits.memory", After: &after}
	if before != "" {
		f.Before = &before
	}
	c.Reason, c.Fields = "OOMKilled", []*agentv1.FieldChange{f}
	r.put(c)
}

// Connected prepares for another connection. What the server didn't confirm is sent again.
func (r *Recorder) Connected() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buffer.again()
	for _, g := range r.gaps {
		g.sent = 0
	}
	r.sentAt, r.pendingSent = time.Time{}, nil
}

// Confirmed forgets what was sent in messages up to this number.
func (r *Recorder) Confirmed(number uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buffer.confirm(number)
	r.confirmGaps(number)
}

// Next returns what to send in the message with this number, or nil if nothing is due.
func (r *Recorder) Next(size int, number uint64) (batch *agentv1.ChangeBatch, more bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.since.IsZero() {
		return nil, false
	}
	batch = &agentv1.ChangeBatch{RecordingSince: timestamppb.New(r.since)}
	more = r.buffer.take(batch, size, number)
	gaps, news := r.takeGaps()
	pending := r.pending()
	if pending != nil {
		gaps = append(gaps, pending)
	}
	news = news || pending != nil && (r.pendingSent == nil || pending.GetFrom().AsTime().Before(r.pendingSent.GetFrom().AsTime()) ||
		slices.ContainsFunc(pending.GetKinds(), func(k agentv1.ChangeKind) bool { return !slices.Contains(r.pendingSent.GetKinds(), k) }))
	if len(batch.GetChanges()) == 0 && batch.GetDropped() == 0 && !news && r.now().Sub(r.sentAt) < alive {
		return nil, false
	}
	batch.Gaps, r.pendingSent = gaps, pending
	r.sentGaps(number)
	r.sentAt = r.now()
	return batch, more
}

// newer reports whether an object is newer than the one with the other version, which
// it isn't when a list comes from a server that is behind.
func newer(version, than string) bool {
	a, errA := strconv.ParseUint(version, 10, 64)
	b, errB := strconv.ParseUint(than, 10, 64)
	return errA != nil || errB != nil || a > b
}
