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
	leader := parse(t, `{apiVersion: v1, kind: ConfigMap, metadata: {name: lock, namespace: shop, annotations: {control-plane.alpha.kubernetes.io/leader: x}}}`)
	r.see(own)
	r.see(leader)
	assert.Empty(t, r.take())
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
