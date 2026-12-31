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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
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
}

func TestRecorder_GapWithoutConfigMaps(t *testing.T) {
	r := newTester(t, false)
	r.since = time.Time{}
	r.settle()
	assert.True(t, r.since.IsZero(), "not everything was read yet")
}
