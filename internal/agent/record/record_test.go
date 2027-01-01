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
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agent/forecast"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/targetkind"
)

type tester struct {
	*Recorder
	t       *testing.T
	clock   time.Time
	version int
}

func newTester(t *testing.T, configs bool, earlier ...runtime.Object) *tester {
	t.Helper()
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	r := &tester{Recorder: New(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), earlier...), collect.All(kinds), configs, logr.Discard()), t: t}
	r.clock = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return r.clock }
	r.since = r.clock
	return r
}

func parse(t *testing.T, text string) *unstructured.Unstructured {
	t.Helper()
	o := &unstructured.Unstructured{}
	data, err := yaml.YAMLToJSON([]byte(text))
	require.NoError(t, err)
	require.NoError(t, o.UnmarshalJSON(data))
	return o
}

func (r *tester) of(kind string) *watched {
	r.t.Helper()
	i := slices.IndexFunc(r.watches, func(w *watched) bool { return w.collector.Kind == kind })
	require.GreaterOrEqual(r.t, i, 0, kind)
	return r.watches[i]
}

// listed says that all kinds were read.
func (r *tester) listed(objects ...*unstructured.Unstructured) {
	r.t.Helper()
	there := map[agentlink.Key]bool{}
	for _, o := range objects {
		there[keyOf(o)] = true
		r.see(o)
	}
	for _, w := range r.watches {
		w.Listed(there)
	}
}

func (r *tester) see(o *unstructured.Unstructured) {
	r.t.Helper()
	r.version++
	o = o.DeepCopy()
	o.SetResourceVersion(fmt.Sprint(r.version))
	r.of(o.GetKind()).Seen(o)
}

func (r *tester) take() []*agentv1.RecordedChange {
	batch := &agentv1.ChangeBatch{}
	r.buffer.take(batch, 1<<30, 1)
	r.buffer.confirm(1)
	return batch.GetChanges()
}

// lines are the changes in short.
func (r *tester) lines() (out []string) {
	for _, c := range r.take() {
		s := kindName(c.GetKind()) + " " + c.GetObject().GetName()
		for _, v := range []string{c.GetReason(), c.GetRevision(), c.GetMessage()} {
			if v != "" {
				s += " " + v
			}
		}
		for _, f := range c.GetFields() {
			s += " " + f.GetPath()[strings.LastIndex(f.GetPath(), ".")+1:] + "="
			if s += f.GetBefore() + ">" + f.GetAfter(); f.GetValueWithheld() {
				s += "?"
			}
		}
		out = append(out, s)
	}
	return out
}

const web = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: shop, uid: u, generation: 1, creationTimestamp: "2026-01-01T00:00:00Z", annotations: {deployment.kubernetes.io/revision: "1"}}
spec:
  replicas: 2
  template:
    metadata: {annotations: {token: hunter2}}
    spec:
      containers:
      - name: app
        image: example.com/web:1
        command: [run, --password=hunter2]
        args: [hunter2]
        env: [{name: PASSWORD, value: hunter2}]
        envFrom: [{secretRef: {name: web-a}}, {configMapRef: {name: settings}}]
        resources: {limits: {memory: 1Gi}, requests: {cpu: 100m}}
        readinessProbe: {periodSeconds: 5, httpGet: {path: /hunter2, port: 80, httpHeaders: [{name: a, value: hunter2}]}}
status: {observedGeneration: 1, replicas: 2, updatedReplicas: 2, availableReplicas: 2}
`

func edit(t *testing.T, text string, pairs ...string) *unstructured.Unstructured {
	t.Helper()
	for i := 0; i < len(pairs); i += 2 {
		require.Contains(t, text, pairs[i])
	}
	return parse(t, strings.NewReplacer(pairs...).Replace(text))
}

func TestRecorder_Rollout(t *testing.T) {
	r := newTester(t, false)
	r.listed(parse(t, web))
	assert.Empty(t, r.lines(), "what was there before didn't change")

	r.see(edit(t, web, "web:1", "web:2", "generation: 1", "generation: 2", "1Gi", "2Gi"))
	assert.Equal(t, []string{"spec web image=example.com/web:1>example.com/web:2 memory=1Gi>2Gi"}, r.lines())
	running := edit(t, web, "web:1", "web:2", "generation: 1", "generation: 2", "1Gi", "2Gi", `revision: "1"`, `revision: "2"`)
	r.see(running)
	assert.Equal(t, []string{"rollout web Started 2 image=example.com/web:1>example.com/web:2 replicas=2>2"}, r.lines())
	assert.Empty(t, r.lines(), "the status is of the generation before")

	late := edit(t, web, "web:1", "web:2", "generation: 1, c", "generation: 2, c", "1Gi", "2Gi", `revision: "1"`, `revision: "2"`,
		"observedGeneration: 1, replicas: 2, updatedReplicas: 2, availableReplicas: 2",
		"observedGeneration: 2, replicas: 3, updatedReplicas: 1, availableReplicas: 2, conditions: [{type: Progressing, reason: ProgressDeadlineExceeded, message: it took too long}]")
	r.see(late)
	r.see(late)
	assert.Equal(t, []string{"rollout web ProgressDeadlineExceeded 2 it took too long availableReplicas=>2 replicas=2>2"}, r.lines())
	done := edit(t, web, "web:1", "web:2", "generation: 1, c", "generation: 2, c", "1Gi", "2Gi", `revision: "1"`, `revision: "2"`, "observedGeneration: 1", "observedGeneration: 2")
	r.see(done)
	r.see(done)
	assert.Equal(t, []string{"rollout web Completed 2 availableReplicas=>2 replicas=2>2"}, r.lines())
	r.of("Deployment").Deleted(keyOf(done))
	assert.Equal(t, []string{"spec web Deleted"}, r.lines())
}

// A rollout that goes on when the agent starts still ends.
func TestRecorder_StartsDuringRollout(t *testing.T) {
	r := newTester(t, false)
	r.listed(edit(t, web, "status: {observedGeneration: 1, replicas: 2, updatedReplicas: 2", "status: {observedGeneration: 1, replicas: 3, updatedReplicas: 1"))
	r.see(parse(t, web))
	assert.Equal(t, []string{"rollout web Completed 1 availableReplicas=>2 replicas=2>2"}, r.lines())
}

// The images of a rollout that hasn't started when the agent does aren't those before it.
func TestRecorder_StartsBeforeRollout(t *testing.T) {
	for _, waiting := range []*unstructured.Unstructured{
		edit(t, web, "generation: 1, c", "generation: 2, c"),
		edit(t, web, "replicas: 2\n", "replicas: 2\n  paused: true\n"),
	} {
		r := newTester(t, false)
		r.listed(waiting)
		waiting.SetAnnotations(map[string]string{revisionAnnotation: "2"})
		r.see(waiting)
		require.NotEmpty(t, r.buffer.changes)
		assert.Equal(t, "rollout web Started 2 image=>example.com/web:1 replicas=2>2", r.lines()[0])
	}
}

func TestTextOf(t *testing.T) {
	for _, message := range []string{
		`Error: secret "db-login" not found`,
		`MountVolume.SetUp failed for volume "login" : secret "db-login" not found`,
		`Error: couldn't find key password in Secret shop/db-login`,
		`Unable to attach or mount volumes: unmounted volumes=[db-secret], unattached volumes=[db-secret]: timed out waiting for the condition`,
		`FailedToRetrieveImagePullSecret: Unable to retrieve some image pull secrets (registry-login); attempting to pull the image may not succeed.`,
		`Failed to pull image "example.com/web@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08": not found`,
		`Readiness probe failed: HTTP probe failed with statuscode: 503`,
	} {
		assert.Equal(t, message, textOf(message))
	}
	for _, message := range []string{
		"Liveness probe failed: password=hunter2", `Liveness probe failed: {"api_key": "hunter2"}`,
		"Back-off: postgres://app:hunter2@db/shop", "Readiness probe failed: no mailbox hunter2@example.com",
	} {
		assert.NotContains(t, textOf(message), "hunter2")
	}
	assert.LessOrEqual(t, len(textOf(strings.Repeat("é", 1000))), maxText)
}

// Nothing that can be a credential is in any message.
func TestRecorder_SendsNoValues(t *testing.T) {
	const config = `{apiVersion: v1, kind: ConfigMap, metadata: {name: settings, namespace: shop}, data: {image: hunter2, replicas: "7", same: hunter2}, binaryData: {image: aHVudGVyMg==, type: YQ==}}`
	r := newTester(t, true)
	r.listed(parse(t, web), parse(t, config))
	r.see(edit(t, web, "generation: 1", "generation: 2", "hunter2", "secret3", "web-a", "web-b"))
	r.see(edit(t, config, "image: hunter2", "image: secret3", `"7"`, `"8"`, "aHVudGVyMg==", "c2VjcmV0Mw=="))
	r.see(parse(t, `{apiVersion: v1, kind: Event, metadata: {name: e, namespace: shop}, type: Warning, reason: Failed, count: 1,
		message: "can't get https://user:hunter2@example.com/x", involvedObject: {kind: Deployment, apiVersion: apps/v1, namespace: shop, name: web}}`))
	changes := r.take()
	require.Len(t, changes, 3)
	text := ""
	for _, c := range changes {
		data, err := protojson.Marshal(c)
		require.NoError(t, err)
		text += string(data)
	}
	for _, private := range []string{"hunter2", "secret3", "aHVu", "c2Vj", `"7"`, `"8"`} {
		assert.NotContains(t, text, private)
	}
	paths := make([]string, 0, 20)
	for _, f := range changes[0].GetFields() {
		assert.True(t, f.GetValueWithheld(), f.GetPath())
		paths = append(paths, f.GetPath())
	}
	const container = "spec.template.spec.containers[name=app]."
	for _, path := range []string{container + "args", container + "command", container + "env[name=PASSWORD]", "spec.template.metadata.annotations.token"} {
		assert.Contains(t, paths, path)
	}
	assert.Equal(t, "web", changes[1].GetWorkload().GetName(), "the only one that uses it")
	paths = paths[:0]
	for _, f := range changes[1].GetFields() {
		assert.True(t, f.GetValueWithheld(), f.GetPath())
		paths = append(paths, f.GetPath())
	}
	assert.Equal(t, []string{"binaryData.image", "data.image", "data.replicas"}, paths)
}

func TestRecorder_ConfigMapsNeedTheirSwitch(t *testing.T) {
	for _, c := range newTester(t, false).Collectors() {
		assert.NotContains(t, []string{"ConfigMap", "Secret"}, c.Kind)
	}
	for _, c := range newTester(t, true).Collectors() {
		assert.NotEqual(t, "Secret", c.Kind)
	}
}

func TestRecorder_Manager(t *testing.T) {
	r := newTester(t, false)
	r.listed(parse(t, web))
	for i, name := range []string{"argocd-controller", "someone@example.com"} {
		o := edit(t, web, "generation: 1", fmt.Sprintf("generation: %d", i+2), "replicas: 2\n", fmt.Sprintf("replicas: %d\n", i+3))
		at := metav1.NewTime(r.clock.Add(time.Duration(i-10) * time.Second))
		status := metav1.NewTime(r.clock)
		o.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: name, Time: &at}, {Manager: "kube-controller-manager", Subresource: "status", Time: &status}})
		r.see(o)
		c := r.take()[0]
		assert.Equal(t, []string{"argocd-controller", ""}[i], c.GetManager())
		assert.Equal(t, at.UTC(), c.GetAt().AsTime())
	}
}

// Kubernetes doesn't say when somebody scaled, so it isn't who changed something last.
func TestRecorder_Scaled(t *testing.T) {
	r := newTester(t, false)
	at := metav1.NewTime(r.clock.Add(-time.Minute))
	managers := []metav1.ManagedFieldsEntry{{Manager: "kubectl-set", Time: &at}}
	first := parse(t, web)
	first.SetManagedFields(managers)
	r.listed(first)
	for i, want := range []string{"", "kube-controller-manager"} {
		o := edit(t, web, "generation: 1", fmt.Sprintf("generation: %d", i+2), "replicas: 2\n", fmt.Sprintf("replicas: %d\n", i+3))
		if want != "" {
			managers = append(managers, metav1.ManagedFieldsEntry{Manager: want, Subresource: "scale"})
		}
		o.SetManagedFields(managers)
		r.see(o)
		c := r.take()[0]
		assert.Equal(t, want, c.GetManager())
		assert.Equal(t, r.clock, c.GetAt().AsTime())
	}
}

func TestRecorder_Autoscaler(t *testing.T) {
	const hpa = `{apiVersion: autoscaling/v2, kind: HorizontalPodAutoscaler, metadata: {name: web, namespace: shop}, spec: {minReplicas: 1, maxReplicas: 3,
		scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: web}, metrics: [{type: Resource, resource: {name: cpu, target: {type: Utilization, averageUtilization: 50}}}]}}`
	r := newTester(t, false)
	r.listed(parse(t, hpa))
	r.see(edit(t, hpa, "maxReplicas: 3", "maxReplicas: 9", "averageUtilization: 50", "averageUtilization: 70"))
	changes := r.take()
	require.Len(t, changes, 1)
	assert.Equal(t, "web", changes[0].GetWorkload().GetName())
	assert.Equal(t, "Deployment", changes[0].GetWorkload().GetKind())
	require.Len(t, changes[0].GetFields(), 2)
	assert.Equal(t, "9", changes[0].GetFields()[0].GetAfter())
	assert.Equal(t, "70", changes[0].GetFields()[1].GetAfter())
}

func TestRecorder_Events(t *testing.T) {
	event := func(name, pod string, count int) *unstructured.Unstructured {
		return parse(t, fmt.Sprintf(`{apiVersion: v1, kind: Event, metadata: {name: %s, namespace: shop}, type: Warning, reason: BackOff, count: %d,
			message: Back-off restarting failed container in %s, involvedObject: {kind: Pod, namespace: shop, name: %s}}`, name, count, pod, pod))
	}
	r := newTester(t, false)
	r.listed(parse(t, web), event("old", "web-7d9c5b8f6d-x2x4z", 5))
	r.see(event("old", "web-7d9c5b8f6d-x2x4z", 5))
	assert.Empty(t, r.take())
	r.see(event("old", "web-7d9c5b8f6d-x2x4z", 7))
	r.see(event("new", "web-7d9c5b8f6d-bcdfg", 1))
	r.see(event("new", "web-7d9c5b8f6d-bcdfg", 4))
	changes := r.take()
	require.Len(t, changes, 1, "the same problem of several pods")
	assert.EqualValues(t, 2, changes[0].GetCount())
	assert.Equal(t, "web", changes[0].GetWorkload().GetName())
	r.flush()
	assert.Empty(t, r.take())
	r.clock = r.clock.Add(repeatWithin)
	r.flush()
	changes = r.take()
	require.Len(t, changes, 1)
	assert.EqualValues(t, 4, changes[0].GetCount())
	r.clock = r.clock.Add(repeatWithin)
	r.flush()
	assert.Empty(t, r.repeats)
}

func TestRecorder_Nodes(t *testing.T) {
	const ready = `{apiVersion: v1, kind: Node, metadata: {name: a}, status: {nodeInfo: {kubeletVersion: v1.37.0}, conditions: [{type: Ready, status: "True"}, {type: DiskPressure, status: "False"}]}}`
	r := newTester(t, false)
	r.listed(parse(t, ready))
	r.see(parse(t, ready))
	assert.Empty(t, r.lines(), "a heartbeat")
	r.see(edit(t, ready, `"True"`, "Unknown", "metadata: {name: a}", "metadata: {name: a}, spec: {unschedulable: true}"))
	r.of("Node").Deleted(nodeKey("a"))
	assert.Equal(t, []string{"node a NotReady status=True>Unknown", "node a Cordoned unschedulable=>true", "node a Removed"}, r.lines())
}

// What happened while a watch was broken is found when everything is listed again.
func TestRecorder_WatchComesBack(t *testing.T) {
	r := newTester(t, false)
	r.listed(parse(t, web))
	r.of("Deployment").Watching(false)
	r.clock = r.clock.Add(time.Hour)
	next := edit(t, web, "generation: 1", "generation: 2", "replicas: 2\n", "replicas: 5\n")
	r.see(next)
	r.of("Deployment").Listed(map[agentlink.Key]bool{keyOf(next): true})
	assert.Equal(t, []string{"spec web replicas=2>5"}, r.lines())
	require.NotNil(t, r.lookSince)
	assert.Equal(t, r.clock.Add(-time.Hour), *r.lookSince, "rollouts of this time are looked for")
	r.of("Deployment").Listed(nil)
	assert.Equal(t, []string{"spec web Deleted"}, r.lines())
}

func TestRecorder_Backfill(t *testing.T) {
	set := func(name, revision, image, created string) *unstructured.Unstructured {
		return parse(t, fmt.Sprintf(`{apiVersion: apps/v1, kind: ReplicaSet, metadata: {name: %s, namespace: shop, creationTimestamp: %q, annotations: {deployment.kubernetes.io/revision: %q},
			ownerReferences: [{apiVersion: apps/v1, kind: Deployment, name: web, uid: u, controller: true}]}, spec: {template: {spec: {containers: [{name: app, image: %q}]}}}}`,
			name, created, revision, image))
	}
	old, two := set("web-1", "1", "web:1", "2026-01-01T00:00:00Z"), set("web-2", "2", "web:2", "2026-03-01T11:30:00Z")
	revision := parse(t, `{apiVersion: apps/v1, kind: ControllerRevision, metadata: {name: db-1, namespace: shop, creationTimestamp: "2026-02-28T00:00:00Z",
		ownerReferences: [{apiVersion: apps/v1, kind: StatefulSet, name: db, uid: d, controller: true}]}, revision: 3, data: {spec: {template: {spec: {containers: [{name: db, image: "db:3"}]}}}}}`)
	r := newTester(t, false, old, two, revision)
	r.Backfill(nil)
	require.NotNil(t, r.lookSince)
	require.True(t, r.backfill(t.Context(), *r.lookSince))
	changes := r.take()
	require.Len(t, changes, 2)
	assert.Equal(t, "db", changes[0].GetObject().GetName())
	assert.True(t, changes[1].GetBackfilled())
	assert.Equal(t, "web:2", changes[1].GetFields()[0].GetAfter())

	again := newTester(t, false, old, two, revision)
	known := again.clock
	again.Backfill(&known)
	require.True(t, again.backfill(t.Context(), *again.lookSince))
	found := again.take()
	require.Len(t, found, 1, "only since then")
	assert.Equal(t, changes[1].GetId(), found[0].GetId(), "the server recognizes it")
}

func TestBuffer(t *testing.T) {
	r := newTester(t, false)
	r.buffer.maxCount = 3
	add := func(kind agentv1.ChangeKind, name string) {
		r.clock = r.clock.Add(time.Second)
		r.put(changeOf(kind, r.clock, nodeKey(name), nil))
	}
	start := r.clock
	add(rollout, "a")
	add(kubernetes, "b")
	add(kubernetes, "c")
	add(spec, "d")
	add(spec, "e")
	batch, more := r.Next(1<<20, 1)
	assert.False(t, more)
	names := make([]string, 0, 3)
	for _, c := range batch.GetChanges() {
		names = append(names, c.GetObject().GetName())
	}
	assert.Equal(t, []string{"a", "d", "e"}, names, "events go first")
	assert.EqualValues(t, 2, batch.GetDropped())
	assert.Equal(t, start.Add(2*time.Second), batch.GetDroppedFrom().AsTime())
	assert.Equal(t, start.Add(3*time.Second), batch.GetDroppedTo().AsTime())

	r.Connected()
	batch, _ = r.Next(1<<20, 1)
	assert.Len(t, batch.GetChanges(), 3, "it wasn't confirmed")
	assert.EqualValues(t, 2, batch.GetDropped())
	r.Confirmed(1)
	r.Connected()
	batch, _ = r.Next(1<<20, 1)
	assert.Empty(t, batch.GetChanges())
	assert.Zero(t, batch.GetDropped())
	batch, _ = r.Next(1<<20, 2)
	assert.Nil(t, batch)
	r.clock = r.clock.Add(alive)
	batch, _ = r.Next(1<<20, 2)
	assert.NotNil(t, batch, "it says that it still records")
	assert.Zero(t, r.buffer.size)

	add(spec, "f")
	add(spec, "g")
	batch, more = r.Next(1, 3)
	assert.Len(t, batch.GetChanges(), 1, "at least one")
	assert.True(t, more)
}

// gapsSent takes a batch and returns its gaps in short, with seconds since the start.
func (r *tester) gapsSent(number uint64) (out []string) {
	r.t.Helper()
	batch, _ := r.Next(1<<20, number)
	seconds := func(at time.Time) int { return int(at.Sub(r.since).Round(time.Second).Seconds()) }
	for _, g := range batch.GetGaps() {
		s := fmt.Sprintf("%s %d-", g.GetReason(), seconds(g.GetFrom().AsTime()))
		if g.GetTo() != nil {
			s += fmt.Sprint(seconds(g.GetTo().AsTime()))
		}
		for _, k := range g.GetKinds() {
			s += " " + kindName(k)
		}
		out = append(out, s)
	}
	return out
}

func TestRecorder_Gaps(t *testing.T) {
	r := newTester(t, true)
	r.listed()
	require.Empty(t, r.gapsSent(1))
	pass := func(d time.Duration) { r.clock = r.clock.Add(d) }
	deployments, sets, nodes := r.of("Deployment"), r.of("StatefulSet"), r.of("Node")

	deployments.Watching(false)
	pass(10 * time.Second)
	deployments.Watching(true)
	assert.Empty(t, r.gapsSent(2), "it went on where it ended")

	nodes.Watching(false)
	pass(10 * time.Second)
	assert.Empty(t, r.gapsSent(2), "maybe it goes on")
	nodes.Listed(nil)
	assert.Equal(t, []string{"watchFailed 10-20 node"}, r.gapsSent(2), "at once, because something can be missing")
	r.Connected()
	assert.Equal(t, []string{"watchFailed 10-20 node"}, r.gapsSent(3), "it wasn't confirmed")
	r.Confirmed(3)

	deployments.Watching(false)
	pass(10 * time.Second)
	sets.Watching(false)
	pass(brokenFor)
	open := []string{"watchFailed 20- rollout spec"}
	assert.Equal(t, open, r.gapsSent(4), "one for both")
	r.Confirmed(4)
	deployments.Listed(nil)
	pass(alive)
	assert.Equal(t, open, r.gapsSent(5), "the other one is still away")
	sets.Watching(true)
	assert.Equal(t, []string{"watchFailed 20-150 rollout spec"}, r.gapsSent(6))
	r.Confirmed(5)
	pass(alive)
	assert.Len(t, r.gapsSent(7), 1)
	r.Confirmed(6)
	pass(alive)
	assert.Empty(t, r.gapsSent(8))

	nodes.Watching(false)
	pass(brokenFor)
	assert.Equal(t, []string{"watchFailed 270- node"}, r.gapsSent(9))
	nodes.Watching(true)
	assert.Equal(t, []string{"watchFailed 270-270 node"}, r.gapsSent(10), "nothing was missed after all")
	r.Confirmed(10)
	assert.Empty(t, r.gaps)

	// Watches that end together and have to list again are one gap, from the first that ended.
	sets.Watching(false)
	pass(10 * time.Second)
	deployments.Watching(false)
	pass(10 * time.Second)
	deployments.Listed(nil)
	pass(10 * time.Second)
	sets.Listed(nil)
	assert.Equal(t, []string{"watchFailed 330-360 rollout spec"}, r.gapsSent(11))
	r.Confirmed(11)

	nodes.Watching(false)
	pass(brokenFor)
	r.openGaps()
	nodes.Watching(true)
	assert.Empty(t, r.gapsSent(12), "the server never heard of it, and nothing was missed")
}

func TestRecorder_GapWithoutConfigMaps(t *testing.T) {
	r := newTester(t, false)
	r.since = time.Time{}
	r.settle()
	assert.True(t, r.since.IsZero(), "not everything was read yet")
}

// StatefulSets and DaemonSets have no revision, so it comes from their ControllerRevisions.
func TestRecorder_ControllerRevisions(t *testing.T) {
	const workload = `{apiVersion: apps/v1, kind: %s, metadata: {name: db, namespace: shop, uid: d, generation: %d}, spec: {%s
		template: {spec: {containers: [{name: db, image: "db:%d"}]}}}, status: {observedGeneration: %d, %s}}`
	revision := func(kind, image string, number int) *unstructured.Unstructured {
		return parse(t, fmt.Sprintf(`{apiVersion: apps/v1, kind: ControllerRevision, metadata: {name: db-%d, namespace: shop,
			ownerReferences: [{apiVersion: apps/v1, kind: %s, name: db, uid: d, controller: true}]}, revision: %d,
			data: {spec: {template: {spec: {containers: [{name: db, image: %q}]}}}}}`, number, kind, number, image))
	}
	for _, tt := range []struct{ kind, spec, old, rolling, done, completed string }{
		{
			"StatefulSet", "replicas: 2,", "currentRevision: a, updateRevision: a, readyReplicas: 2",
			"currentRevision: a, updateRevision: b, readyReplicas: 2", "currentRevision: b, updateRevision: b, readyReplicas: 2, availableReplicas: 2",
			"rollout db Completed 2 availableReplicas=>2 replicas=2>2",
		},
		{
			"DaemonSet", "", "desiredNumberScheduled: 3, updatedNumberScheduled: 3, numberAvailable: 3",
			"desiredNumberScheduled: 3, updatedNumberScheduled: 1, numberAvailable: 3", "desiredNumberScheduled: 3, updatedNumberScheduled: 3, numberAvailable: 3",
			"rollout db Completed 2 numberAvailable=>3",
		},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			at := func(version int, status string) *unstructured.Unstructured {
				return parse(t, fmt.Sprintf(workload, tt.kind, version, tt.spec, version, version, status))
			}
			r := newTester(t, false)
			first := revision(tt.kind, "db:1", 1)
			r.listed(at(1, tt.old), first)
			r.see(at(2, tt.old))
			assert.Equal(t, []string{"spec db image=db:1>db:2"}, r.lines())
			second := revision(tt.kind, "db:2", 2)
			r.see(second)
			started := r.lines()
			require.Len(t, started, 1)
			assert.Contains(t, started[0], "rollout db Started 2 image=db:1>db:2")
			r.see(second)
			r.see(at(2, tt.rolling))
			assert.Empty(t, r.lines(), "it goes on")
			r.see(at(2, tt.done))
			assert.Equal(t, []string{tt.completed}, r.lines())

			foreign := revision(tt.kind, "db:9", 9)
			foreign.SetOwnerReferences(nil)
			r.see(foreign)
			assert.Empty(t, r.lines(), "it belongs to nothing")
			unknown := revision(tt.kind, "other:1", 1)
			unknown.SetName("other-1")
			unknown.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "apps/v1", Kind: tt.kind, Name: "other", UID: "o", Controller: new(true)}})
			r.see(unknown)
			assert.Equal(t, []string{"rollout other Started 1 image=>other:1"}, r.lines(), "its workload comes later")
			r.of("ControllerRevision").Listed(nil)
			assert.Empty(t, r.revisions)
			assert.Empty(t, r.lines(), "old revisions are cleaned up all the time")
		})
	}
}

func TestRecorder_CreatedAndDeleted(t *testing.T) {
	const hpa = `{apiVersion: autoscaling/v2, kind: HorizontalPodAutoscaler, metadata: {name: web, namespace: shop, generation: 1},
		spec: {minReplicas: 1, maxReplicas: 3, scaleTargetRef: {kind: Deployment, name: web}, behavior: {scaleDown: {policies: [{type: Pods, value: 7}]}}}}`
	const config = `{apiVersion: v1, kind: ConfigMap, metadata: {name: settings, namespace: shop}, data: {a: hunter2}}`
	r := newTester(t, true)
	r.listed()
	created := parse(t, web)
	created.SetCreationTimestamp(metav1.NewTime(r.clock.Add(-time.Second)))
	r.see(created)
	changes := r.take()
	require.Len(t, changes, 3)
	assert.Equal(t, r.clock.Add(-time.Second), changes[0].GetAt().AsTime())
	assert.Equal(t, "Created", changes[0].GetReason())
	assert.Equal(t, "Started", changes[1].GetReason())
	assert.Equal(t, "Completed", changes[2].GetReason())
	assert.Nil(t, changes[1].GetFields()[0].Before, "nothing was there before") //nolint:protogetter // It has to be absent.

	r.see(parse(t, hpa))
	assert.Equal(t, []string{"spec web Created maxReplicas=>3 minReplicas=>1"}, r.lines(), "only what has a value")
	r.see(parse(t, config))
	assert.Equal(t, []string{"config settings Created"}, r.lines())

	stale := edit(t, web, "replicas: 2\n", "replicas: 9\n", "generation: 1", "generation: 9")
	stale.SetResourceVersion("1")
	r.of("Deployment").Seen(stale)
	assert.Empty(t, r.lines(), "an older version")
	r.see(edit(t, hpa, "maxReplicas: 3", "maxReplicas: 4"))
	assert.Empty(t, r.lines(), "the generation is the same")

	for _, o := range []*unstructured.Unstructured{parse(t, web), parse(t, hpa), parse(t, config)} {
		r.of(o.GetKind()).Deleted(keyOf(o))
		lines := r.lines()
		require.Len(t, lines, 1, o.GetKind())
		assert.Contains(t, lines[0], "Deleted")
		r.of(o.GetKind()).Deleted(keyOf(o))
		assert.Empty(t, r.lines(), "it is gone already")
	}
	r.of("Node").Deleted(nodeKey("none"))
	assert.Empty(t, r.lines())
}

func TestRecorder_AutoscalerOfKEDA(t *testing.T) {
	const scaled = `{apiVersion: keda.sh/v1alpha1, kind: ScaledObject, metadata: {name: web, namespace: shop, generation: 1}, spec: {maxReplicaCount: 3,
		scaleTargetRef: {apiVersion: v1, kind: Thing, name: web}, triggers: [{type: prometheus, name: load, metadata: {threshold: "5", query: hunter2}}]}}`
	r := newTester(t, false)
	r.listed(parse(t, scaled))
	next := edit(t, scaled, "generation: 1", "generation: 2", `"5"`, `"6.5"`, "hunter2", "secret3")
	at := metav1.NewTime(r.clock.Add(-time.Minute))
	next.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "helm", Time: &at}})
	r.see(next)
	changes := r.take()
	require.Len(t, changes, 1)
	assert.Equal(t, "helm", changes[0].GetManager())
	assert.Equal(t, at.UTC(), changes[0].GetAt().AsTime())
	assert.Empty(t, changes[0].GetWorkload().GetGroup())
	assert.Equal(t, "Thing", changes[0].GetWorkload().GetKind())
	require.Len(t, changes[0].GetFields(), 2)
	assert.True(t, changes[0].GetFields()[0].GetValueWithheld(), "a query can have anything in it")
	assert.Equal(t, "6.5", changes[0].GetFields()[1].GetAfter())
	next.SetGeneration(3)
	r.see(next)
	assert.Empty(t, r.take())
}

func TestRecorder_ConfigMapOfManyWorkloads(t *testing.T) {
	const config = `{apiVersion: v1, kind: ConfigMap, metadata: {name: settings, namespace: shop}, data: {a: "1", "b.yaml": "1"}}`
	r := newTester(t, true)
	objects := make([]*unstructured.Unstructured, 0, 8)
	objects = append(objects, parse(t, config))
	for i := range 7 {
		o := parse(t, web)
		o.SetName(fmt.Sprint("web-", i))
		objects = append(objects, o)
	}
	r.listed(objects...)
	next := edit(t, config, `a: "1"`, `a: "2"`)
	at := metav1.NewTime(r.clock.Add(-time.Second))
	next.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "helm", Time: &at}})
	r.see(next)
	changes := r.take()
	require.Len(t, changes, 1)
	assert.Nil(t, changes[0].GetWorkload())
	assert.Equal(t, "Used by Deployment web-0, Deployment web-1, Deployment web-2, Deployment web-3, Deployment web-4 and 2 others", changes[0].GetMessage())
	assert.Equal(t, at.UTC(), changes[0].GetAt().AsTime())

	// Those that change again and again are one record, with every key.
	r.see(edit(t, config, `a: "1"`, `a: "3"`))
	r.see(edit(t, config, `a: "1"`, `a: "3"`, `"b.yaml": "1"`, `"b.yaml": "2"`))
	assert.Empty(t, r.take())
	r.clock = r.clock.Add(repeatWithin)
	r.flush()
	changes = r.take()
	require.Len(t, changes, 1)
	assert.EqualValues(t, 2, changes[0].GetCount())
	require.Len(t, changes[0].GetFields(), 2)
	assert.Equal(t, "data.a", changes[0].GetFields()[0].GetPath())
	assert.Equal(t, "data[b.yaml]", changes[0].GetFields()[1].GetPath())

	own := parse(t, `{apiVersion: v1, kind: ConfigMap, metadata: {name: kube-root-ca.crt, namespace: new}, data: {a: b}}`)
	r.see(own)
	assert.Empty(t, r.take())

	// Renewing a leader lease only changes its annotation, so it isn't recorded,
	// while data changes on a ConfigMap with that annotation still are.
	const lock = `{apiVersion: v1, kind: ConfigMap, metadata: {name: lock, namespace: shop, annotations: {control-plane.alpha.kubernetes.io/leader: x}}}`
	r.see(parse(t, lock))
	r.clock = r.clock.Add(repeatWithin)
	r.flush()
	require.Len(t, r.take(), 1)
	r.see(edit(t, lock, ": x", ": y"))
	r.clock = r.clock.Add(repeatWithin)
	r.flush()
	assert.Empty(t, r.take())
	r.see(parse(t, `{apiVersion: v1, kind: ConfigMap, metadata: {name: settings, namespace: shop, annotations: {control-plane.alpha.kubernetes.io/leader: x}}, data: {a: "4", "b.yaml": "2"}}`))
	r.clock = r.clock.Add(repeatWithin)
	r.flush()
	changes = r.take()
	require.Len(t, changes, 1)
	require.Len(t, changes[0].GetFields(), 1)
	assert.Equal(t, "data.a", changes[0].GetFields()[0].GetPath())

	names := forecast.ConfigMaps()
	require.Len(t, names, 8)
	r.IgnoreConfigMaps("sartor", names...)
	forecasts := `{apiVersion: v1, kind: ConfigMap, metadata: {name: ` + names[0] + `, namespace: sartor}, binaryData: {forecasts: YQ==}}`
	for _, name := range names {
		r.see(edit(t, forecasts, names[0], name))
		r.see(edit(t, forecasts, names[0], name, "YQ==", "Yg=="))
	}
	r.clock = r.clock.Add(repeatWithin)
	r.flush()
	assert.Empty(t, r.take())

	// Nobody hides a change with a name from another namespace or with a label.
	r.see(edit(t, forecasts, "namespace: sartor", "namespace: shop"))
	r.see(edit(t, config, "namespace: shop}", "namespace: shop, labels: {app.kubernetes.io/managed-by: sartor-agent}}", `a: "1"`, `a: "9"`))
	assert.Len(t, r.take(), 2)
}

// Warnings belong to the workload of the pod, as far as its name tells.
func TestRecorder_EventsOfWorkloads(t *testing.T) {
	r := newTester(t, false)
	named := func(kind, name string) *unstructured.Unstructured {
		o := parse(t, web)
		o.SetKind(kind)
		o.SetName(name)
		return o
	}
	job := named("CronJob", "report")
	job.SetAPIVersion("batch/v1")
	r.listed(parse(t, web), named("StatefulSet", "db"), named("DaemonSet", "log"), job, parse(t,
		`{apiVersion: autoscaling/v2, kind: HorizontalPodAutoscaler, metadata: {name: scaler, namespace: shop}, spec: {scaleTargetRef: {kind: Deployment, name: web}}}`))
	number := 0
	for _, tt := range []struct{ group, kind, name, want string }{
		{"", "Pod", "web-7d9c5b8f6d-x2x4z", "Deployment/web"},
		{"", "Pod", "db-0", "StatefulSet/db"},
		{"", "Pod", "log-x2x4z", "DaemonSet/log"},
		{"", "Pod", "report-29384756-x2x4z", "CronJob/report"},
		{"", "Pod", "alone", "/"},
		{"", "Pod", "other-x2x4z", "/"},
		{"apps/v1", "ReplicaSet", "web-7d9c5b8f6d", "Deployment/web"},
		{"batch/v1", "Job", "report-29384756", "CronJob/report"},
		{"batch/v1", "Job", "once", "Job/once"},
		{"autoscaling/v2", "HorizontalPodAutoscaler", "scaler", "Deployment/web"},
		{"", "Node", "node-a", "/"},
		{"", "Service", "web", "none"},
	} {
		number++
		r.see(parse(t, fmt.Sprintf(`{apiVersion: v1, kind: Event, metadata: {name: e%d, namespace: shop}, reason: Reason%d, message: no,
			lastTimestamp: "2026-03-01T11:59:00Z", series: {count: 3}, involvedObject: {apiVersion: %q, kind: %s, namespace: shop, name: %s}}`, number, number, tt.group, tt.kind, tt.name)))
		changes := r.take()
		if tt.want == "none" {
			assert.Empty(t, changes, tt.name)
			continue
		}
		require.Len(t, changes, 1, tt.name)
		c := changes[0]
		assert.Equal(t, tt.want, c.GetWorkload().GetKind()+"/"+c.GetWorkload().GetName(), tt.name)
		assert.EqualValues(t, 3, c.GetCount())
		assert.Equal(t, r.clock.Add(-time.Minute), c.GetAt().AsTime())
	}
	r.of("Event").Listed(nil)
	assert.Empty(t, r.events)
	assert.Empty(t, r.take(), "Kubernetes deletes them after an hour")
}

func TestRecorder_NodeComesAndIsUpdated(t *testing.T) {
	const fresh = `{apiVersion: v1, kind: Node, metadata: {name: b}, spec: {unschedulable: true}}`
	const ready = `{apiVersion: v1, kind: Node, metadata: {name: b}, status: {nodeInfo: {kubeletVersion: v1.36.0},
		conditions: [{type: Ready, status: "True", lastTransitionTime: "2026-03-01T11:58:00Z"}, {type: DiskPressure, status: "False"}]}}`
	r := newTester(t, false)
	r.listed()
	r.see(parse(t, fresh))
	assert.Equal(t, []string{"node b Added"}, r.lines())
	r.see(parse(t, ready))
	changes := r.take()
	require.Len(t, changes, 2)
	assert.Equal(t, "Ready", changes[0].GetReason())
	assert.Equal(t, r.clock.Add(-2*time.Minute), changes[0].GetAt().AsTime(), "when Kubernetes says that it was")
	assert.Equal(t, "Uncordoned", changes[1].GetReason())
	r.see(edit(t, ready, "v1.36.0", "v1.37.0"))
	assert.Equal(t, []string{"node b Updated kubeletVersion=v1.36.0>v1.37.0"}, r.lines())
}

func TestRecorder_OOMPatched(t *testing.T) {
	r := newTester(t, false)
	r.OOMPatched("shop", "Deployment", "web", "app", "1Gi", "1536Mi")
	r.OOMPatched("shop", "Deployment", "web", "app", "", "1536Mi")
	assert.Equal(t, []string{"oomPatch web OOMKilled memory=1Gi>1536Mi", "oomPatch web OOMKilled memory=>1536Mi"}, r.lines())
}

func TestRecorder_ManyFields(t *testing.T) {
	object := func(value string, n int) *unstructured.Unstructured {
		o := parse(t, web)
		labels := map[string]any{}
		for i := range n {
			labels[fmt.Sprintf("l%04d", i)] = value
		}
		require.NoError(t, unstructured.SetNestedMap(o.Object, labels, "spec", "template", "metadata", "labels"))
		o.SetGeneration(int64(len(value)))
		return o
	}
	r := newTester(t, false)
	r.listed(object("a", maxFields+7))
	r.see(object("bb", maxFields+7))
	changes := r.take()
	require.Len(t, changes, 1)
	assert.Len(t, changes[0].GetFields(), maxFields)
	assert.Equal(t, "7 other fields changed too", changes[0].GetMessage())
	r.see(object("ccc", maxKept+1))
	r.take()
	r.see(object("dddd", maxKept+1))
	changes = r.take()
	require.Len(t, changes, 1)
	require.Len(t, changes[0].GetFields(), 1, "so many aren't told apart")
	assert.Equal(t, "spec", changes[0].GetFields()[0].GetPath())
	assert.True(t, changes[0].GetFields()[0].GetValueWithheld())
}

func TestFields(t *testing.T) {
	h := newHasher()
	spec := func(text string) []field {
		return h.fieldsOf("Deployment", "spec", parse(t, "{kind: X, apiVersion: v1, spec: "+text+"}").Object["spec"])
	}
	lines := func(before, after string) (out []string) {
		for _, f := range diff(spec(before), spec(after)) {
			line := f.GetPath() + " " + f.GetBefore() + ">" + f.GetAfter()
			if f.GetValueWithheld() {
				line += "?"
			}
			out = append(out, line)
		}
		return out
	}
	for name, tt := range map[string]struct {
		before, after string
		want          []string
	}{
		"added and removed": {"{replicas: 1}", "{minReplicas: 2}", []string{"spec.minReplicas >2", "spec.replicas 1>"}},
		"removed last":      {"{minReplicas: 2, replicas: 1}", "{minReplicas: 2}", []string{"spec.replicas 1>"}},
		"strategy": {
			"{strategy: {type: Recreate, note: a}}", "{strategy: {type: RollingUpdate, note: b, rollingUpdate: {maxSurge: 25%, maxUnavailable: 1}}}",
			[]string{"spec.strategy.note >?", "spec.strategy.rollingUpdate.maxSurge >25%", "spec.strategy.rollingUpdate.maxUnavailable >1", "spec.strategy.type Recreate>RollingUpdate"},
		},
		"a fraction":             {"{replicas: 1}", "{replicas: 1.5}", []string{"spec.replicas 1>1.5"}},
		"text instead of number": {"{replicas: 1}", "{replicas: hunter2}", []string{"spec.replicas >?"}},
		"objects without names":  {"{rules: [{a: 1}, {a: 2}]}", "{rules: [{a: 1}, {a: 3}]}", []string{"spec.rules[1].a >?"}},
		"names twice": {
			"{template: {spec: {containers: [{name: a, image: x}, {name: a, image: 'a:1'}]}}}", "{template: {spec: {containers: [{name: a, image: x}, {name: a, image: 'a:2'}]}}}",
			[]string{"spec.template.spec.containers[1].image a:1>a:2"},
		},
		"other lists": {"{args: [a]}", "{args: [a, b]}", []string{"spec.args >?"}},
		"mixed lists": {"{l: [{a: 1}, b]}", "{l: [{a: 1}, c]}", []string{"spec.l >?"}},
		"empty":       {"{a: {}, b: null, c: [a]}", "{c: [a]}", []string{"spec.a >?"}},
	} {
		assert.Equal(t, tt.want, lines(tt.before, tt.after), name)
	}
}

func TestRecorder_BackfillFails(t *testing.T) {
	alone := parse(t, `{apiVersion: apps/v1, kind: ReplicaSet, metadata: {name: alone, namespace: shop, creationTimestamp: "2026-03-01T11:30:00Z"}}`)
	new := parse(t, `{apiVersion: apps/v1, kind: ReplicaSet, metadata: {name: web-1, namespace: shop, creationTimestamp: "2026-03-01T11:30:00Z",
		ownerReferences: [{apiVersion: apps/v1, kind: Deployment, name: web, uid: u, controller: true}]}}`)
	revision := parse(t, `{apiVersion: apps/v1, kind: ControllerRevision, metadata: {name: db-1, namespace: shop, creationTimestamp: "2026-03-01T11:30:00Z",
		ownerReferences: [{apiVersion: apps/v1, kind: StatefulSet, name: db, uid: d, controller: true}]}, revision: 3}`)
	r := newTester(t, false, alone, new, revision)
	client := r.client.(*dynamicfake.FakeDynamicClient)
	var fail error
	client.PrependReactor("list", "replicasets", func(k8stesting.Action) (bool, runtime.Object, error) { return fail != nil, nil, fail })
	since := r.clock.Add(-time.Hour)
	fail = errors.New("away")
	assert.False(t, r.backfill(t.Context(), since), "it is tried again")
	assert.Empty(t, r.take())
	fail = apierrors.NewForbidden(schema.GroupResource{Resource: "replicasets"}, "", errors.New("no"))
	assert.True(t, r.backfill(t.Context(), since))
	assert.Len(t, r.take(), 1, "that of the other kind")
	fail = nil
	assert.True(t, r.backfill(t.Context(), since))
	assert.Len(t, r.take(), 1, "one without a workload or a revision says nothing")

	r.Backfill(nil)
	r.lookSince = nil
	r.Backfill(nil)
	assert.Nil(t, r.lookSince, "once for a process")
}

// The runner says why something can't be watched, and that is what the server hears.
func TestRecorder_GapsOfTheRunner(t *testing.T) {
	r := newTester(t, true)
	r.since = time.Time{}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}: "ConfigMapList", {Version: "v1", Resource: "nodes"}: "NodeList",
	})
	client.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "", errors.New("no"))
	})
	client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("away") })
	disco := &discoveryfake.FakeDiscovery{Fake: &k8stesting.Fake{Resources: []*metav1.APIResourceList{
		{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "configmaps"}, {Name: "nodes"}}},
	}}}
	runner := collect.NewRunner(client, disco, logr.Discard())
	all := make([]*collect.Collector, 0, len(r.watches))
	for _, w := range r.watches {
		all = append(all, w.collector)
	}
	go runner.Run(t.Context(), all)
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.settle()
		return !r.since.IsZero()
	}, 10*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"forbidden 0- config", "watchFailed 0- node"}, sorted(r.gapsSent(1)), "kinds that aren't installed are no gap")
}

func TestRecorder_LongMessages(t *testing.T) {
	r := newTester(t, false)
	r.listed(parse(t, web))
	event := parse(t, `{apiVersion: v1, kind: Event, metadata: {name: e, namespace: shop}, reason: Failed, involvedObject: {kind: Pod, namespace: shop, name: web-7d9c5b8f6d-x2x4z}}`)
	event.Object["message"] = "Failed " + strings.Repeat("\u20ac", 10<<10)
	r.see(event)
	changes := r.take()
	require.Len(t, changes, 1)
	message := changes[0].GetMessage()
	assert.LessOrEqual(t, len(message), maxText)
	assert.True(t, utf8.ValidString(message), "it isn't cut inside a character")
	assert.True(t, strings.HasPrefix(message, "Failed \u20ac"))
}

// Run looks again until it could read the revisions.
func TestRecorder_RunTriesBackfillAgain(t *testing.T) {
	revision := parse(t, `{apiVersion: apps/v1, kind: ReplicaSet, metadata: {name: web-1, namespace: shop, creationTimestamp: "2026-03-01T11:30:00Z",
		annotations: {deployment.kubernetes.io/revision: "2"}, ownerReferences: [{apiVersion: apps/v1, kind: Deployment, name: web, uid: u, controller: true}]}}`)
	old := parse(t, `{apiVersion: apps/v1, kind: ControllerRevision, metadata: {name: db-1, namespace: shop, creationTimestamp: "2026-01-01T00:00:00Z"}}`)
	r := newTester(t, false, revision, old)
	r.tick = time.Millisecond
	var tries atomic.Int32
	r.client.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "replicasets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return tries.Add(1) < 3, nil, errors.New("away")
	})
	since := r.clock.Add(-time.Hour)
	r.Backfill(&since)
	go r.Run(t.Context())
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.buffer.changes) == 1
	}, 10*time.Second, time.Millisecond)
	assert.EqualValues(t, 3, tries.Load())
}

func sorted(s []string) []string {
	slices.Sort(s)
	return s
}

func warning(t *testing.T, kind, name, reason, message string) *unstructured.Unstructured {
	t.Helper()
	group := map[string]string{"Job": "batch/v1", "ReplicaSet": "apps/v1"}[kind]
	e := parse(t, fmt.Sprintf(`{apiVersion: v1, kind: Event, metadata: {name: %s.%s, namespace: shop}, source: {component: kubelet},
		involvedObject: {apiVersion: %q, kind: %s, namespace: shop, name: %s}}`, name, strings.ToLower(reason), group, kind, name))
	e.Object["reason"], e.Object["message"] = reason, message
	return e
}

// The kubelet writes commands with the values of variables, and what they wrote, into its
// warnings.
func TestWarningOf(t *testing.T) {
	const left = " (details left out)"
	for _, test := range []struct{ reason, message, want string }{
		{"Unhealthy", `Readiness probe failed: command timed out: "mysqladmin ping -h 127.0.0.1 -u root -phunter2" timed out after 1s`, "Readiness probe failed: timed out after 1s" + left},
		{"Unhealthy", `Liveness probe failed: command timed out: "redis-cli -a hunter2 ping, timed out after hunter2" timed out after 1m30.5s`, "Liveness probe failed: timed out after 1m30.5s" + left},
		{"Unhealthy", `Liveness probe failed: command "sh -c mysql -uroot -phunter2 -e 'select 1'" timed out`, "Liveness probe failed" + left},
		{"Unhealthy", "Startup probe failed: hunter2\nis wrong", "Startup probe failed" + left},
		{"Unhealthy", `Readiness probe errored: rpc error: code = Unknown desc = failed to exec in container: exec: "hunter2": executable file not found in $PATH: unknown`,
			"Readiness probe errored: executable file not found in $PATH" + left},
		{"Unhealthy", `Readiness probe failed: HTTP probe failed with statuscode: 503`, "Readiness probe failed: HTTP probe failed with statuscode: 503"},
		{"Unhealthy", `Readiness probe failed: Get "http://10.0.0.1:8080/health/hunter2": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`,
			"Readiness probe failed: context deadline exceeded, Client.Timeout exceeded while awaiting headers" + left},
		{"Unhealthy", `Liveness probe failed: dial tcp 10.0.0.1:80: connect: connection refused`, "Liveness probe failed: connection refused" + left},
		{"Unhealthy", `Liveness probe failed: timeout: failed to connect service "hunter2:80" within 1s`, "Liveness probe failed: timed out after 1s" + left},
		{"ProbeWarning", `Readiness probe warning: hunter2`, "Readiness probe warning" + left},
		{"FailedPostStartHook", `Exec lifecycle hook ([/bin/sh -c curl -u admin:hunter2 http://x/]) for Container "a" in Pod "b" failed - error: command '/bin/sh -c hunter2' exited with 7: , message: "hunter2"`,
			"Exec lifecycle hook failed: exit code 7" + left},
		{"FailedPreStopHook", "PreStopHook failed", "PreStopHook failed"},
		{"Failed", `Error: failed to create containerd task: failed to create shim task: OCI runtime create failed: runc create failed: unable to start container process: exec: "--password=hunter2": executable file not found in $PATH: unknown`,
			"Error: executable file not found in $PATH" + left},
		{"Failed", `Error: secret "db-login" not found`, `Error: secret "db-login" not found`},
		{"Failed", `Error: couldn't find key password in Secret shop/db-login`, `Error: couldn't find key password in Secret shop/db-login`},
		{"Failed", `Error: secret "db-login" not found hunter2`, "Error" + left},
		{"Failed", "Error: ImagePullBackOff", "Error: ImagePullBackOff"},
		{"Failed", `Failed to pull image "web:2": not found`, `Failed to pull image "web:2": not found`},
		{"BackOff", "Back-off restarting failed container app in pod web-1_shop(u)", "Back-off restarting failed container app in pod web-1_shop(u)"},
		{"FailedMount", `MountVolume.SetUp failed for volume "login" : secret "db-login" not found`, `MountVolume.SetUp failed for volume "login" : secret "db-login" not found`},
		{"FailedMount", `MountVolume.SetUp failed for volume "settings" : configmap references non-existent config key: app.yaml`, `MountVolume.SetUp failed for volume "settings" : configmap references non-existent config key: app.yaml`},
		{"FailedMount", `MountVolume.SetUp failed for volume "login" : secret references non-existent secret key: password`, `MountVolume.SetUp failed for volume "login" : secret references non-existent secret key: password`},
		{"FailedMount", "MountVolume.SetUp failed for volume \"nfs\" : mount failed: exit status 32\nMounting command: mount\nMounting arguments: -o password=hunter2 a b\nOutput: mount: permission denied hunter2\n",
			`MountVolume.SetUp failed for volume "nfs": exit code 32, permission denied` + left},
		{"InvalidEnvironmentVariableNames", "Keys [hunter2] from the EnvFrom secret shop/a were skipped", "(details left out)"},
		{"Unhealthy", `(combined from similar events): Startup probe errored and resulted in unknown state: rpc error: hunter2: exec: "/bin/hunter2": stat /bin/hunter2: no such file or directory`,
			"Startup probe errored: no such file or directory" + left},
		{"SomethingNew", "hunter2", "(details left out)"},
		{"Unhealthy", "", ""},
	} {
		assert.Equal(t, test.want, warningOf(test.reason, test.message, true), test.message)
	}
	assert.Equal(t, "0/3 nodes are available: 3 Insufficient cpu.", warningOf("FailedScheduling", "0/3 nodes are available: 3 Insufficient cpu.", false))
	assert.Equal(t, "Error creating"+left, warningOf("FailedCreate", `Error creating: Pod "a" is invalid: spec.containers[0].env[0].value: Invalid value: "hunter2"`, false))
	assert.Equal(t, "Liveness probe failed"+left, warningOf("Unhealthy", "Liveness probe failed: hunter2", false), "also when somebody else says it")
	all := warningOf("Unhealthy", "Readiness probe failed: "+strings.Join(causes, ", "), true)
	assert.LessOrEqual(t, len(all), maxText)
	assert.True(t, strings.HasPrefix(all, "Readiness probe failed: context deadline exceeded, "), all)
}

func TestRecorder_WarningsHaveNoCommands(t *testing.T) {
	r := newTester(t, false)
	r.listed(parse(t, web))
	r.see(warning(t, "Pod", "web-7d9c5b8f6d-x2x4z", "Unhealthy", `Readiness probe failed: command timed out: "redis-cli -a hunter2 ping" timed out after 1s`))
	assert.Equal(t, []string{"kubernetesEvent web-7d9c5b8f6d-x2x4z Unhealthy Readiness probe failed: timed out after 1s (details left out)"}, r.lines())
}

// No workload is better than a wrong one.
func TestRecorder_WorkloadOfJobs(t *testing.T) {
	r := newTester(t, false)
	named := func(kind, name string) *unstructured.Unstructured {
		o := parse(t, web)
		o.SetKind(kind)
		o.SetName(name)
		if kind == "CronJob" {
			o.SetAPIVersion("batch/v1")
		}
		return o
	}
	r.listed(parse(t, web), named("StatefulSet", "db"), named("CronJob", "report"), named("DaemonSet", "logs"))
	for _, test := range []struct{ kind, name, want string }{
		{"Pod", "web-db-x2k4f", ""},
		{"Pod", "web-v2-x2k4f", ""},
		{"Pod", "db-1-x2k4f", ""},
		{"Pod", "db-x2k4f", ""},
		{"Pod", "report-0", ""},
		{"Pod", "web-7d9c5b8f6d-x2k4f", "Deployment web"},
		{"Pod", "db-1", "StatefulSet db"},
		{"Pod", "logs-x2k4f", "DaemonSet logs"},
		{"Pod", "report-29500000-x2k4f", "CronJob report"},
		{"Job", "report-29500000", "CronJob report"},
		{"Job", "db-1", "Job db-1"},
		{"ReplicaSet", "web-7d9c5b8f6d", "Deployment web"},
	} {
		k := agentlink.Key{Kind: test.kind, Namespace: "shop", Name: test.name}
		of := ""
		if w := r.workloadOf(k); w != nil {
			of = w.Kind + " " + w.Name
		}
		assert.Equal(t, test.want, of, test.name)
	}
}

func replicaSet(t *testing.T, name, revision, history, image, created string) *unstructured.Unstructured {
	t.Helper()
	return parse(t, fmt.Sprintf(`{apiVersion: apps/v1, kind: ReplicaSet, metadata: {name: %s, namespace: shop, creationTimestamp: %q,
		annotations: {deployment.kubernetes.io/revision: %q, deployment.kubernetes.io/revision-history: %q},
		ownerReferences: [{apiVersion: apps/v1, kind: Deployment, name: web, uid: u, controller: true}]}, spec: {template: {spec: {containers: [{name: app, image: %q}]}}}}`,
		name, created, revision, history, image))
}

// backfilled returns what is found of the time since then.
func (r *tester) backfilled(since time.Time) (out []string) {
	r.t.Helper()
	require.True(r.t, r.backfill(r.t.Context(), since))
	for _, c := range r.take() {
		if c.GetKind() == rollout {
			assert.True(r.t, c.GetBackfilled())
			out = append(out, strings.TrimSpace(fmt.Sprint(c.GetAt().AsTime().Format("01-02 15:04 "), c.GetRevision(), " ", c.GetFields()[0].GetAfter(), " ", c.GetMessage())))
		}
	}
	return out
}

// Somebody who goes back to an old revision gives it a new number, but not a new time.
func TestRecorder_BackfillKeepsOrder(t *testing.T) {
	since := time.Date(2026, 2, 22, 0, 0, 0, 0, time.UTC)
	recorder := func(left ...runtime.Object) *tester {
		r := newTester(t, false)
		r.client = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds(), left...)
		return r
	}
	r := recorder(replicaSet(t, "web-1", "3", "1", "web:1", "2026-02-26T00:00:00Z"), replicaSet(t, "web-2", "2", "", "web:2", "2026-03-01T10:00:00Z"))
	assert.Equal(t, []string{"02-26 00:00 1 web:1", "03-01 10:00 2 web:2", "03-01 10:00 3 web:1 " + timeUnknown}, r.backfilled(since))
	assert.Equal(t, []string{"03-01 10:00 2 web:2", "03-01 10:00 3 web:1 " + timeUnknown}, r.backfilled(since.Add(6*24*time.Hour)), "those before have an order too")

	r = recorder(replicaSet(t, "web-1", "4", "1", "web:1", "2026-02-26T00:00:00Z"), replicaSet(t, "web-2", "2", "", "web:2", "2026-02-27T00:00:00Z"),
		replicaSet(t, "web-3", "5", "3", "web:3", "2026-02-28T00:00:00Z"), replicaSet(t, "web-6", "6", "", "web:6", "2026-03-01T00:00:00Z"))
	assert.Equal(t, []string{"02-26 00:00 1 web:1", "02-27 00:00 2 web:2", "02-28 00:00 3 web:3", "02-28 00:00 4 web:1 " + timeUnknown,
		"02-28 00:00 5 web:3 " + timeUnknown, "03-01 00:00 6 web:6"}, r.backfilled(since))

	revision := func(name string, number int, image, created string) *unstructured.Unstructured {
		return parse(t, fmt.Sprintf(`{apiVersion: apps/v1, kind: ControllerRevision, metadata: {name: %s, namespace: shop, creationTimestamp: %q,
			ownerReferences: [{apiVersion: apps/v1, kind: StatefulSet, name: db, uid: d, controller: true}]}, revision: %d, data: {spec: {template: {spec: {containers: [{name: db, image: %q}]}}}}}`,
			name, created, number, image))
	}
	r = recorder(revision("db-1", 3, "db:1", "2026-02-26T00:00:00Z"), revision("db-2", 2, "db:2", "2026-02-27T00:00:00Z"))
	assert.Equal(t, []string{"02-27 00:00 2 db:2", "02-27 00:00 3 db:1 " + timeUnknown}, r.backfilled(since))
}

// A rollback that happened while no agent ran is after the rollout that the agent saw
// live, which has the time when it was seen.
func TestRecorder_BackfillRollbackAfterRestart(t *testing.T) {
	known := time.Date(2026, 3, 1, 12, 10, 0, 700_000_000, time.UTC)
	at := func(left ...runtime.Object) (out map[string]time.Time) {
		r := newTester(t, false)
		r.client = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds(), left...)
		r.Backfill(&known)
		require.NotNil(t, r.lookSince)
		require.True(t, r.backfill(t.Context(), *r.lookSince))
		out = map[string]time.Time{}
		for _, c := range r.take() {
			if c.GetKind() == rollout {
				out[c.GetRevision()] = c.GetAt().AsTime()
			}
		}
		return out
	}
	rollback := replicaSet(t, "web-1", "3", "1", "web:1", "2026-03-01T12:00:00Z")
	second := replicaSet(t, "web-2", "2", "", "web:2", "2026-03-01T12:10:00Z")
	times := at(rollback, second)
	assert.Equal(t, known, times["3"], "not before the rollout that is stored")
	assert.Equal(t, time.Date(2026, 3, 1, 12, 10, 0, 0, time.UTC), times["2"])

	times = at(rollback, second, replicaSet(t, "web-4", "4", "", "web:4", "2026-03-01T12:10:00Z"))
	assert.Equal(t, time.Date(2026, 3, 1, 12, 10, 0, 0, time.UTC), times["3"], "the next one is older than the last stored change")

	r := newTester(t, false)
	r.client = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds(),
		replicaSet(t, "web-1", "3", "1", "web:1", "2026-02-25T00:00:00Z"), replicaSet(t, "web-2", "2", "", "web:2", "2026-02-26T00:00:00Z"))
	r.Backfill(&known)
	require.True(t, r.backfill(t.Context(), *r.lookSince))
	assert.Empty(t, r.take(), "one of long ago isn't new")
}

func listKinds() map[schema.GroupVersionResource]string {
	return map[schema.GroupVersionResource]string{
		{Group: "apps", Version: "v1", Resource: "controllerrevisions"}: "ControllerRevisionList", {Group: "apps", Version: "v1", Resource: "replicasets"}: "ReplicaSetList",
	}
}

// A rollout that is found after a break has the time when it was, if that is known.
func TestRecorder_RolloutDuringBreak(t *testing.T) {
	next := func() *unstructured.Unstructured {
		return edit(t, web, "web:1", "web:2", "generation: 1", "generation: 2", `revision: "1"`, `revision: "2"`)
	}
	for name, test := range map[string]struct {
		sets []runtime.Object
		want string
	}{
		"known":   {[]runtime.Object{replicaSet(t, "web-2", "2", "", "example.com/web:2", "2026-03-01T12:01:00Z")}, "03-01 12:01 2 example.com/web:2"},
		"unknown": {[]runtime.Object{replicaSet(t, "web-2", "2", "0", "example.com/web:2", "2026-02-01T00:00:00Z")}, "03-01 12:00 2 example.com/web:2 " + timeUnknown},
		"gone":    {nil, "03-01 12:00 2 example.com/web:2 " + timeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTester(t, false)
			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds(), test.sets...)
			r.client = client
			r.listed(parse(t, web))
			r.take()
			r.of("Deployment").Watching(false)
			r.clock = r.clock.Add(30 * time.Minute)
			r.see(next())
			r.of("Deployment").Listed(map[agentlink.Key]bool{keyOf(next()): true})
			for _, c := range r.take() {
				assert.NotEqual(t, rollout, c.GetKind(), "not with the time when it was found")
			}
			away := errors.New("away")
			client.PrependReactor("list", "replicasets", func(k8stesting.Action) (bool, runtime.Object, error) { return away != nil, nil, away })
			require.False(t, r.backfill(t.Context(), *r.lookSince))
			away = nil
			require.True(t, r.backfill(t.Context(), *r.lookSince))
			require.Len(t, r.buffer.changes, 1)
			assert.Equal(t, "example.com/web:1", r.buffer.changes[0].change.GetFields()[0].GetBefore())
			c := r.take()[0]
			assert.Equal(t, test.want, strings.TrimSpace(fmt.Sprint(c.GetAt().AsTime().Format("01-02 15:04 "), c.GetRevision(), " ", c.GetFields()[0].GetAfter(), " ", c.GetMessage())))
			assert.Empty(t, r.missed)
		})
	}
}

func TestRecorder_ConfigMapDuringBreak(t *testing.T) {
	r := newTester(t, true)
	r.listed(parse(t, settings))
	r.of("ConfigMap").Watching(false)
	r.clock = r.clock.Add(30 * time.Minute)
	r.see(edit(t, settings, "a: x", "a: y", "namespace: shop", `namespace: shop, managedFields: [{manager: kubectl, operation: Update, time: "2026-03-01T12:10:00Z"}]`))
	changes := r.take()
	require.Len(t, changes, 1)
	assert.Equal(t, r.since.Add(10*time.Minute), changes[0].GetAt().AsTime())
}

// What the server may have stored already is sent again as it was, so that it knows it.
func TestBuffer_LossIsNotCountedTwice(t *testing.T) {
	r := newTester(t, false)
	r.buffer.maxCount = 1
	add := func() {
		r.clock = r.clock.Add(time.Second)
		r.put(changeOf(rollout, r.clock, nodeKey("a"), nil))
	}
	lost := func(number uint64) (string, bool) {
		b, more := r.Next(1<<20, number)
		if b.GetDropped() == 0 {
			return "", more
		}
		return fmt.Sprint(b.GetDropped(), " ", b.GetDroppedFrom().AsTime().Sub(r.since), " ", b.GetDroppedTo().AsTime().Sub(r.since)), more
	}
	add()
	add()
	first, more := lost(1)
	assert.Equal(t, "1 1s 1s", first)
	assert.False(t, more)
	r.Connected()
	add()
	add()
	again, more := lost(1)
	assert.Equal(t, first, again)
	assert.True(t, more)
	second, more := lost(2)
	assert.Equal(t, "2 2s 3s", second)
	assert.False(t, more)
	r.Confirmed(1)
	r.Connected()
	again, _ = lost(1)
	assert.Equal(t, second, again)
	r.Confirmed(1)
	r.Connected()
	again, _ = lost(1)
	assert.Empty(t, again)
}

func TestRecorder_EventsAreKept(t *testing.T) {
	r := newTester(t, true)
	r.listed()
	events := r.of("Event")
	events.Watching(false)
	r.clock = r.clock.Add(2 * time.Minute)
	assert.Equal(t, []string{"watchFailed 0- kubernetesEvent"}, r.gapsSent(1))
	events.Listed(nil)
	assert.Equal(t, []string{"watchFailed 0-0 kubernetesEvent"}, r.gapsSent(2), "the list has all of them, so it is taken back")
	r.Confirmed(2)
	events.Watching(false)
	r.clock = r.clock.Add(eventsKept)
	events.Listed(nil)
	assert.Equal(t, []string{"watchFailed 120-1920 kubernetesEvent"}, r.gapsSent(3))
}

// Of ConfigMaps with too many keys only a hash is kept.
func TestRecorder_ConfigMapsWithManyKeys(t *testing.T) {
	r := newTester(t, true)
	r.maxConfigFields = 3
	paths := func() (out []string) {
		for _, c := range r.take() {
			for _, f := range c.GetFields() {
				assert.True(t, f.GetValueWithheld())
				out = append(out, f.GetPath())
			}
		}
		r.repeats = map[string]*repeat{}
		return out
	}
	other := strings.Replace(settings, "name: settings", "name: other", 1)
	r.listed(parse(t, settings), parse(t, other))
	require.Empty(t, paths())
	r.see(edit(t, settings, "a: x", "a: y"))
	assert.Equal(t, []string{"data.a"}, paths())
	r.see(edit(t, other, "a: x", "a: y"))
	assert.Equal(t, []string{"data"}, paths(), "it changed, but which key isn't known")
	r.see(edit(t, other, "a: x", "a: y", "namespace: shop", "namespace: shop, labels: {a: b}"))
	assert.Empty(t, paths())

	r.of("ConfigMap").Deleted(keyOf(parse(t, settings)))
	r.take()
	r.see(edit(t, other, "a: x", "a: z"))
	assert.Equal(t, []string{"data"}, paths())
	r.see(edit(t, other, "a: x", "a: z", "b: x", "b: y"))
	assert.Equal(t, []string{"data.b"}, paths(), "there is room again")
	r.maxConfigFields = 1
	r.see(edit(t, other, "a: x", "a: y", "b: x", "b: y"))
	assert.Equal(t, []string{"data.a"}, paths(), "known one last time")
	assert.Equal(t, 1, r.configFields)
	r.see(edit(t, other, "data: {a: x, b: x}", "data: {}"))
	assert.Equal(t, []string{"data"}, paths())
	assert.Zero(t, r.configFields)
}

// What is recorded as one change says how many fields it leaves out.
func TestRecorder_RepeatedChangesCountAllFields(t *testing.T) {
	const config = `{apiVersion: v1, kind: ConfigMap, metadata: {name: settings, namespace: shop}, data: {%s}}`
	object := func(from, to int, value string) *unstructured.Unstructured {
		data := make([]string, 0, 200)
		for i := range 200 {
			v := "a"
			if i >= from && i < to {
				v = value
			}
			data = append(data, fmt.Sprintf("k%03d: %s", i, v))
		}
		return parse(t, fmt.Sprintf(config, strings.Join(data, ", ")))
	}
	merged := func(objects ...*unstructured.Unstructured) string {
		r := newTester(t, true)
		r.listed(object(0, 0, ""))
		r.see(object(0, 1, "b"))
		require.Len(t, r.take(), 1)
		for _, o := range objects {
			r.see(o)
		}
		r.clock = r.clock.Add(repeatWithin)
		r.flush()
		changes := r.take()
		require.Len(t, changes, 1)
		assert.Len(t, changes[0].GetFields(), maxFields)
		return changes[0].GetMessage()
	}
	// The first of them also changes k000 back.
	assert.Equal(t, "2 other fields changed too", merged(object(1, 26, "b"), object(26, 52, "b")))
	assert.Equal(t, "10 other fields changed too", merged(object(1, 60, "b")), "one that is alone is the same")
	assert.Equal(t, "at least 81 other fields changed too", merged(object(1, 60, "b"), object(60, 131, "b")), "which ones they were isn't kept")
}

func TestRecorder_StartsWhenOldPodsAreGone(t *testing.T) {
	const ready = "observedGeneration: 1, replicas: 2, updatedReplicas: 2, availableReplicas: 2"
	for reason, want := range map[string][]string{
		"ReplicaSetUpdated":        {"rollout web Completed 1 availableReplicas=>2 replicas=2>2"},
		"ProgressDeadlineExceeded": {"rollout web Completed 1 availableReplicas=>2 replicas=2>2"},
		"NewReplicaSetAvailable":   nil,
		"DeploymentPaused":         nil,
	} {
		t.Run(reason, func(t *testing.T) {
			r := newTester(t, false)
			r.listed(edit(t, web, ready, "observedGeneration: 1, replicas: 2, updatedReplicas: 2, availableReplicas: 0, conditions: [{type: Progressing, reason: "+reason+"}]"))
			r.see(parse(t, web))
			assert.Equal(t, want, r.lines())
		})
	}
}

// A Deployment that failed long before the agent started isn't recorded as failed
// at its next status change, with that time.
func TestRecorder_OldFailureIsNotRecordedLater(t *testing.T) {
	const ready = "observedGeneration: 1, replicas: 2, updatedReplicas: 2, availableReplicas: 2"
	stuck := func(available int) *unstructured.Unstructured {
		return edit(t, web, ready, fmt.Sprintf("observedGeneration: 1, replicas: 2, updatedReplicas: 2, availableReplicas: %d, conditions: [{type: Progressing, status: \"False\", reason: ProgressDeadlineExceeded, message: timed out, lastTransitionTime: \"2026-01-02T00:00:00Z\"}]", available))
	}
	r := newTester(t, false)
	r.listed(stuck(0))
	r.see(stuck(1))
	assert.Empty(t, r.lines(), "the failure was long before the agent started")
	r.see(stuck(2))
	assert.Equal(t, []string{"rollout web Completed 1 availableReplicas=>2 replicas=2>2"}, r.lines())
}

// A StatefulSet or DaemonSet that is finished before its ControllerRevision arrives
// is completed then, not at its next status change.
func TestRecorder_CompletedBecomesKnownWithItsRevision(t *testing.T) {
	const workload = `{apiVersion: apps/v1, kind: %s, metadata: {name: db, namespace: shop, uid: d, generation: %d, resourceVersion: "%d"}, spec: {%s
		template: {spec: {containers: [{name: db, image: "db:%d"}]}}}, status: {observedGeneration: %d, %s}}`
	for _, tt := range []struct{ kind, spec, old, done, notready string }{
		{
			"StatefulSet", "replicas: 2,", "currentRevision: a, updateRevision: a, readyReplicas: 2, availableReplicas: 2",
			"currentRevision: b, updateRevision: b, readyReplicas: 2, availableReplicas: 2",
			"currentRevision: b, updateRevision: b, readyReplicas: 1, availableReplicas: 1",
		},
		{
			"DaemonSet", "", "desiredNumberScheduled: 3, updatedNumberScheduled: 3, numberAvailable: 3",
			"desiredNumberScheduled: 3, updatedNumberScheduled: 3, numberAvailable: 3",
			"desiredNumberScheduled: 3, updatedNumberScheduled: 2, numberAvailable: 2",
		},
	} {
		t.Run(tt.kind, func(t *testing.T) {
			object := func(generation, version, observed int, status string) *unstructured.Unstructured {
				return parse(t, fmt.Sprintf(workload, tt.kind, generation, version, tt.spec, generation, observed, status))
			}
			revision := func(number, version int) *unstructured.Unstructured {
				return parse(t, fmt.Sprintf(`{apiVersion: apps/v1, kind: ControllerRevision, metadata: {name: db-%d, namespace: shop, resourceVersion: "%d",
					ownerReferences: [{apiVersion: apps/v1, kind: %s, name: db, uid: d, controller: true}]}, revision: %d,
					data: {spec: {template: {spec: {containers: [{name: db, image: "db:%d"}]}}}}}`, number, version, tt.kind, number, number))
			}
			r := newTester(t, false)
			r.version = 9
			r.listed(object(1, 0, 1, tt.old))
			r.of("ControllerRevision").Seen(revision(1, 5))
			r.take()
			r.of(tt.kind).Seen(object(2, 50, 2, tt.done))
			r.take()
			at := r.clock
			r.of("ControllerRevision").Seen(revision(2, 41))
			changes := r.take()
			require.Len(t, changes, 2, "Started and Completed of revision 2")
			assert.Equal(t, "Started", changes[0].GetReason())
			assert.Equal(t, "Completed", changes[1].GetReason())
			for _, c := range changes {
				assert.True(t, c.GetAt().AsTime().Equal(at), "at %v, not %v", c.GetAt().AsTime(), at)
			}
			r.clock = r.clock.Add(72 * time.Hour)
			r.of(tt.kind).Seen(object(2, 900, 2, tt.notready))
			r.of(tt.kind).Seen(object(2, 901, 2, tt.done))
			assert.Empty(t, r.take(), "the rollout isn't completed again")

			// Both are listed again after a break, and Backfill records when it started.
			for _, kind := range []string{tt.kind, "ControllerRevision"} {
				r.of(kind).Watching(false)
			}
			r.clock = r.clock.Add(30 * time.Minute)
			at = r.clock
			r.of(tt.kind).Seen(object(3, 950, 3, tt.done))
			r.take()
			r.of("ControllerRevision").Seen(revision(3, 940))
			changes = r.take()
			require.Len(t, changes, 1, "Completed of revision 3")
			assert.Equal(t, "Completed 3", changes[0].GetReason()+" "+changes[0].GetRevision())
			assert.True(t, changes[0].GetAt().AsTime().Equal(at), "at %v, not %v", changes[0].GetAt().AsTime(), at)
			require.Len(t, r.missed, 1)
			r.clock = r.clock.Add(72 * time.Hour)
			r.of(tt.kind).Seen(object(3, 955, 3, tt.done))
			assert.Empty(t, r.take(), "it isn't completed again")
			for _, kind := range []string{tt.kind, "ControllerRevision"} {
				r.of(kind).Watching(true)
			}

			// Revision 5 is finished before the one that it replaced arrives.
			r.of(tt.kind).Seen(object(5, 960, 5, tt.done))
			r.take()
			reasons := func() (out []string) {
				for _, c := range r.take() {
					out = append(out, c.GetRevision()+" "+c.GetReason())
				}
				return out
			}
			r.of("ControllerRevision").Seen(revision(4, 950))
			assert.Equal(t, []string{"4 Started"}, reasons(), "nobody saw how it ended")
			r.of(tt.kind).Seen(object(5, 970, 5, tt.done))
			assert.Empty(t, reasons(), "also not with a later status")
			r.of("ControllerRevision").Seen(revision(5, 955))
			assert.Equal(t, []string{"5 Started", "5 Completed"}, reasons())
		})
	}
}

// Workloads and their ControllerRevisions come in any order.
func TestRecorder_ControllerRevisionComesFirst(t *testing.T) {
	const workload = `{apiVersion: apps/v1, kind: %s, metadata: {name: db, namespace: shop, uid: d, generation: %d, resourceVersion: "%d"}, spec: {%s
		template: {spec: {containers: [{name: db, image: "db:%d"}]}}}, status: {observedGeneration: %d, %s}}`
	for _, tt := range []struct{ kind, spec, old, done, completed string }{
		{
			"StatefulSet", "replicas: 2,", "currentRevision: a, updateRevision: a, readyReplicas: 2, availableReplicas: 2",
			"currentRevision: b, updateRevision: b, readyReplicas: 2, availableReplicas: 2", "rollout db Completed 2 availableReplicas=>2 replicas=2>2",
		},
		{
			"DaemonSet", "", "desiredNumberScheduled: 3, updatedNumberScheduled: 3, numberAvailable: 3",
			"desiredNumberScheduled: 3, updatedNumberScheduled: 3, numberAvailable: 3", "rollout db Completed 2 numberAvailable=>3",
		},
	} {
		object := func(generation, version, observed int, status string) *unstructured.Unstructured {
			return parse(t, fmt.Sprintf(workload, tt.kind, generation, version, tt.spec, generation, observed, status))
		}
		revision := func(number, version int) *unstructured.Unstructured {
			return parse(t, fmt.Sprintf(`{apiVersion: apps/v1, kind: ControllerRevision, metadata: {name: db-%d, namespace: shop, resourceVersion: "%d",
				ownerReferences: [{apiVersion: apps/v1, kind: %s, name: db, uid: d, controller: true}]}, revision: %d,
				data: {spec: {template: {spec: {containers: [{name: db, image: "db:%d"}]}}}}}`, number, version, tt.kind, number, number))
		}
		ends := func(lines []string) (out []string) {
			for _, l := range lines {
				if strings.Contains(l, "Completed") {
					out = append(out, l)
				}
			}
			return out
		}
		t.Run(tt.kind+" of before", func(t *testing.T) {
			r := newTester(t, false)
			r.version = 10
			r.listed(object(1, 0, 1, tt.old))
			r.of("ControllerRevision").Seen(revision(2, 30))
			require.Len(t, r.lines(), 1)
			r.of(tt.kind).Seen(object(1, 20, 1, tt.old))
			assert.Empty(t, r.lines(), "its status is of the time before the rollout")
			r.of(tt.kind).Seen(object(2, 40, 2, tt.done))
			assert.Equal(t, []string{tt.completed}, ends(r.lines()))
		})
		t.Run(tt.kind+" that is new", func(t *testing.T) {
			r := newTester(t, false)
			r.listed()
			r.of("ControllerRevision").Seen(revision(2, 30))
			require.Len(t, r.lines(), 1)
			r.of(tt.kind).Seen(object(2, 20, 0, tt.old))
			assert.Equal(t, 1, strings.Count(strings.Join(r.lines(), "\n"), "Created"))
			r.of(tt.kind).Seen(object(2, 40, 2, tt.done))
			assert.Equal(t, []string{tt.completed}, ends(r.lines()))
			assert.Empty(t, r.waiting)
		})
		t.Run(tt.kind+" that is listed late", func(t *testing.T) {
			r := newTester(t, false)
			r.of("ControllerRevision").Listed(nil)
			r.of("ControllerRevision").Seen(revision(1, 20))
			r.of("ControllerRevision").Seen(revision(2, 30))
			started := r.lines()
			require.Len(t, started, 2)
			assert.Contains(t, started[1], "image=db:1>db:2")
			r.of(tt.kind).Seen(object(2, 40, 2, tt.done))
			assert.Equal(t, []string{tt.completed}, r.lines())
		})
		t.Run(tt.kind+" that is another one", func(t *testing.T) {
			r := newTester(t, false)
			r.listed()
			r.of("ControllerRevision").Seen(revision(2, 30))
			other := object(2, 40, 2, tt.done)
			other.SetUID("e")
			r.of(tt.kind).Seen(other)
			assert.Empty(t, ends(r.lines()))
			assert.Empty(t, r.waiting)

			r.of("ControllerRevision").Seen(revision(3, 50))
			delete(r.workloads, keyOf(other))
			r.of("ControllerRevision").Seen(revision(4, 60))
			assert.Len(t, r.waiting, 1)
			r.clock = r.clock.Add(waitFor)
			r.flush()
			assert.Empty(t, r.waiting, "it isn't kept forever")
		})
	}
}
