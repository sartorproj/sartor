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
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/pricing"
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
		// usedBy is set for a ConfigMap of several workloads.
		usedBy string
	}
	shared := func(ago float64, usedBy string) []change {
		return []change{{ago: ago, kind: "config", object: "ConfigMap", reason: "Changed", fields: "[]", usedBy: usedBy}}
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
		"nothing else":                     {},
		"another image before":             {changes: []change{image(20)}, reason: "OtherChange", says: "rolled out with another image"},
		"another image since":              {changes: []change{image(0.5)}, reason: "ChangedSince"},
		"another image long before":        {changes: []change{image(125)}},
		"the first rollout":                {changes: []change{{ago: 20, kind: "rollout", object: "Deployment", reason: "Started", revision: "1", fields: `[{"path": "` + app + `image", "after": "web:v1"}]`}}},
		"a rollout without another image":  {changes: []change{{ago: 20, kind: "rollout", object: "Deployment", reason: "Started", revision: "2", fields: `[{"path": "` + app + `resources.requests.cpu", "before": "1", "after": "2"}]`}}},
		"a setting":                        {changes: []change{spec(app+"env[name=HEAP].value", "1", "2")}, reason: "OtherChange", says: "got other settings"},
		"a lower limit":                    {changes: []change{spec(app+"resources.limits.memory", "1Gi", "512Mi")}, reason: "OtherChange", says: "limits memory of the container app were lowered"},
		"a higher limit":                   {changes: []change{spec(app+"resources.limits.memory", "256Mi", "512Mi")}},
		"a lower request":                  {changes: []change{spec(app+"resources.requests.memory", "1Gi", "512Mi")}},
		"another container":                {changes: []change{spec("spec.template.spec.containers[name=proxy].resources.limits.memory", "1Gi", "512Mi")}},
		"replicas":                         {changes: []change{spec("spec.replicas", "2", "5")}},
		"a restart":                        {changes: []change{spec("spec.template.metadata.annotations.restartedAt", "a", "b")}},
		"a ConfigMap":                      {changes: []change{{ago: 5, kind: "config", object: "ConfigMap", reason: "Changed", fields: "[]"}}, reason: "OtherChange", says: "ConfigMap web was changed"},
		"a ConfigMap since":                {changes: []change{{ago: 0.5, kind: "config", object: "ConfigMap", reason: "Changed", fields: "[]"}}},
		"an autoscaler":                    {changes: []change{{ago: 5, kind: "spec", object: "HorizontalPodAutoscaler", reason: "Changed", fields: `[{"path": "spec.maxReplicas", "before": "9", "after": "3"}]`}}, reason: "OtherChange"},
		"recording is off":                 {recorder: "INSERT INTO recorders (cluster_id, recording_since) SELECT cluster_id, NULL FROM agents", gap: "INSERT INTO recorder_gaps (cluster_id, from_at, reason) SELECT cluster_id, now() - interval '3 hours', 'off' FROM agents", reason: "ChangesNotRecorded", says: "--record-changes"},
		"no recorder":                      {recorder: "SELECT 1", reason: "ChangesNotRecorded"},
		"a gap":                            {gap: gap("30 minutes", "20 minutes", "bufferFull", "{}"), reason: "ChangesNotRecorded"},
		"a gap for rollouts":               {gap: gap("30 minutes", "20 minutes", "forbidden", "{rollout}"), reason: "ChangesNotRecorded"},
		"a gap for ConfigMaps":             {gap: gap("30 minutes", "20 minutes", "forbidden", "{config}"), reason: "ChangesNotRecorded"},
		"ConfigMaps aren't recorded":       {gap: "INSERT INTO recorder_gaps (cluster_id, from_at, reason, kinds) SELECT cluster_id, now() - interval '3 hours', 'off', '{config}' FROM agents", reason: "ChangesNotRecorded", says: "--record-config"},
		"another image that never came up": {changes: []change{image(20), {ago: 10, kind: "rollout", object: "Deployment", reason: "ProgressDeadlineExceeded", revision: "2", fields: "[]"}}, reason: "OtherChange", says: "rolled out with another image"},
		"a rollout that may have failed": {changes: []change{image(4)}, evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Cause = troubleshoot.Cause{Kind: troubleshoot.Rollout, Confidence: troubleshoot.Possible, Summary: "It was rolled out"}
			return e
		}, reason: "OtherCause", says: "It was rolled out"},
		"a rollout and too little CPU": {changes: []change{image(20)}, evidence: slow(20, new(int32(0))), reason: "OtherChange"},
		"a gap for others":             {gap: gap("30 minutes", "20 minutes", "forbidden", "{event,node}")},
		"a gap that ended before":      {gap: gap("5 hours", "3 hours", "bufferFull", "{}")},
		"a gap since the kill":         {gap: gap("1 minute", "30 seconds", "bufferFull", "{}")},
		"only possible": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Cause.Confidence = troubleshoot.Possible
			return e
		}, reason: "CauseUnclear"},
		"only possible so far": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Cause.Confidence, e.Usage.CollectedAt = troubleshoot.Possible, new(time.Now())
			return e
		}, reason: "TooEarly", says: "at the start of the alert"},
		"other replicas so far": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Cause = troubleshoot.Cause{Kind: troubleshoot.Settings, Confidence: troubleshoot.Possible, Summary: "The replicas were changed"}
			e.Usage.CollectedAt = new(time.Now())
			return e
		}, reason: "TooEarly", says: "looks again in a few minutes"},
		"no cause so far": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Cause, e.Usage.CollectedAt = troubleshoot.Cause{}, new(time.Now())
			return e
		}, reason: "TooEarly"},
		"certainly another cause": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Cause = troubleshoot.Cause{Kind: troubleshoot.Rollout, Confidence: troubleshoot.Likely, Summary: "It was rolled out"}
			e.Usage.CollectedAt = new(time.Now())
			return e
		}, reason: "OtherCause", says: "It was rolled out"},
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
		"slowed down":             {evidence: slow(20, new(int32(0)))},
		"kills aren't counted":    {evidence: slow(0, nil), reason: "TooEarly", says: "killed for its memory as well"},
		"kills are never known":   {evidence: slow(20, nil)},
		"an unknown image before": {changes: []change{{ago: 20, kind: "rollout", object: "Deployment", reason: "Started", revision: "2", fields: `[{"path": "` + app + `image", "after": "web:v2"}]`}}, reason: "OtherChange", says: "maybe with another image"},
		"a first limit":           {changes: []change{{ago: 5, kind: "spec", object: "Deployment", fields: `[{"path": "` + app + `resources.limits.memory", "after": "512Mi"}]`}}, reason: "OtherChange", says: "were lowered"},
		"it was created":          {changes: []change{{ago: 5, kind: "spec", object: "Deployment", reason: "Created", fields: "[]"}}},
		"a lower limit from Sartor": {changes: []change{spec(app+"resources.limits.memory", "1Gi", "512Mi")}, evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			live := metav1.NewTime(time.Now().Add(-6 * time.Minute))
			e.Sartor.Items = []history.Change{{}, {Record: autoscalingv1alpha1.ChangeRecord{MergedAt: new(metav1.NewTime(live.Add(-2 * time.Hour))), RolledOutAt: &live}}}
			return e
		}},
		"a lower limit while Sartor changed the pods": {changes: []change{spec(app+"resources.limits.memory", "1Gi", "512Mi")}, evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			live := metav1.NewTime(time.Now().Add(-6 * time.Minute))
			e.Sartor.Items = []history.Change{{Record: autoscalingv1alpha1.ChangeRecord{MergedAt: &live, RolledOutAt: &live, Applied: &autoscalingv1alpha1.ChangeApplied{}}}}
			return e
		}, reason: "OtherChange", says: "were lowered"},
		"an old kill": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			return outOfMemory(killed.Add(-20 * time.Minute))
		}, reason: "CauseUnclear"},
		"an old kill, and maybe another one": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed.Add(-20 * time.Minute))
			e.Usage.Containers[0].OOMKills, e.Usage.CollectedAt = new(int32(1)), new(time.Now())
			return e
		}, reason: "TooEarly", says: "at the start of the alert"},
		"an old kill, and maybe one of another container": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := slow(0, new(int32(2)))(killed)
			e.Usage.Containers[0].LastOOMKill = new(killed.Add(-time.Hour))
			return e
		}, reason: "TooEarly", says: "killed for its memory as well"},
		"an old kill, and surely no other one": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed.Add(-20 * time.Minute))
			e.Usage.Containers[0].OOMKills, e.Usage.CollectedAt = new(int32(1)), new(time.Now().Add(6*time.Minute))
			return e
		}, reason: "CauseUnclear"},
		// Metrics that only know the interval have a time of up to 5 minutes later.
		"a kill 4 minutes after the start": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			return outOfMemory(killed.Add(5 * time.Minute))
		}},
		"only the analysis knows the kill": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Usage.Containers = nil
			e.Sizing.Containers = []troubleshoot.ContainerSizing{{Container: "app", Signals: &autoscalingv1alpha1.ContainerSignals{LastOOMKill: new(metav1.NewTime(killed))}}}
			return e
		}},
		"a kill that was seen before the last one": {evidence: func(killed time.Time) *troubleshoot.Evidence {
			e := outOfMemory(killed)
			e.Usage.Containers[0].LastOOMKill, e.Usage.Containers[0].KilledBefore = new(killed.Add(3*time.Hour)), &killed
			return e
		}},
		"a shared ConfigMap":           {changes: shared(5, "Used by Deployment api, Deployment web"), reason: "OtherChange", says: "ConfigMap web was changed, 3 minutes before. That can be why"},
		"a shared ConfigMap since":     {changes: shared(0.5, "Used by Deployment api, Deployment web")},
		"a shared ConfigMap of many":   {changes: shared(5, "Used by Deployment api, Deployment app and 9 others"), reason: "OtherChange", says: "doesn't know whether this one does"},
		"a shared ConfigMap of others": {changes: shared(5, "Used by Deployment api, Deployment web-2")},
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
				if c.usedBy != "" {
					w.exec("UPDATE cluster_changes SET workload_group = '', workload_kind = '', workload_name = '', message = $1", c.usedBy)
				}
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

// TestShortOf_Patched has a limit that the agent has raised twice. Git still has the first one.
func TestShortOf_Patched(t *testing.T) {
	killed := time.Now().Add(-2 * time.Minute)
	patch := func(ago time.Duration, before string) clusterchanges.Change {
		return clusterchanges.Change{Kind: clusterchanges.OOMPatch, Position: clusterchanges.Position{At: killed.Add(-ago)}, Fields: []clusterchanges.Field{
			{Path: "spec.replicas"}, {Path: "spec.template.spec.containers[name=app].resources.limits.memory", Before: &before},
		}}
	}
	s := shortOf(&alert{started: time.Now().Add(-time.Minute)}, outOfMemory(killed), []clusterchanges.Change{patch(0, "615Mi"), patch(5*time.Minute, "512Mi")})
	require.NotNil(t, s)
	require.Len(t, s.short(), 1)
	assert.Equal(t, "512Mi", s.short()[0].Patched.String())

	// Git can have what an earlier patch wrote.
	s = shortOf(&alert{started: time.Now().Add(-time.Minute)}, outOfMemory(killed), []clusterchanges.Change{patch(90*time.Minute, "128Mi")})
	require.Len(t, s.short(), 1)
	assert.Nil(t, s.short()[0].Patched)
	s = shortOf(&alert{started: time.Now().Add(-time.Minute)}, outOfMemory(killed), []clusterchanges.Change{patch(0, "512Mi"), patch(90*time.Minute, "128Mi")})
	assert.Equal(t, "512Mi", s.short()[0].Patched.String())
}

func TestGapText(t *testing.T) {
	ended := new(time.Now())
	for _, tt := range []struct {
		reason    clusterchanges.Reason
		to        *time.Time
		text, how string
	}{
		{clusterchanges.Off, nil, "doesn't record changes", "--record-changes"},
		{clusterchanges.Off, ended, "didn't record changes then", "later alerts can have a fix"},
		{clusterchanges.NoAgent, nil, "no agent", "install the agent"},
		{clusterchanges.AgentTooOld, nil, "too old", "update the agent"},
		{clusterchanges.AgentAway, nil, "wasn't connected", "once it is connected"},
		{clusterchanges.BufferFull, ended, "couldn't keep all changes", "later alerts can have a fix"},
		{"forbidden", nil, "may not read them", "recorder_role.yaml"},
		{"another", ended, "weren't recorded", "later alerts can have a fix"},
	} {
		g := clusterchanges.Gap{Reason: tt.reason, To: tt.to}
		assert.Contains(t, gapText(g), tt.text)
		assert.Contains(t, howToRecord(g), tt.how, tt.reason)
	}
	config := clusterchanges.Gap{Reason: clusterchanges.Off, Kinds: []clusterchanges.Kind{clusterchanges.Config}}
	assert.Contains(t, gapText(config), "doesn't record changes of ConfigMaps")
	assert.Contains(t, howToRecord(config), "--record-config")
	config.To = ended
	assert.Contains(t, gapText(config), "didn't record changes of ConfigMaps")
	assert.Contains(t, howToRecord(config), "later alerts can have a fix")
}

func values(cpu, memory string) *autoscalingv1alpha1.ResourceValues {
	v := &autoscalingv1alpha1.ResourceValues{}
	if cpu != "" {
		v.CPU = new(resource.MustParse(cpu))
	}
	if memory != "" {
		v.Memory = new(resource.MustParse(memory))
	}
	return v
}

func limits(cpu, memory string) []autoscalingv1alpha1.ContainerResourcesRecord {
	return []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Limits: values(cpu, memory)}}}
}

func analysisOf(cpu, memory string) *autoscalingv1alpha1.AnalysisResult {
	return &autoscalingv1alpha1.AnalysisResult{Containers: []autoscalingv1alpha1.ContainerRecommendation{{
		Name: "app", Recommended: autoscalingv1alpha1.ResourceRequirements{Limits: values(cpu, memory)},
	}}}
}

func TestExplain(t *testing.T) {
	at := func(v string) map[string]*resource.Quantity {
		return map[string]*resource.Quantity{"app": new(resource.MustParse(v))}
	}
	killed := ran{container: "app", killed: time.Now()}
	patched := killed
	patched.patched = new(resource.MustParse("512Mi"))
	slow := ran{container: "app", throttled: 60}
	request := []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: values("", "615Mi")}}}
	for name, tt := range map[string]struct {
		ran   ran
		basis engine.Basis
		after []autoscalingv1alpha1.ContainerResourcesRecord
		says  []string
	}{
		"memory limit":    {killed, engine.Basis{Analysis: analysisOf("", "615Mi"), KilledAt: at("512Mi")}, limits("", "615Mi"), []string{"memory limit of 615Mi, which is 20% more"}},
		"memory request":  {killed, engine.Basis{Analysis: analysisOf("", ""), KilledAt: at("512Mi")}, request, []string{"memory request of 615Mi"}},
		"raised already":  {patched, engine.Basis{Analysis: analysisOf("", "615Mi"), KilledAt: at("512Mi")}, limits("", "615Mi"), []string{"makes Git agree with that"}},
		"nothing of it":   {killed, engine.Basis{Analysis: analysisOf("", "")}, limits("1", ""), []string{"needed more memory than it was allowed"}},
		"cpu":             {slow, engine.Basis{Analysis: analysisOf("750m", ""), ThrottledAt: at("500m")}, limits("750m", ""), []string{"60% of the time", "750m, which is 50% more", "room for the peaks"}},
		"cpu, limited":    {slow, engine.Basis{Analysis: analysisOf("750m", ""), ThrottledAt: at("500m")}, limits("550m", ""), []string{"recommends 750m", "may not be enough"}},
		"cpu, not raised": {slow, engine.Basis{Analysis: &autoscalingv1alpha1.AnalysisResult{}}, limits("", "1Gi"), []string{"60% of the time"}},
	} {
		t.Run(name, func(t *testing.T) {
			other := ran{container: "proxy", throttled: 90}
			text := strings.Join(explain(&shortage{containers: []ran{tt.ran, other}}, &tt.basis, &engine.Raised{
				Before: limits("500m", "512Mi"), After: tt.after, Notes: map[string][]string{"app": {"A note"}},
			}, nil), ". ")
			for _, says := range append(tt.says, "A note") {
				assert.Contains(t, text, says)
			}
			assert.NotContains(t, text, "proxy")
		})
	}
}

func TestNewer(t *testing.T) {
	p := &proposal{Basis: &engine.Basis{Analysis: analysisOf("750m", "615Mi")}, For: &fleet.FixFor{Short: []engine.Short{{Container: "app", Memory: true}, {Container: "proxy", CPU: true}}}}
	assert.False(t, newer(p, nil))
	assert.False(t, newer(p, analysisOf("2", "620Mi")), "nearly the same, and cpu doesn't matter")
	assert.True(t, newer(p, analysisOf("750m", "1Gi")))
	p.For.Short[0] = engine.Short{Container: "app", CPU: true}
	assert.True(t, newer(p, analysisOf("2", "615Mi")))
	p.Basis.Analysis.Timestamp = metav1.Now()
	assert.False(t, newer(p, analysisOf("2", "1Gi")), "it is older")
}

func TestAlike(t *testing.T) {
	of := func(cpu, memory string) *proposal {
		return &proposal{Before: limits("500m", "512Mi"), After: limits(cpu, memory)}
	}
	assert.True(t, alike(of("", "615Mi"), of("", "620Mi")))
	assert.False(t, alike(of("", "615Mi"), of("", "700Mi")))
	assert.False(t, alike(of("", "615Mi"), of("1", "615Mi")))
	assert.False(t, alike(of("", "615Mi"), &proposal{Before: limits("500m", "513Mi"), After: limits("", "615Mi")}), "what is live counts exactly")
	assert.False(t, alike(of("", "615Mi"), &proposal{}))
	moved, renamed, none := of("", "615Mi"), of("", "615Mi"), of("", "615Mi")
	moved.Target = &Target{Path: "web.yaml"}
	renamed.After[0].Name = "proxy"
	none.After[0].Limits = nil
	assert.False(t, alike(of("", "615Mi"), moved))
	assert.False(t, alike(of("", "615Mi"), renamed))
	assert.False(t, alike(of("", "615Mi"), none))
	assert.False(t, alike(none, of("", "615Mi")))
}

func TestCovers(t *testing.T) {
	requests := []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: values("1", "")}}}
	assert.True(t, covers(limits("1", "1Gi"), limits("", "615Mi")))
	assert.False(t, covers(limits("1", ""), limits("", "615Mi")))
	assert.False(t, covers(limits("1", "1Gi"), requests))
	assert.False(t, covers(nil, requests))
}

func TestCostOf(t *testing.T) {
	fix := &fleet.Fix{
		Raised: &engine.Raised{
			Before: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app"}},
			After:  []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: values("500m", "1Gi")}}},
		},
		Basis: &engine.Basis{Analysis: &autoscalingv1alpha1.AnalysisResult{Replicas: new(int32(1))}},
	}
	prices := pricing.Prices{Currency: "EUR", CPUPricePerCoreHour: new(0.04), MemPricePerGiBHour: new(0.005)}
	f := New(Options{Prices: func(context.Context) pricing.Prices { return prices }})
	cost, text := f.costOf(t.Context(), fix, fix.Raised)
	require.NotNil(t, cost)
	assert.InDelta(t, 0.025*pricing.HoursPerMonth, cost.Difference, 0.001)
	assert.Contains(t, text, "EUR more in a month, with 1 pod")
	assert.NotContains(t, text, "pods")
	prices.CPUPricePerCoreHour = nil
	cost, text = f.costOf(t.Context(), fix, fix.Raised)
	assert.Nil(t, cost)
	assert.Contains(t, text, "isn't known")
}

func TestAgo(t *testing.T) {
	now := time.Now()
	assert.Contains(t, ago(now.Add(-time.Minute), now), "at about the same time")
}

// A value that Git has isn't one of the fix, so there is nothing to compare it with.
func TestExplain_SetBack(t *testing.T) {
	record := func(cpu, memory string) []autoscalingv1alpha1.ContainerResourcesRecord {
		v := &autoscalingv1alpha1.ResourceValues{}
		if cpu != "" {
			v.CPU = new(resource.MustParse(cpu))
		}
		if memory != "" {
			v.Memory = new(resource.MustParse(memory))
		}
		return []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Limits: v}}}
	}
	at := map[string]*resource.Quantity{"app": new(resource.MustParse("77Mi"))}
	basis := engine.Basis{Analysis: &autoscalingv1alpha1.AnalysisResult{}, KilledAt: at, ThrottledAt: map[string]*resource.Quantity{"app": new(resource.MustParse("500m"))}}
	s := &shortage{containers: []ran{{container: "app", killed: time.Now(), throttled: 60}}}
	after := record("1", "256Mi")
	text := func(back []autoscalingv1alpha1.ContainerResourcesRecord) string {
		return strings.Join(explain(s, &basis, &engine.Raised{Before: record("500m", "77Mi"), After: after}, back), ". ")
	}

	both := text(after)
	assert.Contains(t, both, "The fix sets the memory limit back to 256Mi, which Git has")
	assert.Contains(t, both, "The fix sets the CPU limit back to 1, which Git has")
	for _, no := range []string{"% more", "based on what it had", "proposes more"} {
		assert.NotContains(t, both, no)
	}

	one := text(without(after, record("", "1Gi")))
	assert.Contains(t, one, "The fix gives it a memory limit of 256Mi, which is 232% more than when it was killed", "the fix raises it above what Git has")
	assert.Contains(t, one, "The fix sets the CPU limit back to 1")
}
