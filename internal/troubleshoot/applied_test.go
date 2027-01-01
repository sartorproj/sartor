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

package troubleshoot

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/integration"
)

const probeFails = "Readiness probe failed: timed out after 1s"

func agoTime(d time.Duration) *metav1.Time { return new(metav1.NewTime(time.Now().Add(-d))) }

func sizes(cpuRequest, cpuLimit, memory string) (v autoscalingv1alpha1.AppliedValues) {
	of := func(s string) *resource.Quantity {
		if s == "" {
			return nil
		}
		return new(resource.MustParse(s))
	}
	return autoscalingv1alpha1.AppliedValues{CPURequest: of(cpuRequest), CPULimit: of(cpuLimit), MemoryLimit: of(memory)}
}

// without is the change chg_1, which was made without Git. It began that long ago.
func without(ago time.Duration, from, to autoscalingv1alpha1.AppliedValues) *autoscalingv1alpha1.AppliedWorkload {
	return &autoscalingv1alpha1.AppliedWorkload{
		UID: "1", Change: "chg_1", Revision: 1, Phase: autoscalingv1alpha1.AppliedWatching, Since: *agoTime(ago), StartBefore: *agoTime(0),
		StartedAt: agoTime(ago), ActiveAt: agoTime(ago), RolledOutAt: agoTime(ago), Active: true,
		Containers: map[string]autoscalingv1alpha1.AppliedContainer{"app": {Template: from, From: from, To: to}},
	}
}

// reports says what the agent of east has applied last.
func (w *world) reports(applied *autoscalingv1alpha1.AppliedWorkload) {
	w.Helper()
	w.Clusters = clusters.NewStore(w.db)
	w.exec("UPDATE agents SET snapshot_at = now(), capabilities = array_append(capabilities, 'apply/v1')")
	content, err := json.Marshal(&autoscalingv1alpha1.AppliedResources{
		TypeMeta:   metav1.TypeMeta{APIVersion: autoscalingv1alpha1.GroupVersion.String(), Kind: "AppliedResources"},
		ObjectMeta: metav1.ObjectMeta{Name: autoscalingv1alpha1.AppliedResourcesName, Namespace: "shop"},
		Workloads:  map[string]autoscalingv1alpha1.AppliedWorkload{"Deployment/web": *applied},
	})
	require.NoError(w, err)
	w.exec(`INSERT INTO cluster_objects (cluster_id, api_group, kind, namespace, name, version, hash, content, memory)
		SELECT id, $1, 'AppliedResources', 'shop', 'applied', $2, 'x', $3, '[]' FROM clusters`,
		autoscalingv1alpha1.GroupVersion.Group, autoscalingv1alpha1.GroupVersion.Version, string(content))
}

// remembers adds what the history has of a change without Git.
func (w *world) remembers(id string, record autoscalingv1alpha1.ChangeRecord) {
	w.Helper()
	w.exec(`INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component)
		SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters ON CONFLICT DO NOTHING`)
	record.ID, record.CreatedAt = id, *agoTime(30 * time.Hour)
	if record.Applied == nil {
		record.Applied = &autoscalingv1alpha1.ChangeApplied{}
	}
	data, err := json.Marshal(record)
	require.NoError(w, err)
	w.exec(`INSERT INTO changes (id, workload_id, tailoring_namespace, tailoring_name, state, created_at, record)
		SELECT $1, id, 'shop', 'web', $2, now() - interval '30 hours', $3 FROM workloads`, id, record.State, string(data))
}

// applied does both. The history only knows that there is such a change.
func (w *world) applied(a *autoscalingv1alpha1.AppliedWorkload) {
	w.Helper()
	w.reports(a)
	w.remembers(a.Change, autoscalingv1alpha1.ChangeRecord{State: "open"})
}

// The alert is from 10 minutes ago.
func TestCause_Applied(t *testing.T) {
	rollout := func(w *world, ago time.Duration) {
		w.change(clusterchanges.Spec, ago, "", "", image)
		w.change(clusterchanges.Rollout, ago, "Started", "", "[]")
	}
	fails := func(w *world, reason, message string) {
		w.change(clusterchanges.KubernetesEvent, 11*time.Minute, reason, message, "[]")
	}
	halved := func(ago time.Duration) *autoscalingv1alpha1.AppliedWorkload {
		return without(ago, sizes("1", "2", "512Mi"), sizes("500m", "1", "512Mi"))
	}
	smaller := func(ago time.Duration) *autoscalingv1alpha1.AppliedWorkload {
		return without(ago, sizes("1", "", "512Mi"), sizes("1", "", "128Mi"))
	}
	// reached has all pods with the values that long ago, or none yet.
	reached := func(a *autoscalingv1alpha1.AppliedWorkload, ago time.Duration) *autoscalingv1alpha1.AppliedWorkload {
		if a.RolledOutAt = agoTime(ago); ago == 0 {
			a.RolledOutAt, a.Phase = nil, autoscalingv1alpha1.AppliedWaiting
		}
		return a
	}
	superseded := func(a *autoscalingv1alpha1.AppliedWorkload, ago time.Duration) *autoscalingv1alpha1.AppliedWorkload {
		a.Phase, a.Since, a.Active = autoscalingv1alpha1.AppliedSuperseded, *agoTime(ago), false
		return a
	}
	memory := func(from, to string) string {
		return `[{"path": "spec.template.spec.containers[name=app].resources.limits.memory", "before": "` + from + `", "after": "` + to + `"}]`
	}
	// past is a change that took memory and that only the history has.
	past := func(reason string) autoscalingv1alpha1.ChangeRecord {
		of := func(memory string) []autoscalingv1alpha1.ContainerResourcesRecord {
			return []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
				Limits: &autoscalingv1alpha1.ResourceValues{Memory: new(resource.MustParse(memory))},
			}}}
		}
		return autoscalingv1alpha1.ChangeRecord{
			State: "closed", MergedAt: agoTime(5 * time.Hour), Before: of("512Mi"), Written: of("128Mi"),
			Applied: &autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedSuperseded, Reason: reason, Since: agoTime(4 * time.Hour), Over: true},
		}
	}
	killed := func(w *world) {
		s := quiet()
		s.OOMKills, s.LastOOMKill = new(int32(1)), new(time.Now().Add(-11*time.Minute))
		w.signals(s)
	}
	const halvedText = "Sartor changed the resources of Deployment web without Git (resources.requests.cpu of app 1 → 500m, resources.limits.cpu of app 2 → 1) "
	for name, c := range map[string]struct {
		before     func(w *world)
		confidence Confidence
		kind       CauseKind
		says, not  string
		linked     bool
	}{
		"nothing else": {func(w *world) {
			w.applied(halved(12 * time.Minute))
			fails(w, "Unhealthy", probeFails)
		}, Likely, SartorChange, "Likely cause: " + halvedText + "2 minutes before the alert", "pull request", true},
		"a harmless rollout before it": {func(w *world) {
			rollout(w, 14*time.Minute)
			w.applied(halved(12 * time.Minute))
			fails(w, "Unhealthy", probeFails)
		}, Likely, SartorChange, "1 other change in the 30 minutes before the alert", "Likely cause: Deployment web was changed", true},
		"a harmless rollout within the same minute": {func(w *world) {
			rollout(w, 12*time.Minute)
			w.applied(halved(12*time.Minute + 10*time.Second))
			fails(w, "Unhealthy", probeFails)
		}, Possible, Rollout, "It can come from this as well: " + halvedText + "2 minutes before the alert", "Likely", true},
		"a harmless rollout after it": {func(w *world) {
			w.applied(halved(14 * time.Minute))
			rollout(w, 12*time.Minute)
			fails(w, "Unhealthy", probeFails)
		}, Possible, Rollout, "It can come from this as well: " + halvedText + "4 minutes before the alert", "Likely", true},
		"an image that can't be pulled": {func(w *world) {
			w.applied(halved(12 * time.Minute))
			rollout(w, 14*time.Minute)
			fails(w, "ErrImagePull", "")
		}, Likely, Rollout, "Likely cause: Deployment web was changed", "without Git", false},
		"more of everything": {func(w *world) {
			w.applied(without(12*time.Minute, sizes("500m", "1", "512Mi"), sizes("1", "", "1Gi")))
			rollout(w, 14*time.Minute)
			fails(w, "BackOff", "")
		}, Likely, Rollout, "Likely cause: Deployment web was changed", "without Git", false},
		"more, and no node for it": {func(w *world) {
			w.applied(without(12*time.Minute, sizes("500m", "", ""), sizes("4", "", "")))
			fails(w, "FailedScheduling", "0/3 nodes are available")
		}, Likely, SartorChange, "resources.requests.cpu of app 500m → 4", "", true},
		"only near in time": {func(w *world) { w.applied(halved(12 * time.Minute)) },
			Possible, SartorChange, "Nothing else shows that the alert comes from it", "Likely", true},
		"an hour before": {func(w *world) { w.applied(halved(75 * time.Minute)) },
			Possible, SartorChange, halvedText + "65 minutes before the alert", "Likely", true},
		"long before": {func(w *world) { w.applied(halved(5 * time.Hour)) }, Unknown, "", "Sartor found nothing", "", false},
		"after the alert": {func(w *world) {
			w.applied(halved(5 * time.Minute))
			fails(w, "Unhealthy", probeFails)
		}, Possible, PodsFail, "Probes fail", "without Git", false},
		"throttled": {func(w *world) {
			s := quiet()
			s.ThrottledPercent = new(60.0)
			w.signals(s)
			w.applied(halved(12 * time.Minute))
		}, Possible, SartorChange, "The container app needs more CPU than its limit\n• It was slowed down in 60%", "Nothing else shows", true},
		"killed with less memory": {func(w *world) {
			killed(w)
			w.applied(smaller(5 * time.Hour))
		}, Likely, OutOfMemory, "Its memory limit was lowered 4 hours before the alert, by Sartor without Git", "", true},
		"killed with less memory, but it was undone": {func(w *world) {
			killed(w)
			a := smaller(5 * time.Hour)
			a.Phase, a.Since, a.Active = autoscalingv1alpha1.AppliedUndone, *agoTime(4 * time.Hour), false
			w.applied(a)
		}, Likely, OutOfMemory, "was killed", "was lowered", false},
		"killed with what the undo gave back": {func(w *world) {
			killed(w)
			a := without(5*time.Hour, sizes("1", "", "128Mi"), sizes("1", "", "512Mi"))
			a.Phase, a.Since, a.Active = autoscalingv1alpha1.AppliedUndone, *agoTime(20 * time.Minute), false
			w.applied(a)
		}, Likely, OutOfMemory, "Its memory limit was lowered 10 minutes before the alert, by Sartor without Git", "", true},
		"new pods get the smaller memory": {func(w *world) {
			w.applied(smaller(5 * time.Hour))
			rollout(w, 12*time.Minute)
			fails(w, "BackOff", "")
		}, Possible, Rollout, "It can come from this as well: All pods of Deployment web had the resources that Sartor changed without Git (resources.limits.memory of app 512Mi → 128Mi) 4 hours before", "Likely", true},
		"undone": {func(w *world) {
			a := halved(12 * time.Minute)
			a.Phase, a.Since, a.Active = autoscalingv1alpha1.AppliedUndone, *agoTime(7*time.Minute + 30*time.Second), false
			w.applied(a)
			fails(w, "Unhealthy", probeFails)
		}, Likely, SartorChange, "It was undone 2 minutes after the alert", "", true},
		"undone before anything failed": {func(w *world) {
			a := halved(25 * time.Minute)
			a.Phase, a.Since, a.Active = autoscalingv1alpha1.AppliedUndone, *agoTime(20 * time.Minute), false
			w.applied(a)
			fails(w, "Unhealthy", probeFails)
		}, Possible, SartorChange, "It was undone 10 minutes before the alert", "Likely", true},
		"only a first pod": {func(w *world) {
			a := halved(12 * time.Minute)
			a.ActiveAt, a.RolledOutAt, a.Active, a.Phase = nil, nil, false, autoscalingv1alpha1.AppliedFirst
			w.applied(a)
			fails(w, "Unhealthy", probeFails)
		}, Likely, SartorChange, "Sartor changed the resources of a first pod of Deployment web without Git", "", true},
		"the last pods": {func(w *world) {
			a := halved(12 * time.Minute)
			a.StartedAt, a.ActiveAt = agoTime(70*time.Minute), agoTime(65*time.Minute)
			w.applied(a)
			fails(w, "Unhealthy", probeFails)
		}, Likely, SartorChange, "All pods of Deployment web had the resources that Sartor changed without Git", "other change", true},
		"a rollout gives it to the last pods": {func(w *world) {
			w.applied(reached(halved(5*time.Hour), 12*time.Minute))
			rollout(w, 14*time.Minute)
			fails(w, "Unhealthy", probeFails)
		}, Possible, Rollout, "It can come from this as well: All pods of Deployment web had the resources that Sartor changed without Git", "Likely", true},
		"a rollout gives all pods less memory": {func(w *world) {
			w.applied(reached(smaller(5*time.Hour), 12*time.Minute))
			rollout(w, 14*time.Minute)
			fails(w, "BackOff", "")
		}, Possible, Rollout, "It can come from this as well: All pods of Deployment web had the resources that Sartor changed without Git", "Likely", true},
		"a rollout that had begun gives all pods less memory": {func(w *world) {
			w.applied(reached(smaller(13*time.Minute), 11*time.Minute+30*time.Second))
			rollout(w, 15*time.Minute)
			fails(w, "BackOff", "")
		}, Possible, Rollout, "It can come from this as well: All pods of Deployment web had the resources that Sartor changed without Git", "Likely", true},
		"a slow rollout gives it to the last pods": {func(w *world) {
			w.applied(reached(smaller(5*time.Hour), 12*time.Minute))
			rollout(w, 55*time.Minute)
			fails(w, "BackOff", "")
		}, Possible, SartorChange, "It can come from this as well: Deployment web was changed", "Likely", true},
		"more pods before the last ones have it": {func(w *world) {
			w.applied(reached(halved(75*time.Minute), 12*time.Minute))
			w.change(clusterchanges.Spec, 14*time.Minute, "", "", `[{"path": "spec.replicas", "before": "2", "after": "3"}]`)
			fails(w, "Unhealthy", probeFails)
		}, Likely, SartorChange, "1 other change in the 30 minutes before the alert", "", true},
		"less memory, and all pods are new": {func(w *world) {
			w.applied(smaller(12 * time.Minute))
			fails(w, "BackOff", "")
		}, Likely, SartorChange, "All pods of Deployment web had the resources that Sartor changed without Git", "other change", true},
		"less memory, and no pod is new": {func(w *world) {
			w.applied(reached(smaller(12*time.Minute), 0))
			fails(w, "Unhealthy", probeFails)
		}, Possible, PodsFail, "Probes fail", "without Git", false},
		"less memory with more cpu, and no pod is new": {func(w *world) {
			w.applied(reached(without(12*time.Minute, sizes("500m", "", "512Mi"), sizes("1", "", "128Mi")), 0))
			fails(w, "Unhealthy", probeFails)
		}, Possible, PodsFail, "Probes fail", "without Git", false},
		"less memory with more cpu, and no node for it": {func(w *world) {
			w.applied(reached(without(12*time.Minute, sizes("500m", "", "512Mi"), sizes("4", "", "128Mi")), 0))
			fails(w, "FailedScheduling", "0/3 nodes are available")
		}, Likely, SartorChange, "resources.requests.cpu of app 500m → 4", "", true},
		"less memory right after a rollout": {func(w *world) {
			w.applied(reached(smaller(12*time.Minute), 0))
			rollout(w, 14*time.Minute)
			fails(w, "Unhealthy", probeFails)
		}, Possible, Rollout, "It can come from this as well: Sartor changed the resources of Deployment web without Git", "Likely", true},
		"less memory after an undo, and no pod is new": {func(w *world) {
			a := without(5*time.Hour, sizes("1", "", "128Mi"), sizes("1", "", "512Mi"))
			a.Phase, a.Since, a.Active = autoscalingv1alpha1.AppliedUndone, *agoTime(12 * time.Minute), false
			w.applied(a)
			fails(w, "Unhealthy", probeFails)
		}, Possible, PodsFail, "Probes fail", "without Git", false},
		"superseded, then killed with more memory": {func(w *world) {
			killed(w)
			w.applied(superseded(smaller(5*time.Hour), 70*time.Minute))
			w.change(clusterchanges.Spec, 70*time.Minute, "", "", memory("512Mi", "1Gi"))
		}, Likely, OutOfMemory, "was killed", "was lowered", false},
		"superseded, then an image that fails": {func(w *world) {
			w.applied(superseded(smaller(5*time.Hour), 70*time.Minute))
			rollout(w, 14*time.Minute)
			fails(w, "BackOff", "")
		}, Likely, Rollout, "Likely cause: Deployment web was changed", "without Git", false},
		"superseded before anything failed": {func(w *world) {
			w.applied(superseded(halved(25*time.Minute), 20*time.Minute))
			fails(w, "Unhealthy", probeFails)
		}, Possible, SartorChange, "The workload itself got other values 10 minutes before the alert", "Likely", true},
		"superseded because of the alert": {func(w *world) {
			w.applied(superseded(halved(12*time.Minute), 7*time.Minute+30*time.Second))
			fails(w, "Unhealthy", probeFails)
		}, Likely, SartorChange, "The workload itself got other values 2 minutes after the alert", "", true},
		"superseded an hour before": {func(w *world) { w.applied(superseded(halved(80*time.Minute), 75*time.Minute)) },
			Unknown, "", "Sartor found nothing", "", false},
		"superseded, and only in the history": {func(w *world) {
			killed(w)
			w.remembers("chg_1", past("Template"))
		}, Likely, OutOfMemory, "was killed", "was lowered", false},
		"superseded, and unknown to the history": {func(w *world) {
			killed(w)
			w.reports(superseded(smaller(5*time.Hour), 4*time.Hour))
		}, Likely, OutOfMemory, "was killed", "was lowered", false},
		"replaced by the next change, which keeps the memory": {func(w *world) {
			killed(w)
			w.remembers("chg_1", past(engine.AppliedReplaced))
		}, Likely, OutOfMemory, "Its memory limit was lowered 4 hours before the alert, by Sartor without Git", "", true},
		"less memory, then more from somebody": {func(w *world) {
			killed(w)
			w.applied(smaller(5 * time.Hour))
			w.change(clusterchanges.Spec, 70*time.Minute, "", "", memory("512Mi", "1Gi"))
		}, Likely, OutOfMemory, "was killed", "was lowered", false},
		"not begun": {func(w *world) {
			a := halved(12 * time.Minute)
			a.StartedAt, a.ActiveAt, a.RolledOutAt, a.Active, a.Phase = nil, nil, nil, false, autoscalingv1alpha1.AppliedChecking
			w.applied(a)
			fails(w, "Unhealthy", probeFails)
		}, Possible, PodsFail, "Probes fail", "without Git", false},
		"unknown to the history": {func(w *world) {
			w.reports(halved(12 * time.Minute))
			fails(w, "Unhealthy", probeFails)
		}, Likely, SartorChange, halvedText, "", false},
		"only in the history": {func(w *world) {
			w.remembers("chg_1", autoscalingv1alpha1.ChangeRecord{
				State: "merged", MergedAt: agoTime(12 * time.Minute), Applied: &autoscalingv1alpha1.ChangeApplied{Phase: autoscalingv1alpha1.AppliedDone, Over: true},
				Before: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
					Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse("1"))}, Limits: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse("2"))},
				}}},
				Written: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
					Requests: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse("500m"))}, Limits: &autoscalingv1alpha1.ResourceValues{CPU: new(resource.MustParse("1"))},
				}}},
			})
			fails(w, "Unhealthy", probeFails)
		}, Likely, SartorChange, halvedText, "#0", true},
		"a gap before the failure": {func(w *world) {
			w.applied(halved(25 * time.Minute))
			fails(w, "Unhealthy", probeFails)
			w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, to_at, reason) SELECT id, now() - interval '20 minutes', now() - interval '15 minutes', 'agentAway' FROM clusters")
		}, Possible, SartorChange, "something else can have changed, which wasn't recorded", "Likely", true},
		"the agent is away": {func(w *world) {
			w.applied(halved(12 * time.Minute))
			w.exec("UPDATE agents SET last_seen_at = now() - interval '1 hour'")
		}, Possible, SartorChange, "Changes of Sartor: " + agentAway, "Likely", true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.signals(quiet())
			c.before(w)
			e := w.investigated()
			text := causeText(&e.Cause)
			assert.Equal(t, c.confidence, e.Cause.Confidence, text)
			assert.Equal(t, c.kind, e.Cause.Kind, text)
			assert.Contains(t, text, c.says)
			if c.not != "" {
				assert.NotContains(t, text, c.not)
			}
			link := integration.Link{Text: "Open the change", URL: "https://sartor.example.com/changes/chg_1"}
			m := w.content(firstMessage)
			assert.Contains(t, m.Text, text)
			if c.linked {
				assert.Equal(t, "chg_1", e.Cause.SartorChange)
				assert.Contains(t, m.Links, link)
			} else {
				assert.Empty(t, e.Cause.SartorChange)
				assert.NotContains(t, m.Links, link)
			}
			for _, f := range m.Facts {
				assert.NotContains(t, f.Value, "#0")
			}
		})
	}
}

// The steps are among the changes of a message, and only those of the alert's workload are known.
func TestApplied_Steps(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	a := without(40*time.Minute, sizes("1", "", "512Mi"), sizes("500m", "", "128Mi"))
	a.ActiveAt, a.RolledOutAt = agoTime(30*time.Minute), agoTime(20*time.Minute)
	a.Phase, a.Since = autoscalingv1alpha1.AppliedUndone, *agoTime(8*time.Minute + 30*time.Second)
	w.applied(a)
	e := w.investigated()
	lines := w.content(firstMessage).Changes
	got := make([]string, 0, len(lines))
	for _, l := range lines {
		got = append(got, l.Text)
	}
	const all = "(resources.requests.cpu of app 1 → 500m, resources.limits.memory of app 512Mi → 128Mi), "
	assert.Equal(t, []string{
		"Sartor changed the resources of a first pod of Deployment web without Git (resources.requests.cpu of app 1 → 500m), 30 minutes before the alert",
		"Sartor changed the resources of Deployment web without Git " + all + "20 minutes before the alert",
		"All pods of Deployment web had the resources that Sartor changed without Git " + all + "10 minutes before the alert",
		"The change of Sartor to the resources of Deployment web without Git was undone (resources.requests.cpu of app 500m → 1, resources.limits.memory of app 128Mi → 512Mi), 1 minute after the alert",
	}, got)
	assert.Equal(t, Ready, e.Sartor.Status)
	require.Len(t, e.Sartor.Items, 1)

	w = newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.applied(a)
	w.exec("UPDATE cluster_objects SET content = replace(content::text, 'Deployment/web', 'Deployment/other')::jsonb")
	w.exec("UPDATE workloads SET name = 'other'")
	e = w.investigated()
	assert.Empty(t, e.Sartor.Applied)
	assert.Empty(t, e.Sartor.Items)
	assert.Equal(t, Unknown, e.Cause.Confidence)
}

func TestLessOf(t *testing.T) {
	for _, c := range []struct {
		from, to   autoscalingv1alpha1.AppliedValues
		less, more bool
	}{
		{sizes("1", "", ""), sizes("500m", "", ""), true, false},
		{sizes("500m", "", ""), sizes("1", "", ""), false, true},
		{sizes("1", "", ""), sizes("", "", ""), true, false},
		{sizes("", "", ""), sizes("1", "", ""), false, true},
		{sizes("", "1", ""), sizes("", "", ""), false, false},
		{sizes("", "", ""), sizes("", "1", ""), true, false},
		{sizes("1", "1", "1Gi"), sizes("1000m", "1", "1024Mi"), false, false},
	} {
		container := func(v autoscalingv1alpha1.AppliedValues) map[string]autoscalingv1alpha1.AppliedValues {
			return map[string]autoscalingv1alpha1.AppliedValues{"app": v}
		}
		x := &clusterchanges.Change{Fields: changed(container(c.from), container(c.to), false)}
		assert.Equal(t, c.less, givesLess(x), x.Fields)
		assert.Equal(t, c.more, asksForMore(x), x.Fields)
	}
}

// Times are compared with the end of an alert when nobody knows its start.
func TestAssess_AppliedAroundTheEnd(t *testing.T) {
	end := time.Date(2026, 5, 4, 3, 2, 0, 0, time.UTC)
	step := func(reason string, before time.Duration) clusterchanges.Change {
		return clusterchanges.Change{
			Position: clusterchanges.Position{At: end.Add(-before)}, ChangeID: "chg_1", Kind: appliedStep, Reason: reason,
			Object: agentlink.Key{Kind: "Deployment", Name: "web"},
			Fields: changed(map[string]autoscalingv1alpha1.AppliedValues{"app": sizes("1", "2", "512Mi")}, map[string]autoscalingv1alpha1.AppliedValues{"app": sizes("1", "1", "512Mi")}, false),
		}
	}
	e := &Evidence{}
	e.Sartor.Applied = []clusterchanges.Change{step(stepUndone, 2*time.Minute), step(stepActive, 10*time.Minute)}
	e.Changes.Items = []clusterchanges.Change{{Position: clusterchanges.Position{At: end.Add(-time.Minute)}, Kind: clusterchanges.KubernetesEvent, Reason: "Unhealthy"}}
	c := assess(&subject{started: end, aroundEnd: true}, e)
	assert.Equal(t, Possible, c.Confidence)
	assert.Equal(t, "chg_1", c.SartorChange)
	assert.Contains(t, c.Summary, "minutes before the end of the alert")

	e.Sartor.Applied, e.Sartor.Ended = e.Sartor.Applied[1:], map[string]time.Time{"chg_1": end.Add(-30 * time.Second)}
	c = assess(&subject{started: end, aroundEnd: true}, e)
	assert.Contains(t, c.Reasons, "The workload itself got other values within a minute of the end of the alert")
}

// chg_1 took memory from app 5 hours ago, and chg_2 replaced it 2 hours ago. chg_1 is the cause
// only while new pods can still have what it gave them.
func TestCause_ReplacedChange(t *testing.T) {
	image := func(w *world) {
		w.change(clusterchanges.Spec, 14*time.Minute, "", "", image)
		w.change(clusterchanges.Rollout, 14*time.Minute, "Started", "", "[]")
		w.change(clusterchanges.KubernetesEvent, 11*time.Minute, "BackOff", probeFails, "[]")
	}
	killed := func(w *world) {
		s := quiet()
		s.OOMKills, s.LastOOMKill = new(int32(1)), new(time.Now().Add(-11*time.Minute))
		w.signals(s)
	}
	second := func(memory string, phase autoscalingv1alpha1.AppliedPhase, reason string, since time.Duration) *autoscalingv1alpha1.AppliedWorkload {
		a := without(2*time.Hour, sizes("1", "", "256Mi"), sizes("2", "", memory))
		a.Change = "chg_2"
		if phase != "" {
			a.Phase, a.Reason, a.Since, a.Active = phase, reason, *agoTime(since), false
		}
		return a
	}
	for _, c := range []struct {
		name  string
		then  func(*world)
		next  *autoscalingv1alpha1.AppliedWorkload
		names string
	}{
		{"bad image, chg_2 gave 1Gi", image, second("1Gi", "", "", 0), ""},
		{"bad image, the workload got its own values an hour ago", image, second("256Mi", autoscalingv1alpha1.AppliedSuperseded, "TemplateChanged", 70*time.Minute), ""},
		{"bad image, a person undid chg_2 an hour ago", image, second("256Mi", autoscalingv1alpha1.AppliedUndone, "UndoneByPerson", 70*time.Minute), ""},
		{"killed, the workload got its own values an hour ago", killed, second("256Mi", autoscalingv1alpha1.AppliedSuperseded, "TemplateChanged", 70*time.Minute), ""},
		{"killed, a person undid chg_2 an hour ago", killed, second("256Mi", autoscalingv1alpha1.AppliedUndone, "UndoneByPerson", 70*time.Minute), ""},
		{"killed, chg_2 gave 1Gi", killed, second("1Gi", "", "", 0), ""},
		{"killed, chg_2 kept the memory", killed, second("256Mi", "", "", 0), "chg_1"},
		{"bad image, chg_2 kept the memory", image, second("256Mi", "", "", 0), "chg_1"},
	} {
		for _, phase := range []autoscalingv1alpha1.AppliedPhase{autoscalingv1alpha1.AppliedDone, autoscalingv1alpha1.AppliedSuperseded} {
			t.Run(c.name+", "+string(phase), func(t *testing.T) {
				w := newWorld(t)
				w.cluster()
				w.signals(quiet())
				of := func(memory string) []autoscalingv1alpha1.ContainerResourcesRecord {
					return []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
						Limits: &autoscalingv1alpha1.ResourceValues{Memory: new(resource.MustParse(memory))}}}}
				}
				r := autoscalingv1alpha1.ChangeRecord{State: "merged", MergedAt: agoTime(5 * time.Hour), RolledOutAt: agoTime(5 * time.Hour), Before: of("512Mi"), Written: of("256Mi"),
					Applied: &autoscalingv1alpha1.ChangeApplied{Phase: phase, Reason: engine.AppliedReplaced, Since: agoTime(5 * time.Hour), Over: true}}
				if phase == autoscalingv1alpha1.AppliedSuperseded {
					r.State, r.RolledOutAt = "closed", nil
				}
				w.remembers("chg_1", r)
				c.then(w)
				w.applied(c.next)
				e := w.investigated()
				assert.Equal(t, c.names, e.Cause.SartorChange, causeText(&e.Cause))
				if c.names == "" {
					assert.Equal(t, Likely, e.Cause.Confidence)
				}
			})
		}
	}
}
