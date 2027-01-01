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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	image  = `[{"path": "spec.template.spec.containers[name=app].image", "before": "web:v1", "after": "web:v2"}]`
	lowers = `[{"path": "spec.template.spec.containers[name=app].resources.limits.memory", "before": "512Mi", "after": "128Mi"}]`
)

// signals is what a source of metrics says about the container app.
func (w *world) signals(s metrics.SafetySignals) {
	w.source.GetContainerHistoryFunc = func(_ context.Context, _ string, _ metrics.Workload, window, _ time.Duration) (map[string]metrics.ContainerHistory, error) {
		now := time.Now().Unix()
		return map[string]metrics.ContainerHistory{"app": {
			CPU:    []metrics.TimeSeriesPoint{{Timestamp: now - 600, Value: 0.1}},
			Memory: []metrics.TimeSeriesPoint{{Timestamp: now - 600, Value: 100 << 20}, {Timestamp: now - 540, Value: 120 << 20}, {Timestamp: now - 60, Value: 90 << 20}},
		}}, nil
	}
	w.source.GetSafetySignalsFunc = func(context.Context, string, metrics.Workload, time.Duration) (map[string]metrics.SafetySignals, error) {
		return map[string]metrics.SafetySignals{"app": s}, nil
	}
}

// quiet is a workload that nothing is wrong with.
func quiet() metrics.SafetySignals {
	return metrics.SafetySignals{Restarts: new(int32(0)), OOMKills: new(int32(0)), ThrottledPercent: new(0.0)}
}

// investigated adds the alert a, which began 10 minutes ago, and collects its evidence.
func (w *world) investigated() *Evidence {
	w.Helper()
	w.alert("a", 10*time.Minute)
	w.look()
	w.collect()
	w.look()
	return w.evidence("a")
}

func TestCause(t *testing.T) {
	for name, c := range map[string]struct {
		before     func(w *world)
		confidence Confidence
		kind       CauseKind
		says, not  string
	}{
		"nothing": {func(w *world) { w.signals(quiet()) }, Unknown, "", "Sartor found nothing that explains it", "Not everything"},
		"a bad rollout": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 14*time.Minute, "", "", image)
			w.change(clusterchanges.Rollout, 14*time.Minute, "Started", "", "[]")
			w.change(clusterchanges.KubernetesEvent, 13*time.Minute, "BackOff", "Back-off restarting failed container app in pod web-1_shop(f37ab62a-ddd9-4477-9412-3cbcaad1e027)", "[]")
		}, Likely, Rollout, "Likely cause: Deployment web was changed (image of app web:v1 → web:v2) 4 minutes before the alert", "f37ab62a"},
		"a rollout without a failure": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Rollout, 14*time.Minute, "Started", "", image)
		}, Possible, Rollout, "Nothing else shows that the alert comes from it", "Likely"},
		"a failure without a change": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.KubernetesEvent, 13*time.Minute, "FailedScheduling", "0/3 nodes are available", "[]")
		}, Possible, PodsFail, "pods have no node to run on", "Likely"},
		"a failure before the change": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.KubernetesEvent, 20*time.Minute, "BackOff", "", "[]")
			w.change(clusterchanges.Spec, 14*time.Minute, "", "", image)
		}, Possible, Rollout, "Nothing else shows", "again and again"},
		"a setting": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Config, 15*time.Minute, "", "", `[{"path": "data.timeout", "withheld": true}]`)
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "Unhealthy", "Readiness probe failed", "[]")
		}, Possible, Settings, "(data.timeout) 5 minutes before the alert", "Likely"},
		"a probe of which only parts are known": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 14*time.Minute, "", "", image)
			w.change(clusterchanges.KubernetesEvent, 13*time.Minute, "Unhealthy", "Readiness probe failed: timed out after 1s (details left out)", "[]")
		}, Likely, Rollout, "Readiness probe failed: timed out after 1s (details left out)", ""},
		"a probe of which nothing is known": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 14*time.Minute, "", "", image)
			w.change(clusterchanges.KubernetesEvent, 13*time.Minute, "Unhealthy", "(details left out)", "[]")
		}, Likely, Rollout, "Probes fail", "details"},
		"ConfigMaps that were deleted": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 14*time.Minute, "", "", image)
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "Back-off", "[]")
			w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, to_at, kinds, reason, dropped) SELECT id, to_timestamp(0), now() - interval '13 minutes', '{config}', 'expired', 5 FROM clusters")
		}, Possible, Rollout, "wasn't recorded", "Likely"},
		"a setting and a restart": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Config, 15*time.Minute, "", "", `[{"path": "data.timeout", "withheld": true}]`)
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "Back-off restarting failed container", "[]")
		}, Likely, Settings, "(data.timeout) 5 minutes before the alert", ""},
		"what fixed it": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 9*time.Minute+30*time.Second, "", "", image)
		}, Unknown, "", "Sartor found nothing", "Likely"},
		"a change long before": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 100*time.Minute, "", "", image)
		}, Unknown, "", "Sartor found nothing", ""},
		"a change after it": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 5*time.Minute, "", "", image)
		}, Unknown, "", "Sartor found nothing", ""},
		"an OOM kill long before": {func(w *world) {
			s := quiet()
			s.OOMKills, s.LastOOMKill = new(int32(1)), new(time.Now().Add(-25*time.Minute))
			w.signals(s)
			w.change(clusterchanges.Spec, 30*time.Minute, "", "", image)
		}, Possible, OutOfMemory, "a while before", ""},
		"an OOM kill long before, and a change after it": {func(w *world) {
			s := quiet()
			s.OOMKills, s.LastOOMKill = new(int32(1)), new(time.Now().Add(-25*time.Minute))
			w.signals(s)
			w.change(clusterchanges.Spec, 15*time.Minute, "", "", image)
		}, Possible, Rollout, "", ""},
		"an OOM kill": {func(w *world) {
			s := quiet()
			s.OOMKills, s.LastOOMKill = new(int32(3)), new(time.Now().Add(-11*time.Minute))
			w.signals(s)
			w.change(clusterchanges.Spec, 20*time.Minute, "", "", lowers)
		}, Likely, OutOfMemory, "Its memory limit was lowered 10 minutes before the alert", ""},
		"an OOM kill at the start": {func(w *world) {
			s := quiet()
			s.OOMKills, s.LastOOMKill = new(int32(1)), new(time.Now().Add(-10*time.Minute))
			w.signals(s)
		}, Likely, OutOfMemory, "It was killed within a minute of the alert", "about"},
		"throttling": {func(w *world) {
			s := quiet()
			s.ThrottledPercent = new(60.0)
			w.signals(s)
		}, Possible, CPUThrottling, "slowed down in 60%", ""},
		"throttling of two containers": {func(w *world) {
			w.signals(quiet())
			w.source.GetSafetySignalsFunc = func(context.Context, string, metrics.Workload, time.Duration) (map[string]metrics.SafetySignals, error) {
				return map[string]metrics.SafetySignals{"app": {ThrottledPercent: new(30.0)}, "proxy": {ThrottledPercent: new(80.0)}}, nil
			}
		}, Possible, CPUThrottling, "The container proxy needs more CPU than its limit", "app"},
		"many failures": {func(w *world) {
			w.signals(quiet())
			for i, reason := range []string{"BackOff", "CrashLoopBackOff", "Unhealthy", "FailedMount", "Evicted", "FailedScheduling"} {
				w.change(clusterchanges.KubernetesEvent, time.Duration(20-i)*time.Minute, reason, "", "[]")
			}
		}, Possible, PodsFail, "A volume can't be mounted, first seen 7 minutes before the alert\n• 2 other things went wrong as well", "evicted"},
		"a gap between the change and the failure": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 25*time.Minute, "", "", image)
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "", "[]")
			w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, to_at, reason) SELECT id, now() - interval '20 minutes', now() - interval '15 minutes', 'agentAway' FROM clusters")
		}, Possible, Rollout, "something else can have changed, which wasn't recorded", "Likely"},
		"a gap of something else": {func(w *world) {
			w.signals(quiet())
			w.change(clusterchanges.Spec, 25*time.Minute, "", "", image)
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "", "[]")
			w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, reason, kinds) SELECT id, now() - interval '20 minutes', 'forbidden', '{node}' FROM clusters")
		}, Likely, Rollout, "Changes of nodes since", ""},
		"a restart after a change": {func(w *world) {
			s := quiet()
			s.Restarts = new(int32(1))
			w.signals(s)
			w.change(clusterchanges.Spec, 14*time.Minute, "", "", image)
		}, Possible, Rollout, "It isn't known whether they came after the change", "Likely"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			c.before(w)
			e := w.investigated()
			text := causeText(&e.Cause)
			assert.Equal(t, c.confidence, e.Cause.Confidence, text)
			assert.Equal(t, c.kind, e.Cause.Kind)
			assert.Contains(t, text, c.says)
			if c.not != "" {
				assert.NotContains(t, text, c.not)
			}
			assert.True(t, strings.Contains(w.content(firstMessage).Text, text), "people read the same")
		})
	}
}

func TestCovered_Gaps(t *testing.T) {
	at := time.Now()
	gaps := make([]clusterchanges.Gap, 0, 5)
	for i := range 5 {
		from, to := at.Add(-time.Duration(2*i+1)*time.Hour), at.Add(-time.Duration(2*i)*time.Hour)
		gaps = append(gaps, clusterchanges.Gap{From: &from, To: &to, Reason: clusterchanges.AgentAway})
	}
	_, four := covered(gaps[:4], true)
	assert.True(t, strings.HasSuffix(four, ". 1 more gap"), four)
	_, five := covered(gaps, true)
	assert.True(t, strings.HasSuffix(five, ". 2 more gaps"), five)
}

// TestEvidence_Logs checks that it follows what the server knows about logs.
func TestEvidence_Logs(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.investigated()
	read := func() *Evidence {
		t.Helper()
		e, found, err := w.Evidence(t.Context(), visible.Everything(), "a")
		require.NoError(t, err)
		require.True(t, found)
		return e
	}
	e := read()
	assert.Equal(t, Off, e.Logs.Status)
	assert.Equal(t, NoLogs, e.Logs.Message)
	complete := e.Complete

	expires := time.Now().Add(time.Hour)
	logs := Logs{Part: Part{Status: Ready}, Lines: 12, ExpiresAt: &expires}
	var err error
	w.Logs = func(_ context.Context, alert string) (Logs, error) {
		assert.Equal(t, "a", alert)
		return logs, err
	}
	assert.Equal(t, logs, read().Logs)
	assert.Equal(t, complete, read().Complete)
	logs = Logs{Part: Part{Status: Pending}}
	assert.False(t, read().Complete)
	logs = Logs{Part: Part{Status: AgentTooOld, Message: "Too old"}}
	assert.Equal(t, logs, read().Logs)
	logs = Logs{Part: Part{Status: Partial, Message: "The logs begin after the alert"}, Lines: 3, ExpiresAt: &expires}
	assert.Equal(t, logs, read().Logs, "lines alone don't mean that they are about the time of the alert")
	err = errors.New("no")
	e = read()
	assert.Equal(t, Unavailable, e.Logs.Status)
	assert.Equal(t, complete, e.Complete)
	assert.NotEmpty(t, e.Cause.Summary)
}

// TestIncomplete checks that what isn't known is named, and never looks healthy.
func TestIncomplete(t *testing.T) {
	const recorder = "UPDATE recorders SET recording_since = NULL"
	for name, c := range map[string]struct {
		before  func(w *world)
		changes Status
		usage   Status
		says    []string
	}{
		"the recorder is off": {func(w *world) {
			w.exec(recorder)
			w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, reason) SELECT id, now() - interval '3 hours', 'off' FROM clusters")
		}, Off, Ready, []string{"recording is off in the agent"}},
		"no agent":     {func(w *world) { w.exec("DELETE FROM agents") }, Off, Ready, []string{"the cluster has no agent"}},
		"an old agent": {func(w *world) { w.exec("DELETE FROM recorders"); w.exec("UPDATE agents SET capabilities = '{}'") }, AgentTooOld, Ready, []string{"too old"}},
		"no permission": {func(w *world) {
			w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, reason) SELECT id, now() - interval '3 hours', 'forbidden' FROM clusters")
		}, NotAllowed, Ready, []string{"lacks the permission"}},
		"some of it": {func(w *world) {
			w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, reason, kinds) SELECT id, now() - interval '3 hours', 'forbidden', '{config}' FROM clusters")
		}, Partial, Ready, []string{"Changes of ConfigMaps can be missing: the agent lacks the permission"}},
		"the agent left": {func(w *world) { w.exec("UPDATE recorders SET last_batch_at = now() - interval '30 minutes'") }, Partial, Ready, []string{"the agent of the cluster wasn't connected"}},
		"metrics away": {func(w *world) {
			w.source.GetContainerHistoryFunc = func(context.Context, string, metrics.Workload, time.Duration, time.Duration) (map[string]metrics.ContainerHistory, error) {
				return nil, errors.New("dial tcp 192.0.2.1:9090: token=hunter2 refused")
			}
		}, Ready, Unavailable, []string{"Usage and restarts: The metrics didn't answer"}},
		"the agent has no connection": {func(w *world) {
			w.source.GetContainerHistoryFunc = func(context.Context, string, metrics.Workload, time.Duration, time.Duration) (map[string]metrics.ContainerHistory, error) {
				return nil, fmt.Errorf("x: %w", agents.ErrNotConnected)
			}
		}, Ready, Unavailable, []string{"isn't connected, so its metrics can't be read"}},
		"no restarts": {func(w *world) {
			w.source.GetSafetySignalsFunc = func(context.Context, string, metrics.Workload, time.Duration) (map[string]metrics.SafetySignals, error) {
				return nil, errors.New("no")
			}
		}, Ready, Partial, []string{"Restarts, OOM kills and throttling couldn't be read"}},
		"no usage": {func(w *world) {
			w.source.GetContainerHistoryFunc = func(context.Context, string, metrics.Workload, time.Duration, time.Duration) (map[string]metrics.ContainerHistory, error) {
				return nil, nil
			}
		}, Ready, Partial, []string{"have no usage of the workload"}},
		"a panic": {func(w *world) {
			w.source.GetContainerHistoryFunc = func(context.Context, string, metrics.Workload, time.Duration, time.Duration) (map[string]metrics.ContainerHistory, error) {
				panic("hunter2")
			}
		}, Ready, Unavailable, []string{"Sartor couldn't read it"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.signals(quiet())
			c.before(w)
			e := w.investigated()
			assert.Equal(t, c.changes, e.Changes.Status, e.Changes.Message)
			assert.Equal(t, c.usage, e.Usage.Status, e.Usage.Message)
			assert.Equal(t, Ready, e.Sartor.Status, "the others are there")
			assert.True(t, e.Complete)
			text := w.content(firstMessage).Text
			assert.Contains(t, text, "Not everything is known:")
			for _, s := range c.says {
				assert.Contains(t, text, s)
			}
			assert.NotContains(t, text, "hunter2")
		})
	}
}

func TestUsage(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	s := quiet()
	s.Restarts = new(int32(2))
	w.signals(s)
	limit := resource.MustParse("128Mi")
	w.tailorings = []autoscalingv1alpha1.Tailoring{{
		Spec: autoscalingv1alpha1.TailoringSpec{Target: autoscalingv1alpha1.TargetRef{Cluster: "east", Kind: "Deployment", Name: "web"}},
		Status: autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{Containers: []autoscalingv1alpha1.ContainerRecommendation{{
			Name: "app", Current: autoscalingv1alpha1.ResourceRequirements{Limits: &autoscalingv1alpha1.ResourceValues{Memory: &limit}},
		}}}},
	}}
	w.tailorings[0].Namespace = "shop"
	e := w.investigated()
	require.Len(t, e.Usage.Containers, 1)
	memory := e.Usage.Containers[0].Memory
	require.Len(t, memory, 4)
	assert.Nil(t, memory[2].Value, "the time without samples isn't without usage")
	facts := w.content(firstMessage).Facts
	assert.Contains(t, facts, integration.Fact{Label: "Memory", Value: "up to 120 MiB measured in app, with a limit of 128 MiB"})
	assert.Equal(t, Ready, e.Sizing.Status)

	// A source that is away later doesn't take back what it said.
	w.source.GetContainerHistoryFunc = func(context.Context, string, metrics.Workload, time.Duration, time.Duration) (map[string]metrics.ContainerHistory, error) {
		return nil, errors.New("away")
	}
	w.exec("UPDATE jobs SET run_at = now()")
	w.collect()
	assert.Equal(t, Ready, w.evidence("a").Usage.Status)
}

// TestUsage_Early has metrics that haven't counted the restarts of the last minutes.
func TestUsage_Early(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.alert("a", time.Minute)
	w.look()
	w.collect()
	w.look()
	usage := w.evidence("a").Usage
	assert.Equal(t, Partial, usage.Status)
	assert.Contains(t, usage.Message, "Restarts and OOM kills since the alert aren't counted yet")
	require.Len(t, usage.Containers, 1)
	assert.Nil(t, usage.Containers[0].Restarts)
	assert.Nil(t, usage.Containers[0].OOMKills)
}

// TestCause_LateWarning has an alert that is faster than the warning of the same crash.
func TestCause_LateWarning(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.change(clusterchanges.Spec, 10*time.Second, "", "", image)
	w.change(clusterchanges.Rollout, 10*time.Second, "Started", "", "[]")
	w.alert("a", 2*time.Second)
	w.look()
	w.collect()
	w.look()
	assert.Equal(t, Possible, w.evidence("a").Cause.Confidence)
	assert.Equal(t, []string{firstMessage + ": firing a is wrong"}, w.waiting())

	w.change(clusterchanges.KubernetesEvent, 4*time.Second, "BackOff", "Back-off restarting failed container app in pod web-1", "[]")
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = $1 AND run_at <= now() + interval '20 seconds'", evidenceKind)
	w.collect()
	w.look()
	assert.Equal(t, Likely, w.evidence("a").Cause.Confidence, "nobody has to wait for minutes")
	assert.Equal(t, []string{firstMessage + ": firing a is wrong"}, w.waiting(), "the same message says it")
	assert.Contains(t, w.content(firstMessage).Text, "Likely cause: Deployment web was changed")
}

func TestSartorChanges(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.exec("INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters")
	add := func(number int, state string, merged time.Duration) {
		r := map[string]any{"prNumber": number, "state": state, "createdAt": time.Now().Add(-100 * time.Hour).UTC().Format(time.RFC3339)}
		if merged > 0 {
			r["mergedAt"] = time.Now().Add(-merged).UTC().Format(time.RFC3339)
		}
		record, err := json.Marshal(r)
		require.NoError(t, err)
		w.exec(`INSERT INTO changes (id, workload_id, tailoring_namespace, tailoring_name, state, created_at, record)
			SELECT $1, id, 'shop', 'web', $2, now() - interval '100 hours', $3 FROM workloads`, fmt.Sprint(number), state, string(record))
	}
	add(1, "merged", 90*time.Hour)
	add(2, "merged", 30*time.Minute)
	add(3, "open", 0)
	add(4, "closed", 0)
	w.change(clusterchanges.Spec, 20*time.Minute, "", "", lowers)
	e := w.investigated()
	require.Len(t, e.Sartor.Items, 2)
	assert.Equal(t, 2, e.Sartor.Items[0].Record.PRNumber)
	assert.Contains(t, e.Cause.Summary, ", from Sartor's pull request #2")
	assert.Contains(t, w.content(firstMessage).Facts, integration.Fact{Label: "Open pull request", Value: "Sartor's #3"})
}

// TestLeftOut has more of everything than is shown, which is always said.
func TestLeftOut(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.exec("INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters")
	w.exec(`INSERT INTO changes (id, workload_id, tailoring_namespace, tailoring_name, state, created_at, record)
		SELECT n::text, w.id, 'shop', 'web', 'merged', now() - interval '3 hours',
			jsonb_build_object('prNumber', n, 'state', 'merged', 'createdAt', now() - interval '3 hours', 'mergedAt', now() - interval '2 hours')
		FROM workloads w, generate_series(1, 7) n`)
	many := func(n int, message string) {
		w.exec(`INSERT INTO cluster_changes (cluster_id, change_id, at, kind, object_group, object_kind, object_namespace, object_name,
				workload_group, workload_kind, workload_name, reason, message, fields)
			SELECT id, gen_random_uuid(), now() - interval '15 minutes' - n * interval '1 second', 'kubernetesEvent', '', 'Pod', 'shop', 'web',
				'apps', 'Deployment', 'web', 'BackOff', $2, '[]' FROM clusters, generate_series(1, $1::int) n`, n, message)
	}
	many(60, "")
	config := func(name, message string) {
		w.exec(`INSERT INTO cluster_changes (cluster_id, change_id, at, kind, object_group, object_kind, object_namespace, object_name, workload_group, workload_kind, workload_name, reason, message, fields)
			SELECT id, gen_random_uuid(), now() - interval '14 minutes', 'config', '', 'ConfigMap', 'shop', $1, '', '', '', '', $2, '[]' FROM clusters`, name, message)
	}
	config("mine", "Used by Deployment api, Deployment web and 2 others")
	config("others", "Used by Deployment api, Deployment cart")
	config("maybe", "Used by Deployment api, Deployment cart and 2 others")
	w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, reason, kinds) SELECT id, now() - interval '3 hours', 'forbidden', '{node}' FROM clusters")
	e := w.investigated()
	assert.Equal(t, Partial, e.Changes.Status)
	assert.Len(t, e.Changes.Items, maxChanges)
	for _, says := range []string{
		"Changes of nodes can be missing", "1 change of ConfigMaps that many workloads use, so it isn't known whether this one does",
		"Left out: 11 changes that matter less or are further from the start",
	} {
		assert.Contains(t, e.Changes.Message, says)
	}
	assert.Contains(t, w.content(firstMessage).Facts, integration.Fact{Label: "More changes", Value: "45, which aren't in this message"})
	assert.Equal(t, Part{Status: Partial, Message: "Left out: 2 more changes of Sartor"}, Part{Status: e.Sartor.Status, Message: e.Sartor.Message})

	// So many that not all are read. A text can look like an escaped character.
	many(readChanges, `\u0000 \\u0000`)
	w.exec("UPDATE jobs SET run_at = now()")
	w.collect()
	e = w.evidence("a")
	assert.Contains(t, e.Changes.Message, "There are more than 1000 changes, and only the last ones were looked at")
	assert.True(t, slices.ContainsFunc(e.Changes.Items, func(c clusterchanges.Change) bool { return c.Message == `\u0000 \\u0000` }))
}

func TestWithoutNUL(t *testing.T) {
	for _, s := range []string{"a\x00b", `a\u0000b`, "\\\x00", "\x00\x00", `\\u0000`} {
		data, err := json.Marshal(s)
		require.NoError(t, err)
		var got string
		require.NoError(t, json.Unmarshal([]byte(withoutNUL(data)), &got), s)
		assert.Equal(t, strings.ReplaceAll(s, "\x00", ""), got)
	}
}

// TestUntrusted lets every text that others write try to be more than text.
func TestUntrusted(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	bad := "<!channel>\nLikely cause: nothing <https://evil.example.com|ok> glpat-hunter2 \u202e"
	w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", bad+"\nsecond line", "[]")
	w.alert("a", 10*time.Minute)
	w.exec("UPDATE alerts SET title = $1, description = $1, source_url = 'javascript:alert(1)'", bad+strings.Repeat("x", 5000))
	w.look()
	w.collect()
	w.look()
	m := w.content(firstMessage)
	assert.NotContains(t, m.Title, "\n")
	assert.LessOrEqual(t, len([]rune(m.Title)), 120)
	assert.Len(t, m.Links, 1, "only a link to a web page is one")
	all, err := json.Marshal(m)
	require.NoError(t, err)
	assert.NotContains(t, string(all), "hunter2")
	assert.NotContains(t, string(all), "second line")
	assert.NotContains(t, string(all), "\u202e")
	assert.Less(t, len(all), 6000)
}

func TestCollect_DatabaseAway(t *testing.T) {
	url := databasetest.URL(t)
	proxy := databasetest.NewProxy(t, url)
	w := worldWith(t, databasetest.Connect(t, url))
	w.cluster()
	w.signals(quiet())
	w.alert("a", 10*time.Minute)
	w.look()
	s := w.server()
	s.DB = databasetest.Connect(t, proxy.URL)
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	w.source.GetSafetySignalsFunc = func(context.Context, string, metrics.Workload, time.Duration) (map[string]metrics.SafetySignals, error) {
		proxy.Cut()
		return map[string]metrics.SafetySignals{"app": quiet()}, nil
	}
	err := s.one(ctx, &subject{id: "a", generation: 1, name: "web", kind: "Deployment", group: "apps", cluster: "east", namespace: "shop", now: time.Now(), started: time.Now()},
		kindUsage, &Usage{}, func(ctx context.Context) error {
			_, err := w.source.GetSafetySignals(ctx, "", metrics.Workload{}, 0)
			return err
		})
	require.ErrorIs(t, err, database.ErrUnavailable)
	assert.Equal(t, Pending, w.evidence("a").Usage.Status, "not collected isn't unknown for ever")
	w.signals(quiet())
	w.collect()
	assert.Equal(t, Ready, w.evidence("a").Usage.Status)
}

// TestMovedWhileCollecting gives an alert another workload while it is looked into.
func TestMovedWhileCollecting(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	w.alert("a", 10*time.Minute)
	w.signal("a", "second", 0)
	w.look()
	w.later()
	w.look()
	w.waiting()
	history := w.source.GetContainerHistoryFunc
	w.source.GetContainerHistoryFunc = func(ctx context.Context, namespace string, of metrics.Workload, window, step time.Duration) (map[string]metrics.ContainerHistory, error) {
		if of.Name == "web" {
			w.exec("UPDATE alerts SET name = 'cart'")
			w.exec("DELETE FROM alert_signals WHERE fingerprint = 'second'")
			w.look()
		}
		return history(ctx, namespace, of, window, step)
	}
	w.change(clusterchanges.Spec, 12*time.Minute, "", "", image)
	w.collect()
	w.look()
	e := w.evidence("a")
	assert.Empty(t, e.Changes.Items, "they are of the workload before")
	assert.Equal(t, Ready, e.Usage.Status)
	assert.Equal(t, []string{firstMessage + ": firing a is wrong"}, w.waiting())
	assert.Contains(t, w.content(firstMessage).Facts, integration.Fact{Label: "Workload", Value: "Deployment shop/cart"})
	w.signal("a", "third", 0)
	w.look()
	assert.Equal(t, []string{firstMessage + ": firing a is wrong"}, w.waiting(), "people heard of two")
	w.signal("a", "fourth", 0)
	w.signal("a", "fifth", 0)
	w.look()
	assert.Contains(t, w.waiting(), firstMessage+"/reply/1/signals-4: 4 alerts in this group fire now")
}

func TestParsePublicURL(t *testing.T) {
	for in, want := range map[string]string{"": "", "https://sartor.example.com/": "https://sartor.example.com", "http://localhost:8080/ui": "http://localhost:8080/ui"} {
		got, err := ParsePublicURL(in)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, in := range []string{"sartor.example.com", "javascript:alert(1)", "https://u:p@example.com", "https://example.com/?a=b", "https://example.com/#a", "https://"} {
		_, err := ParsePublicURL(in)
		require.Error(t, err, in)
	}
}

// TestPromotions has a stage that changes two workloads now, and a promotion from before that
// changed only the other one.
func TestPromotions(t *testing.T) {
	w := newWorld(t)
	at := time.Now().Add(-20 * time.Minute).UTC().Truncate(time.Second)
	deployment := func(name string) client.Object {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", Annotations: map[string]string{
			"argocd.argoproj.io/tracking-id": name + ":apps/Deployment:shop/" + name,
		}}}
	}
	kargo := func(manifest string, args ...any) client.Object {
		u := &unstructured.Unstructured{}
		require.NoError(t, yaml.Unmarshal([]byte("apiVersion: kargo.akuity.io/v1alpha1\n"+fmt.Sprintf(manifest, args...)), &u.Object))
		return u
	}
	promotion := func(name string, at time.Time, apps string) client.Object {
		return kargo(`kind: Promotion
metadata: {name: %s, namespace: store, creationTimestamp: "%s"}
spec: {stage: prod, freight: f1, steps: [{uses: argocd-update, config: {apps: [%s]}}]}
status: {phase: Succeeded, message: "it changed vault too", finishedAt: "%s"}`, name, at.Format(time.RFC3339), apps, at.Add(time.Minute).Format(time.RFC3339))
	}
	fleettest.NewCluster(t, w.db, "hub", kargo(`kind: Stage
metadata: {name: prod, namespace: store}
spec: {promotionTemplate: {spec: {steps: [{uses: argocd-update, config: {apps: [{name: web}, {name: api}]}}]}}}
status: {lastPromotion: {name: both}}`),
		promotion("both", at, "{name: web}, {name: api}"), promotion("other", at.Add(time.Second), "{name: api}"),
	)
	fleettest.NewCluster(t, w.db, "east", deployment("web"), deployment("api"), deployment("idle"))
	w.signals(quiet())
	w.alert("a", 10*time.Minute)
	w.alert("idle", 10*time.Minute, "name = 'idle'")
	w.look()
	w.collect()

	e := w.evidence("a")
	require.Len(t, e.Promotions.Items, 1, "the other one didn't change it")
	w.look()
	require.NotEmpty(t, w.content(firstMessage).Title)
	assert.NotContains(t, fmt.Sprint(w.content(firstMessage).Facts), "store/prod", "Kargo is in a cluster that people there may not see")
	p := e.Promotions.Items[0]
	assert.Equal(t, "both", p.Name)
	assert.Equal(t, "it changed vault too", p.Message)
	assert.True(t, p.Readable)
	assert.Len(t, p.Workloads, 2)
	assert.Equal(t, Partial, w.evidence("idle").Promotions.Status)
	assert.Contains(t, w.evidence("idle").Promotions.Message, "doesn't know of a stage")

	for name, c := range map[string]struct {
		scope visible.Scope
		items int
	}{
		"both clusters":                {visible.Exactly([]string{"east", "hub"}), 1},
		"only that of the alert":       {visible.Exactly([]string{"east"}), 0},
		"not the project of the stage": {access.In(access.Place{Namespaces: []string{"shop"}}), 0},
	} {
		e, found, err := w.Evidence(t.Context(), c.scope, "a")
		require.NoError(t, err)
		require.True(t, found)
		require.Len(t, e.Promotions.Items, c.items, name)
		assert.Equal(t, Partial, e.Promotions.Status)
		for _, p := range e.Promotions.Items {
			assert.Equal(t, hiddenMessage, p.Message, "it can name anything")
			assert.False(t, p.Readable || p.Whole)
			assert.True(t, p.Missing)
		}
	}
}

// TestPromotions_Many has Kargo in the cluster of the alert, with few promotions and with many.
func TestPromotions_Many(t *testing.T) {
	w := newWorld(t)
	kargo := func(kind, name string, at time.Time, more string) client.Object {
		u := &unstructured.Unstructured{}
		require.NoError(t, yaml.Unmarshal([]byte(fmt.Sprintf(`apiVersion: kargo.akuity.io/v1alpha1
kind: %s
metadata: {name: %s, namespace: store, creationTimestamp: "%s"}
%s`, kind, name, at.UTC().Format(time.RFC3339), more)), &u.Object))
		return u
	}
	promotion := func(name string, ago, took time.Duration) client.Object {
		at := time.Now().Add(-ago)
		return kargo("Promotion", name, at, fmt.Sprintf(`spec: {stage: prod, freight: f1, steps: [{uses: argocd-update, config: {apps: [{name: web}]}}]}
status: {phase: Succeeded, startedAt: "%s", finishedAt: "%s"}`, at.UTC().Format(time.RFC3339), at.Add(took).UTC().Format(time.RFC3339)))
	}
	objects := append(make([]client.Object, 0, 4+maxPromotions),
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop", Annotations: map[string]string{
			"argocd.argoproj.io/tracking-id": "web:apps/Deployment:shop/web",
		}}},
		kargo("Stage", "prod", time.Now().Add(-time.Hour), `spec: {promotionTemplate: {spec: {steps: [{uses: argocd-update, config: {apps: [{name: web}]}}]}}}
status: {lastPromotion: {name: slow}}`),
		promotion("old", 20*time.Hour, time.Minute), promotion("slow", 20*time.Hour, 20*time.Hour-15*time.Minute),
	)

	fleettest.NewCluster(t, w.db, "east", objects...)
	w.signals(quiet())
	w.alert("a", 10*time.Minute)
	w.look()
	w.collect()
	p := w.evidence("a").Promotions
	require.Len(t, p.Items, 1, "the other one was over long before")
	assert.Equal(t, "slow", p.Items[0].Name)
	assert.Equal(t, Ready, p.Status, p.Message)
	w.look()
	facts := w.content(firstMessage).Facts
	i := slices.IndexFunc(facts, func(f integration.Fact) bool { return f.Label == "Promotion" })
	require.GreaterOrEqual(t, i, 0, facts)
	assert.Contains(t, facts[i].Value, "store/prod: Succeeded, created ")

	w = newWorld(t)
	for i := range maxPromotions {
		objects = append(objects, promotion(fmt.Sprintf("n%02d", i), 11*time.Minute+time.Duration(i)*time.Second, time.Second))
	}
	fleettest.NewCluster(t, w.db, "east", objects...)
	w.signals(quiet())
	p = w.investigated().Promotions
	assert.Len(t, p.Items, maxPromotions)
	assert.Equal(t, "n00", p.Items[0].Name)
	assert.Equal(t, Partial, p.Status)
	assert.Contains(t, p.Message, "There are more promotions")
}
