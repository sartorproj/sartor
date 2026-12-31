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

package alertfix

import (
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/troubleshoot"
)

// TestJudge has a container that was killed 2 minutes ago, an alert from a minute ago, and
// something else that happened. Minutes count back from now.
func TestJudge(t *testing.T) {
	t.Parallel()
	const app = "spec.template.spec.containers[name=app]."
	type change struct {
		ago                  float64
		kind, object, fields string
		reason, revision     string
	}
	image := func(ago float64) change {
		return change{ago: ago, kind: "rollout", object: "Deployment", reason: "Started", revision: "2",
			fields: `[{"path": "` + app + `image", "before": "web:v1", "after": "web:v2"}]`}
	}
	spec := func(path, before, after string) change {
		return change{ago: 5, kind: "spec", object: "Deployment", fields: `[{"path": "` + path + `", "before": "` + before + `", "after": "` + after + `"}]`}
	}
	slow := func(minutes int, kills *int32) func(time.Time) *troubleshoot.Evidence {
		return func(time.Time) *troubleshoot.Evidence {
			e := evidence(troubleshoot.Cause{Kind: troubleshoot.CPUThrottling, Confidence: troubleshoot.Possible},
				troubleshoot.ContainerUsage{Container: "app", Throttled: new(60.0), OOMKills: kills})
			e.Usage.CollectedAt = new(time.Now().Add(time.Duration(minutes) * time.Minute))
			return e
		}
	}
	w := &world{T: t, db: databasetest.New(t)}
	fleettest.NewCluster(t, w.db, "east")
	w.exec("UPDATE agents SET capabilities = array_append(capabilities, 'recorder.changes/v1')")
	w.Fixer = New(Options{DB: w.db, Log: logr.Discard()})
	const recording = "INSERT INTO recorders (cluster_id, recording_since) SELECT cluster_id, now() - interval '1 day' FROM agents"
	gap := func(from, to, reason, kinds string) string {
		return "INSERT INTO recorder_gaps (cluster_id, from_at, to_at, reason, kinds) SELECT cluster_id, now() - interval '" + from + "', now() - interval '" + to + "', '" + reason + "', '" + kinds + "' FROM agents"
	}
	w.alert(alertID, time.Minute)

	for name, tt := range map[string]struct {
		changes []change
		// recorder replaces the recorder, and gap is one of it.
		recorder, gap string
		evidence      func(killed time.Time) *troubleshoot.Evidence
		reason, says  string
	}{
		"nothing else":                    {},
		"another image before":            {changes: []change{image(20)}, reason: "OtherChange", says: "rolled out with another image"},
		"another image since":             {changes: []change{image(0.5)}, reason: "ChangedSince"},
		"another image long before":       {changes: []change{image(125)}},
		"the first rollout":               {changes: []change{{ago: 20, kind: "rollout", object: "Deployment", reason: "Started", revision: "1", fields: `[{"path": "` + app + `image", "after": "web:v1"}]`}}},
		"a rollout without another image": {changes: []change{{ago: 20, kind: "rollout", object: "Deployment", reason: "Started", revision: "2", fields: `[{"path": "` + app + `resources.requests.cpu", "before": "1", "after": "2"}]`}}},
		"a setting":                       {changes: []change{spec(app+"env[name=HEAP].value", "1", "2")}, reason: "OtherChange", says: "got other settings"},
		"a lower limit":                   {changes: []change{spec(app+"resources.limits.memory", "1Gi", "512Mi")}, reason: "OtherChange", says: "limits memory of the container app were lowered"},
		"a higher limit":                  {changes: []change{spec(app+"resources.limits.memory", "256Mi", "512Mi")}},
		"a lower request":                 {changes: []change{spec(app+"resources.requests.memory", "1Gi", "512Mi")}},
		"another container":               {changes: []change{spec("spec.template.spec.containers[name=proxy].resources.limits.memory", "1Gi", "512Mi")}},
		"replicas":                        {changes: []change{spec("spec.replicas", "2", "5")}},
		"a restart":                       {changes: []change{spec("spec.template.metadata.annotations.restartedAt", "a", "b")}},
		"a ConfigMap":                     {changes: []change{{ago: 5, kind: "config", object: "ConfigMap", reason: "Changed", fields: "[]"}}, reason: "OtherChange", says: "ConfigMap web was changed"},
		"a ConfigMap since":               {changes: []change{{ago: 0.5, kind: "config", object: "ConfigMap", reason: "Changed", fields: "[]"}}},
		"an autoscaler":                   {changes: []change{{ago: 5, kind: "spec", object: "HorizontalPodAutoscaler", reason: "Changed", fields: `[{"path": "spec.maxReplicas", "before": "9", "after": "3"}]`}}, reason: "OtherChange"},
		"recording is off":                {recorder: "INSERT INTO recorders (cluster_id, recording_since) SELECT cluster_id, NULL FROM agents", gap: "INSERT INTO recorder_gaps (cluster_id, from_at, reason) SELECT cluster_id, now() - interval '3 hours', 'off' FROM agents", reason: "ChangesNotRecorded", says: "--record-changes"},
		"no recorder":                     {recorder: "SELECT 1", reason: "ChangesNotRecorded"},
		"a gap":                           {gap: gap("30 minutes", "20 minutes", "bufferFull", "{}"), reason: "ChangesNotRecorded"},
		"a gap for rollouts":              {gap: gap("30 minutes", "20 minutes", "forbidden", "{rollout}"), reason: "ChangesNotRecorded"},
		"a gap for others":                {gap: gap("30 minutes", "20 minutes", "forbidden", "{event,node}")},
		"a gap that ended before":         {gap: gap("5 hours", "3 hours", "bufferFull", "{}")},
		"a gap since the kill":            {gap: gap("1 minute", "30 seconds", "bufferFull", "{}")},
		"only possible": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Cause.Confidence = troubleshoot.Possible
			return e
		}, reason: "CauseUnclear"},
		"another cause": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Cause = troubleshoot.Cause{Kind: "rollout", Confidence: troubleshoot.Likely, Summary: "It was changed"}
			return e
		}, reason: "OtherCause", says: "It was changed"},
		"no cause": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Cause = troubleshoot.Cause{}
			return e
		}, reason: "CauseUnknown"},
		"no usage": {evidence: func(time.Time) *troubleshoot.Evidence {
			e := evidence(troubleshoot.Cause{})
			e.Usage.Status, e.Usage.Message = troubleshoot.Unavailable, "Prometheus is away"
			return e
		}, reason: "UsageUnknown", says: "Prometheus is away"},
		"slowed down":           {evidence: slow(20, new(int32(0)))},
		"kills aren't counted":  {evidence: slow(0, nil), reason: "TooEarly", says: "killed for its memory as well"},
		"kills are never known": {evidence: slow(20, nil)},
		"a shared ConfigMap": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Changes.Items = []clusterchanges.Change{{
				Position: clusterchanges.Position{At: killed.Add(-3 * time.Minute)}, Kind: clusterchanges.Config, Object: agentlink.Key{Kind: "ConfigMap", Name: "shared"}, Reason: "Changed",
			}}
			return e
		}, reason: "OtherChange", says: "ConfigMap shared"},
	} {
		w.T = t
		t.Run(name, func(t *testing.T) {
			w.T = t
			w.exec("DELETE FROM cluster_changes")
			w.exec("DELETE FROM recorders")
			w.exec("DELETE FROM recorder_gaps")
			if tt.recorder == "" {
				tt.recorder = recording
			}
			w.exec(tt.recorder)
			if tt.gap != "" {
				w.exec(tt.gap)
			}
			for _, c := range tt.changes {
				w.exec(`INSERT INTO cluster_changes (cluster_id, change_id, at, kind, object_group, object_kind, object_namespace, object_name, workload_group, workload_kind, workload_name, fields, reason, revision)
					SELECT cluster_id, gen_random_uuid(), now() - $1 * interval '1 minute', $2, '', $3, 'shop', 'web', 'apps', 'Deployment', 'web', $4::jsonb, $5, $6 FROM agents`,
					c.ago, c.kind, c.object, c.fields, c.reason, c.revision)
			}
			a, err := w.read(t.Context(), alertID)
			require.NoError(t, err)
			killed := time.Now().Add(-2 * time.Minute)
			e := outOfMemory(killed)
			if tt.evidence != nil {
				e = tt.evidence(killed)
			}
			s, err := w.judge(t.Context(), a, e)
			if tt.reason == "" {
				require.NoError(t, err)
				require.Len(t, s.containers, 1)
				assert.Equal(t, []engine.Short{{Container: "app", Memory: e.Cause.Kind == troubleshoot.OutOfMemory, CPU: e.Cause.Kind == troubleshoot.CPUThrottling}}, s.short())
				return
			}
			var why *engine.NoRaise
			require.True(t, errors.As(err, &why), "%v", err)
			assert.Equal(t, tt.reason, why.Reason, why.Message)
			assert.Contains(t, why.Message, tt.says)
		})
	}
}
