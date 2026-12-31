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
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
)

const (
	// backfillFor is how far back rollouts are looked for when the server has nothing of
	// the cluster, and maxBackfill how many are sent.
	backfillFor = 7 * 24 * time.Hour
	maxBackfill = 2000
	// backfillAgain is how much before the last change that the server has. The agent can
	// have stopped before it sent an earlier one.
	backfillAgain = time.Hour

	historyAnnotation = "deployment.kubernetes.io/revision-history"

	// timeUnknown is the message of a rollout that has the time of the one before it.
	timeUnknown = "The exact time isn't known, only that it was after this."
)

// missed is a rollout that happened after from, when nobody was watching.
type missed struct {
	change *agentv1.RecordedChange
	from   time.Time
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
	if known != nil {
		r.knownAt = *known
		if known.Add(-backfillAgain).After(since) {
			since = known.Add(-backfillAgain)
		}
	}
	r.look(since)
	r.backfilled = true
}

// backfill records the rollouts since then from the objects they left, and those that were
// missed. It returns false when it has to be tried again.
func (r *Recorder) backfill(ctx context.Context, since time.Time) (ok bool) {
	r.mu.Lock()
	missing, knownAt := r.missed, r.knownAt
	r.missed = map[string]missed{}
	r.mu.Unlock()
	defer func() {
		if ok {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		for id, m := range missing {
			r.missed[id] = m
		}
	}()
	owners := map[types.UID][]left{}
	for _, resource := range []string{"replicasets", "controllerrevisions"} {
		client := r.client.Resource(schema.GroupVersionResource{Group: groupApps, Version: "v1", Resource: resource})
		for next := ""; ; {
			list, err := client.List(ctx, metav1.ListOptions{Limit: page, Continue: next})
			switch {
			case apierrors.IsForbidden(err):
				r.log.Info("Can't look for earlier rollouts: missing permission", "kind", resource)
				list = &unstructured.UnstructuredList{}
			case err != nil:
				r.log.V(1).Info("Can't look for earlier rollouts, trying again", "kind", resource, "reason", err.Error())
				return false
			}
			for i := range list.Items {
				if l, ok := r.leftOf(&list.Items[i]); ok {
					owners[l.uid] = append(owners[l.uid], l)
				}
			}
			if next = list.GetContinue(); next == "" {
				break
			}
		}
	}
	var found []*agentv1.RecordedChange
	for _, list := range owners {
		acts := activations(list)
		for i := range acts {
			// One whose time isn't known was after the one before it. That one may be
			// stored with the time when the agent saw it, which is later than when it
			// was made, so this one is at least that of the last stored change.
			if a := &acts[i]; a.after && !knownAt.IsZero() && a.at.Before(knownAt) &&
				(i+1 == len(acts) || !acts[i+1].at.Before(knownAt)) {
				a.at = knownAt
			}
		}
		for _, a := range acts {
			c := a.change()
			if m, ok := missing[c.GetId()]; ok {
				c.Fields = m.change.GetFields() // They have what was replaced too.
				if c.GetMessage() != "" && a.at.Before(m.from) {
					c.At = timestamppb.New(m.from)
				}
				delete(missing, c.GetId())
			} else if a.at.Before(since) {
				continue
			}
			found = append(found, c)
		}
	}
	for _, m := range missing {
		m.change.At, m.change.Backfilled, m.change.Message = timestamppb.New(m.from), true, timeUnknown
		found = append(found, m.change)
	}
	slices.SortStableFunc(found, func(a, b *agentv1.RecordedChange) int { return a.GetAt().AsTime().Compare(b.GetAt().AsTime()) })
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range found[max(0, len(found)-maxBackfill):] {
		r.put(c)
	}
	return true
}

// left is a ReplicaSet or ControllerRevision.
type left struct {
	owner   agentlink.Key
	uid     types.UID
	created time.Time
	// revisions are the numbers it had, the last one is that of now. It gets a new one when
	// somebody goes back to it.
	revisions []int64
	images    []field
}

func (r *Recorder) leftOf(o *unstructured.Unstructured) (left, bool) {
	l := left{created: o.GetCreationTimestamp().Time}
	var ok bool
	if l.owner, l.uid, ok = ownerOf(o); !ok {
		return l, false
	}
	template := mapAt(o.Object, "spec", "template")
	if o.GetKind() == "ControllerRevision" {
		n, _, _ := unstructured.NestedInt64(o.Object, "revision")
		l.revisions, template = []int64{n}, mapAt(o.Object, "data", "spec", "template")
	} else {
		numbers := strings.Split(o.GetAnnotations()[historyAnnotation], ",")
		for _, number := range append(numbers, o.GetAnnotations()[revisionAnnotation]) {
			if n, err := strconv.ParseInt(strings.TrimSpace(number), 10, 64); err == nil {
				l.revisions = append(l.revisions, n)
			}
		}
	}
	if len(l.revisions) == 0 {
		return l, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	l.images = imagesOf(r.hasher.fieldsOf(l.owner.Kind, "spec.template", template))
	return l, true
}

// activation is when a revision became the one that a workload has.
type activation struct {
	*left
	revision int64
	at       time.Time
	// after says that it was some time after at.
	after bool
}

// activations returns those of a workload in their order. Kubernetes only keeps when a
// revision was made, and that is when it became active, unless a later one is older.
func activations(list []left) []activation {
	var out []activation
	for i := range list {
		for j, n := range list[i].revisions {
			out = append(out, activation{left: &list[i], revision: n, at: list[i].created, after: j > 0})
		}
	}
	slices.SortFunc(out, func(a, b activation) int { return int(a.revision - b.revision) })
	for i := range out[:max(0, len(out)-1)] {
		if a, b := &out[i], &out[i+1]; b.after || b.at.Before(a.at) {
			b.after = true
			if b.at.Before(a.at) {
				b.at = a.at
			}
		}
	}
	return out
}

func (a activation) change() *agentv1.RecordedChange {
	revision := strconv.FormatInt(a.revision, 10)
	c := &agentv1.RecordedChange{
		Id: rolloutID(a.uid, revision, "start"), At: timestamppb.New(a.at), Kind: rollout, Object: a.owner.Proto(), Workload: a.owner.Proto(),
		Revision: revision, Reason: "Started", Backfilled: true, Fields: imageFields(nil, a.images),
	}
	if a.after {
		c.Message = timeUnknown
	}
	return c
}
