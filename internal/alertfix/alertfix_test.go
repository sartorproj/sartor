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
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/nodes/collect/collecttest"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/troubleshoot"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	shop     = "shop"
	branch   = "sartor/east_shop_deployment_web"
	alertID  = "alert"
	manifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  template:
    spec:
      containers:
        - name: app
          resources:
            requests:
              cpu: 500m
              memory: 512Mi
            limits:
              cpu: 500m
              memory: 512Mi
`
)

// world has a Deployment whose container was killed at 512Mi, an alert about that, and a
// repository with its file.
type world struct {
	metrics string // The address of usage.
	usage   *fleettest.Prometheus
	*testing.T
	url    string
	db     *database.DB
	agents *fleettest.Agents
	east   *fleettest.Cluster
	git    *fakegit.Provider
	// provider is what the servers use, by default git.
	provider provider.Provider
	atelier  *autoscalingv1alpha1.Atelier
	workload *appsv1.Deployment
	target   *autoscalingv1alpha1.Tailoring

	mu sync.Mutex
	// signals are what the metrics say about the container.
	signals map[string]float64
	// side are the ones of a second container, if there is one, and measured the containers with usage.
	side     map[string]float64
	measured []string
	// unread lets the queries for the signals fail that contain it, unless it is empty.
	unread   string
	evidence *troubleshoot.Evidence
	*Fixer
}

func newWorld(t *testing.T, change ...func(*world)) *world {
	t.Helper()
	url := databasetest.URL(t)
	killed := time.Now().Add(-2 * time.Minute).UTC()
	w := &world{
		T: t, url: url, db: databasetest.Connect(t, url), agents: fleettest.NewAgents(), git: fakegit.New("main", map[string]string{"web.yaml": manifest}),
		atelier: &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: autoscalingv1alpha1.AtelierSpec{
			Prometheus:  autoscalingv1alpha1.PrometheusConfig{URL: "http://central.invalid"},
			GitProvider: autoscalingv1alpha1.GitProviderConfig{Type: autoscalingv1alpha1.GitProviderGitHub, SecretRef: corev1.SecretReference{Name: "git"}},
			PRSettings:  &autoscalingv1alpha1.PRSettingsConfig{BaseBranch: "main", BranchPrefix: "sartor/"},
		}},
		workload: deployment("512Mi"),
		target: &autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Namespace: shop, Name: "web", Generation: 1},
			Spec: autoscalingv1alpha1.TailoringSpec{
				Target:    autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"},
				WriteBack: autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeRaw, Repository: "https://github.com/acme/apps", Path: "web.yaml"},
			},
		},
		signals: map[string]float64{
			"restarts": 1, "termination_reasons": 1, "requests": 1, "oom_kills": 1, "oom_events": 1, "cpu_limit": 0.5, "throttled_percent": 0,
			"oom_last": float64(killed.Unix()), "oom_memory": 512 << 20,
		},
		measured: []string{"app"},
		evidence: outOfMemory(killed),
	}
	w.git.ReportCreatedAt = true
	w.provider = w.git
	for _, c := range change {
		c(w)
	}
	w.east = fleettest.NewCluster(t, w.db, "east", w.objects()...)
	w.usage = &fleettest.Prometheus{Containers: w.measured, CPU: 0.1, Memory: 400 << 20, Before: w.answer}
	w.metrics = w.usage.Start(t)
	w.agents.Connect("east", w.metrics)
	w.exec("INSERT INTO recorders (cluster_id, recording_since) SELECT id, now() - interval '1 day' FROM clusters WHERE name = 'east'")
	w.exec("UPDATE agents SET capabilities = array_append(capabilities, 'recorder.changes/v1')")
	w.alert(alertID, time.Minute)

	// The workload is analyzed once without writing anything.
	w.policy(`{"priority": 1, "mode": "recommend"}`)
	w.Fixer = w.server(w.db)
	w.analyze()
	w.exec("DELETE FROM policies")
	return w
}

// lowersGit is a world where normal pull requests lower values of Git that aren't live yet.
func lowersGit(w *world) { w.atelier.Spec.PRSettings.KeepHigherGitValues = new(false) }

func deployment(memory string) *appsv1.Deployment {
	values := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse(memory)}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: shop, Name: "web"},
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(2)), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "app", Resources: corev1.ResourceRequirements{Requests: values, Limits: values},
		}}}}},
	}
}

func outOfMemory(killed time.Time) *troubleshoot.Evidence {
	return evidence(troubleshoot.Cause{Kind: troubleshoot.OutOfMemory, Confidence: troubleshoot.Likely, Summary: "It was killed"},
		troubleshoot.ContainerUsage{Container: "app", LastOOMKill: &killed})
}

func evidence(cause troubleshoot.Cause, containers ...troubleshoot.ContainerUsage) *troubleshoot.Evidence {
	ready := troubleshoot.Part{Status: troubleshoot.Ready}
	e := &troubleshoot.Evidence{Generation: 1, Cause: cause, Usage: troubleshoot.Usage{Part: ready, Containers: containers}}
	e.Changes.Part, e.Sizing.Part, e.Sartor.Part, e.Promotions.Part = ready, ready, ready, ready
	return e
}

func (w *world) objects() []client.Object {
	return []client.Object{w.target, w.workload, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: shop}}}
}

func (w *world) answer(rw http.ResponseWriter, query string) bool {
	if strings.Contains(query, "kube_deployment_spec_replicas") {
		_, _ = rw.Write([]byte(`{"status": "success", "data": {"resultType": "vector", "result": [{"metric": {"sartor_source": "replicas"}, "value": [0, "2"]}]}}`))
		return true
	}
	if !strings.Contains(query, "sartor_signal") {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.unread != "" && strings.Contains(query, w.unread) {
		rw.WriteHeader(http.StatusServiceUnavailable)
		_, _ = rw.Write([]byte(`{"status": "error", "errorType": "timeout", "error": "query timed out"}`))
		return true
	}
	result := []any{}
	for container, signals := range map[string]map[string]float64{"app": w.signals, "side": w.side} {
		for name, v := range signals {
			if strings.Contains(query, `"`+name+`"`) {
				result = append(result, map[string]any{
					"metric": map[string]string{"container": container, "sartor_signal": name}, "value": []any{0, strconv.FormatFloat(v, 'f', -1, 64)},
				})
			}
		}
	}
	_ = json.NewEncoder(rw).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}})
	return true
}

// server returns the fixes of another server.
func (w *world) server(db *database.DB) *Fixer {
	w.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "sartor", Name: "git"}, Data: map[string][]byte{"token": []byte("t")}}
	kube := fake.NewClientBuilder().WithScheme(fleettest.Scheme(w.T)).WithObjects(w.atelier, secret).Build()
	f := fleet.New(fleet.Options{
		WriteToGit: true, NewGitProvider: func(provider.Config) (provider.Provider, error) { return w.provider, nil },
		DB: db, Clusters: clusters.NewStore(db), Agents: w.agents, Kubernetes: kube, Namespace: "sartor",
		Own: store.Kubernetes{Client: kube}, Cluster: "server", Log: logr.Discard(),
		Jitter: func(*autoscalingv1alpha1.Tailoring) float64 { return 0 },
	})
	return New(Options{
		DB: db, Fleet: f, Audit: audit.NewLog(db, "server", logr.Discard()), Log: logr.Discard(),
		Evidence: func(context.Context, visible.Scope, string) (*troubleshoot.Evidence, bool, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.evidence, true, nil
		},
		Prices: func(context.Context) pricing.Prices {
			return pricing.Prices{Currency: "USD", CPUPricePerCoreHour: new(0.04), MemPricePerGiBHour: new(0.005)}
		},
	})
}

// analyze lets the server analyze the workload once more.
func (w *world) analyze() {
	w.Helper()
	before := w.number("SELECT coalesce(max(revision), 0) FROM tailoring_status")
	w.exec("UPDATE tailoring_status SET status = (status::jsonb - 'nextAnalysisTime' - 'lastAnalysis')::json")
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'analyze'")
	ctx, cancel := context.WithCancel(w.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.Fleet.Run(ctx) }()
	require.Eventually(w, func() bool {
		// When the status has changed meanwhile, it starts over a second later, or fails and is
		// tried again after 10 seconds. What follows the pull request changes it too.
		w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'analyze' AND failures > 0 AND leased_until IS NULL")
		return w.number("SELECT coalesce(max(revision), 0) FROM tailoring_status") > before &&
			w.number("SELECT count(*) FROM jobs WHERE kind = 'analyze' AND run_at > now() + interval '5 seconds' AND failures = 0 AND leased_until IS NULL") == 1
	}, 20*time.Second, 5*time.Millisecond, "no analysis")
	cancel()
	<-done
}

func (w *world) policy(body string) {
	w.Helper()
	var c policies.Content
	require.NoError(w, json.Unmarshal([]byte(body), &c))
	_, _, err := policies.NewStore(w.db).Put(w.Context(), access.Everything(), "all", policies.Condition{}, c)
	require.NoError(w, err)
}

func (w *world) alert(id string, ago time.Duration) {
	w.Helper()
	w.exec(`INSERT INTO alerts (id, receiver, group_key, cluster_id, namespace, api_group, kind, name, state, severity, title, opened_at, last_seen_at)
		SELECT $1, 'alertmanager', sha256($1::text::bytea), id, 'shop', 'apps', 'Deployment', 'web', 'firing', 'critical', 'web is down', now() - $2::interval, now()
		FROM clusters WHERE name = 'east'`, id, ago)
	w.exec("INSERT INTO alert_watches (alert_id, seen, place, generation, started_at, wait_until) SELECT id, '', '', generation, opened_at, now() FROM alerts WHERE id = $1", id)
	w.exec("INSERT INTO alert_evidence (alert_id, kind, generation, status) VALUES ($1, 'usage', 1, 'ready')", id)
}

func (w *world) exec(sql string, args ...any) {
	w.Helper()
	_, err := w.db.Exec(w.Context(), sql, args...)
	require.NoError(w, err, sql)
}

func (w *world) number(sql string, args ...any) (n int) {
	w.Helper()
	require.NoError(w, w.db.Query(w.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, sql, args...))
	return n
}

func (w *world) texts(sql string) (list []string) {
	w.Helper()
	require.NoError(w, w.db.Query(w.Context(), func(rows pgx.Rows) error {
		var text string
		err := rows.Scan(&text)
		list = append(list, text)
		return err
	}, sql))
	return list
}

// work lets the servers work until nothing is due.
func (w *world) work(servers ...*Fixer) {
	w.Helper()
	if len(servers) == 0 {
		servers = []*Fixer{w.Fixer}
	}
	require.NoError(w, servers[0].look(w.Context()))
	ctx, cancel := context.WithCancel(w.Context())
	var running sync.WaitGroup
	for _, f := range servers {
		running.Go(func() {
			p := f.Pool()
			p.Poll = 5 * time.Millisecond
			jobs.NewRunner(f.DB, logr.Discard()).RunPool(ctx, p)
		})
	}
	require.Eventually(w, func() bool {
		return w.number("SELECT count(*) FROM jobs WHERE kind = $1 AND (run_at <= now() OR leased_until IS NOT NULL)", jobKind) == 0
	}, 20*time.Second, 5*time.Millisecond, "the jobs are left")
	cancel()
	running.Wait()
}

// refire makes the alert fire again, and lets nobody look into it yet.
func (w *world) refire() {
	w.Helper()
	w.exec("UPDATE alerts SET generation = generation + 1")
	w.exec("UPDATE alert_watches SET generation = generation + 1, started_at = now() - interval '1 minute'")
	w.exec("UPDATE alert_evidence SET generation = generation + 1")
	w.mu.Lock()
	defer w.mu.Unlock()
	e := *w.evidence
	e.Generation++
	w.evidence = &e
}

// again works the fix out once more.
func (w *world) again() *Fix {
	w.Helper()
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = $1", jobKind)
	w.work()
	return w.fix()
}

func (w *world) fix() *Fix {
	w.Helper()
	x, err := w.Fix(w.Context(), visible.Everything(), alertID)
	require.NoError(w, err)
	require.NotNil(w, x)
	return x
}

func (w *world) ready() *Fix {
	w.Helper()
	x := w.again()
	require.Equal(w, Ready, x.State, "%s: %s", x.Reason, x.Message)
	require.NotEmpty(w, x.Version)
	return x
}

func (w *world) propose(f *Fixer, who, version string) (*history.Change, error) {
	return f.Propose(actor.Into(w.Context(), actor.Actor{Kind: actor.APIKey, ID: who, Name: who}), visible.Everything(), alertID, version)
}

func (w *world) file() string {
	w.Helper()
	content, ok := w.git.File(branch, "web.yaml")
	require.True(w, ok, branch)
	return content
}

func limitOf(content string) string {
	_, limits, _ := strings.Cut(content, "limits:")
	return limits
}

func TestFix_OutOfMemory(t *testing.T) {
	w := newWorld(t)
	assert.Equal(t, Pending, w.fix().State)
	x := w.ready()
	assert.Equal(t, "OOMKilled", x.Reason)
	require.Len(t, x.After, 1)
	assert.Equal(t, "512Mi", x.Before[0].Limits.Memory.String())
	assert.Equal(t, "615Mi", x.After[0].Limits.Memory.String())
	assert.Nil(t, x.After[0].Limits.CPU, "it ran short of memory only")
	assert.Equal(t, &Target{Repository: "acme/apps", Branch: "main", Path: "web.yaml"}, x.Target)
	for _, text := range []string{"was killed", "512Mi", "20% more", "615Mi", "can't show how much it needs", "cost"} {
		assert.Contains(t, x.Message, text)
	}
	require.NotNil(t, x.Cost)
	assert.Zero(t, w.git.Commits(), "nobody asked for it")
	assert.Zero(t, w.number("SELECT count(*) FROM changes"))
	assert.Equal(t, x.Version, w.again().Version, "nothing has changed")

	_, err := w.propose(w.Fixer, "somebody", "another")
	require.ErrorIs(t, err, ErrChanged)
	assert.Zero(t, w.git.Commits())

	c, err := w.propose(w.Fixer, "somebody", x.Version)
	require.NoError(t, err)
	prs := w.git.PullRequests()
	require.Len(t, prs, 1)
	assert.Equal(t, prs[0].URL, c.Record.PRUrl)
	content := w.file()
	assert.Contains(t, limitOf(content), "memory: 615Mi")
	assert.Equal(t, 2, strings.Count(content, "cpu: 500m"), "nothing is lowered:\n%s", content)
	body := w.git.Body(1)
	assert.Contains(t, body, "because of an alert")
	assert.Contains(t, body, "615Mi")
	assert.Equal(t, []string{"somebody"}, w.texts("SELECT requested_by->>'name' FROM changes"))
	require.Eventually(t, func() bool {
		return len(w.texts("SELECT id FROM audit_events WHERE action = 'fix.propose' AND actor->>'name' = 'somebody' AND details->>'change' = '"+c.ID+"'")) == 1
	}, 5*time.Second, 10*time.Millisecond)

	open := w.fix()
	assert.Equal(t, AlreadyOpen, open.State)
	assert.Equal(t, c.ID, open.Change)
	twice, err := w.propose(w.Fixer, "another", open.Version)
	require.NoError(t, err)
	assert.Equal(t, c.ID, twice.ID)
	assert.Equal(t, 1, w.git.Commits())
	assert.Equal(t, AlreadyOpen, w.again().State)
}

func TestFix_Throttling(t *testing.T) {
	w := newWorld(t, func(w *world) {
		w.signals["oom_kills"], w.signals["oom_events"], w.signals["throttled_percent"] = 0, 0, 60
		w.evidence = evidence(troubleshoot.Cause{Kind: troubleshoot.CPUThrottling, Confidence: troubleshoot.Possible},
			troubleshoot.ContainerUsage{Container: "app", Throttled: new(60.0)})
	})
	x := w.ready()
	assert.Equal(t, "CPUThrottled", x.Reason)
	assert.Equal(t, "750m", x.After[0].Limits.CPU.String())
	assert.Nil(t, x.After[0].Limits.Memory)
	assert.Nil(t, x.After[0].Requests)
	assert.Zero(t, x.Cost.Difference)
	assert.Contains(t, x.Message, "60%")
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.NoError(t, err)
	content := w.file()
	assert.Contains(t, limitOf(content), "cpu: 750m")
	assert.Equal(t, 2, strings.Count(content, "memory: 512Mi"))
}

func TestFix_Blocked(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*world)
		// later is after the first analysis.
		later  func(*world)
		state  State
		reason string
	}{
		"not in Git":    {change: func(w *world) { w.target.Spec.WriteBack.Repository, w.target.Spec.WriteBack.Path = "", "" }, state: Blocked},
		"paused":        {change: func(w *world) { w.target.Spec.Paused = true }, state: Blocked, reason: "Paused"},
		"opted out":     {change: func(w *world) { w.workload.Annotations = map[string]string{policies.AnnotationWriteBack: "disabled"} }, state: Blocked},
		"only a policy": {later: func(w *world) { w.policy(`{"priority": 1, "mode": "recommend"}`) }, state: Blocked},
		"excluded":      {change: func(w *world) { w.target.Spec.ExcludeContainers = []string{"app"} }, state: NotPossible, reason: engine.ReasonExcluded},
		"the most allowed, and a lower request": {
			change: func(w *world) {
				r := w.workload.Spec.Template.Spec.Containers[0].Resources.DeepCopy() // Its requests and limits are the same map.
				r.Requests[corev1.ResourceMemory] = resource.MustParse("256Mi")
				w.workload.Spec.Template.Spec.Containers[0].Resources = *r
				w.git.SetFile("main", "web.yaml", strings.Replace(manifest, "memory: 512Mi", "memory: 256Mi", 1))
			},
			later: func(w *world) { w.policy(`{"priority": 1, "guardrails": {"maxMemory": "512Mi"}}`) }, state: NotPossible, reason: engine.ReasonGuardrailLimit,
		},
		"the most allowed, which it was killed at": {
			change: func(w *world) {
				w.workload.Spec.Template.Spec.Containers[0].Resources = deployment("256Mi").Spec.Template.Spec.Containers[0].Resources
				w.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "memory: 512Mi", "memory: 256Mi"))
			},
			later: func(w *world) { w.policy(`{"priority": 1, "guardrails": {"maxMemory": "512Mi"}}`) }, state: NotPossible, reason: engine.ReasonGuardrailLimit,
		},
		"the most allowed": {
			later: func(w *world) { w.policy(`{"priority": 1, "guardrails": {"maxMemory": "512Mi"}}`) }, state: NotPossible, reason: engine.ReasonGuardrailLimit,
		},
		"has more already": {
			later: func(w *world) { w.workload = deployment("1Gi"); w.east.Send(w.T, w.objects()...) }, state: NotPossible, reason: engine.ReasonEnoughAlready,
		},
		"more than any node has": {later: func(w *world) {
			node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "a"}, Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("600Mi"), corev1.ResourceCPU: resource.MustParse("4")},
				Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			}}
			api := collecttest.New(w.T)
			api.Nodes(node)
			w.east.SendNodes(w.T, api, time.Now())
		}, state: NotPossible, reason: "NodeTooSmall"},
		"the kill is unknown": {later: func(w *world) { delete(w.signals, "oom_memory") }, state: NotPossible, reason: engine.ReasonLimitUnknown},
		"the alert is over": {later: func(w *world) {
			w.exec("UPDATE alerts SET state = 'resolved', ended_at = now() - interval '25 hours'")
		}, state: NotPossible, reason: "AlertOver"},
		"no Tailoring": {later: func(w *world) { w.east.Send(w.T, w.workload) }, state: NotPossible, reason: engine.ReasonNotAnalyzed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var change []func(*world)
			if tt.change != nil {
				change = append(change, tt.change)
			}
			w := newWorld(t, change...)
			if tt.later != nil {
				tt.later(w)
			}
			x := w.again()
			assert.Equal(t, tt.state, x.State, "%s: %s", x.Reason, x.Message)
			if tt.reason != "" {
				assert.Equal(t, tt.reason, x.Reason, x.Message)
			}
			assert.NotEmpty(t, x.Message)
			t.Log(x.Reason, x.Message)
			_, err := w.propose(w.Fixer, "somebody", x.Version)
			var not *NotPossibleError
			require.ErrorAs(t, err, &not)
			assert.Zero(t, w.git.Commits())
			assert.Zero(t, w.number("SELECT count(*) FROM changes"))
		})
	}
}

func TestFix_AlertEnded(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	w.exec("UPDATE alerts SET state = 'resolved', ended_at = now()")
	assert.Equal(t, Ready, w.fix().State, "the next kill comes")

	// It starts again: what was found out about the last time doesn't count.
	w.exec("UPDATE alerts SET state = 'firing', ended_at = NULL, generation = 2")
	assert.Equal(t, Pending, w.fix().State)
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.ErrorIs(t, err, ErrChanged)
}

func TestFix_MaxChange(t *testing.T) {
	w := newWorld(t)
	w.policy(`{"priority": 1, "guardrails": {"maxChangePercent": 10}}`)
	x := w.ready()
	assert.Equal(t, "563Mi", x.After[0].Limits.Memory.String())
	assert.Contains(t, x.Message, "may not be enough")
}

// TestFix_ChangedMeanwhile has a fix that somebody has read, and then something changes.
func TestFix_ChangedMeanwhile(t *testing.T) {
	for name, change := range map[string]func(*world){
		"the workload": func(w *world) { w.workload = deployment("600Mi"); w.east.Send(w.T, w.objects()...) },
		"the settings": func(w *world) { w.policy(`{"priority": 1, "guardrails": {"maxChangePercent": 10}}`) },
		"the recommendation": func(w *world) {
			w.mu.Lock()
			w.signals["oom_memory"] = 800 << 20
			w.mu.Unlock()
			w.policy(`{"priority": 1, "mode": "recommend"}`)
			w.analyze()
			w.exec("DELETE FROM policies")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			x := w.ready()
			change(w)
			_, err := w.propose(w.Fixer, "somebody", x.Version)
			require.ErrorIs(t, err, ErrChanged)
			assert.Zero(t, w.git.Commits())
			w.work()
			now := w.fix()
			require.Equal(t, Ready, now.State, now.Message)
			assert.NotEqual(t, x.Version, now.Version)
			_, err = w.propose(w.Fixer, "somebody", now.Version)
			require.NoError(t, err)
			assert.Len(t, w.git.PullRequests(), 1)
		})
	}
}

// TestFix_AtOnce has several people on two servers who ask for the same fix.
func TestFix_AtOnce(t *testing.T) {
	w := newWorld(t)
	other := w.server(databasetest.Connect(t, w.url))
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = $1", jobKind)
	w.work(w.Fixer, other)
	x := w.fix()
	require.Equal(t, Ready, x.State, x.Message)
	type result struct {
		change *history.Change
		err    error
	}
	results := make(chan result, 6)
	for i, f := range []*Fixer{w.Fixer, other, w.Fixer, other, w.Fixer, other} {
		go func() {
			c, err := w.propose(f, "person "+strconv.Itoa(i), x.Version)
			results <- result{c, err}
		}()
	}
	ids := map[string]bool{}
	for range 6 {
		r := <-results
		if assert.NoError(t, r.err) {
			ids[r.change.ID] = true
		}
	}
	assert.Len(t, ids, 1)
	assert.Len(t, w.git.PullRequests(), 1)
	assert.Equal(t, 1, w.git.Commits())
	assert.Equal(t, 1, w.number("SELECT count(*) FROM changes"))
}

// TestFix_NoEvent has a database that can't store events.
func TestFix_NoEvent(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	w.exec("ALTER TABLE audit_events RENAME TO away")
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.Error(t, err)
	assert.Zero(t, w.git.Commits())
	assert.Equal(t, Ready, w.fix().State)
	w.exec("ALTER TABLE away RENAME TO audit_events")
	_, err = w.propose(w.Fixer, "somebody", x.Version)
	require.NoError(t, err)
	assert.Len(t, w.git.PullRequests(), 1)
	assert.Equal(t, []string{"started somebody", "succeeded somebody"},
		w.texts("SELECT (e.result || ' ' || (e.actor->>'name')) FROM audit_events e WHERE action = 'fix.propose' ORDER BY occurred_at, result"))
}

// faulty is a Git server that is away.
type faulty struct {
	*fakegit.Provider
	mu  sync.Mutex
	err error
}

func (p *faulty) set(err error) { p.mu.Lock(); defer p.mu.Unlock(); p.err = err }
func (p *faulty) get() error    { p.mu.Lock(); defer p.mu.Unlock(); return p.err }

func (p *faulty) FindOpenPullRequest(ctx context.Context, repository, head, base string) (*provider.PullRequest, error) {
	if err := p.get(); err != nil {
		return nil, err
	}
	return p.Provider.FindOpenPullRequest(ctx, repository, head, base)
}

func (p *faulty) GetPullRequestByBranch(ctx context.Context, repository, branch string) (*provider.PullRequest, error) {
	if err := p.get(); err != nil {
		return nil, err
	}
	return p.Provider.GetPullRequestByBranch(ctx, repository, branch)
}

func (p *faulty) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	if err := p.get(); err != nil {
		return nil, err
	}
	return p.Provider.GetFileContent(ctx, repository, path, ref)
}

func TestFix_GitAway(t *testing.T) {
	for name, away := range map[string]error{
		"away":       &net.OpError{Op: "dial", Err: errors.New("connection refused")},
		"rate limit": &provider.RateLimitError{ResetAt: time.Now().Add(20 * time.Minute), Err: errors.New("too many requests")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var git *faulty
			w := newWorld(t, func(w *world) { git = &faulty{Provider: w.git}; w.provider = git })
			x := w.ready()
			git.set(away)
			c, err := w.propose(w.Fixer, "somebody", x.Version)
			require.NoError(t, err)
			assert.Equal(t, history.Proposed, c.Phase())
			require.NotNil(t, c.WaitingFor)
			waiting := w.fix()
			assert.Equal(t, AlreadyOpen, waiting.State)
			assert.Equal(t, "Waiting", waiting.Reason)
			assert.Equal(t, c.ID, waiting.Change)
			assert.Contains(t, waiting.Message, "tries it again")

			w.again()
			assert.Empty(t, w.git.PullRequests())
			git.set(nil)
			w.exec("UPDATE change_proposals SET waiting_for = jsonb_set(waiting_for, '{until}', to_jsonb(now())) WHERE waiting_for ? 'until'")
			w.exec("UPDATE git_provider_state SET paused_until = now()")
			w.exec("UPDATE jobs SET run_at = now()")
			done := w.again()
			assert.Equal(t, AlreadyOpen, done.State, done.Message)
			require.Len(t, w.git.PullRequests(), 1, done.Message)
			assert.Equal(t, "OOMKilled", done.Reason)
			assert.Equal(t, []string{"somebody"}, w.texts("SELECT requested_by->>'name' FROM changes"))
			assert.Contains(t, limitOf(w.file()), "memory: 615Mi")
		})
	}
}

// TestFix_EarlierChange has one of the normal analysis that Git never answered for. The fix
// has to wait for that, and isn't that change.
func TestFix_EarlierChange(t *testing.T) {
	var git *faulty
	w := newWorld(t, func(w *world) { git = &faulty{Provider: w.git}; w.provider = git })
	x := w.ready()
	git.set(&net.OpError{Op: "dial", Err: errors.New("connection refused")})
	w.analyze()
	require.Equal(t, []string{"sartor"}, w.texts("SELECT requested_by->>'name' FROM change_proposals"))

	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.ErrorIs(t, err, ErrBusy)
	waiting := w.fix()
	assert.Equal(t, Pending, waiting.State)
	assert.Empty(t, waiting.Change)
	assert.Contains(t, waiting.Message, "somebody asked for this fix")

	git.set(nil)
	w.exec("UPDATE jobs SET run_at = now()")
	done := w.again()
	assert.Equal(t, AlreadyOpen, done.State, done.Message)
	require.Len(t, w.git.PullRequests(), 1)
	assert.Equal(t, []string{"somebody"}, w.texts("SELECT requested_by->>'name' FROM changes"))
	assert.Contains(t, limitOf(w.file()), "memory: 615Mi")
}

// TestFix_OpenPullRequest has one of the normal analysis, which wants less cpu.
func TestFix_OpenPullRequest(t *testing.T) {
	w := newWorld(t, func(w *world) { w.signals["oom_kills"], w.signals["oom_events"] = 0, 0 })
	w.analyze()
	require.Len(t, w.git.PullRequests(), 1)

	before := w.file()
	require.Contains(t, before, "cpu: 250m", "it lowers the request")
	w.mu.Lock()
	w.signals["oom_kills"], w.signals["oom_events"] = 1, 1
	w.mu.Unlock()

	x := w.ready()
	c, err := w.propose(w.Fixer, "somebody", x.Version)
	require.NoError(t, err)
	require.Len(t, w.git.PullRequests(), 1, "there is only one for a workload")
	after := w.file()
	assert.Contains(t, limitOf(after), "memory: 615Mi")
	assert.Equal(t, 2, strings.Count(after, "cpu: 500m"), "a pull request with a fix lowers nothing:\n%s", after)
	assert.Contains(t, w.git.Body(1), "no longer lowers:**\n\n- the cpu request of container app from 500m to 250m")
	require.Len(t, c.Record.Written, 1)
	assert.Nil(t, c.Record.Written[0].Requests.CPU, "Git has it already")
	assert.Contains(t, w.git.Body(1), "because of an alert")
	assert.Equal(t, w.git.PullRequests()[0].URL, c.Record.PRUrl)
	assert.Equal(t, 1, w.number("SELECT count(*) FROM changes"))
	assert.Equal(t, AlreadyOpen, w.fix().State)

	// The normal analysis has replaced it with less since.
	w.exec(`UPDATE changes SET record = jsonb_set(record, '{written,0,limits,memory}', '"520Mi"')`)
	assert.Equal(t, Ready, w.fix().State)
}

func TestCarries(t *testing.T) {
	for _, tt := range []struct {
		written, after []autoscalingv1alpha1.ContainerResourcesRecord
		want           bool
	}{
		{limits("", "615Mi"), limits("", "615Mi"), true},
		{limits("1", "1Gi"), limits("", "615Mi"), true},
		{limits("", "600Mi"), limits("", "615Mi"), true},
		{limits("", "520Mi"), limits("", "615Mi"), false},
		{limits("1", ""), limits("1", "615Mi"), true},
		{limits("1", ""), limits("", "615Mi"), false},
		{nil, limits("", "615Mi"), false},
	} {
		assert.Equal(t, tt.want, carries(&autoscalingv1alpha1.ChangeRecord{Written: tt.written}, tt.after), "%+v", tt)
	}
}

// TestFix_AlreadyInGit has somebody who gave it more, and that isn't live yet.
func TestFix_AlreadyInGit(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	w.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "memory: 512Mi", "memory: 2Gi"))
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	var not *NotPossibleError
	require.ErrorAs(t, err, &not)
	assert.Equal(t, "AlreadyInGit", w.fix().Reason)
	assert.Zero(t, w.git.Commits())
	assert.Zero(t, w.number("SELECT count(*) FROM changes"))

	assert.Equal(t, "AlreadyInGit", w.again().Reason, "it isn't offered again")
	_, err = w.propose(w.Fixer, "somebody", x.Version)
	require.ErrorAs(t, err, &not)

	// Something else was deployed, and the container still has too little.
	w.workload.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")}
	w.east.Send(t, w.objects()...)
	assert.Equal(t, "AlreadyInGit", w.again().Reason)
	w.git.SetFile("main", "web.yaml", manifest)
	x = w.ready()
	w.git.SetFile("main", "web.yaml", strings.ReplaceAll(manifest, "memory: 512Mi", "memory: 2Gi"))
	assert.Equal(t, "AlreadyInGit", w.again().Reason, "nobody has to ask for it to find that out")
	_, err = w.propose(w.Fixer, "somebody", x.Version)
	require.ErrorAs(t, err, &not)
}

// TestFix_LimitInGit has a higher memory limit in Git that isn't live yet.
func TestFix_LimitInGit(t *testing.T) {
	var git *faulty
	w := newWorld(t, func(w *world) { git = &faulty{Provider: w.git}; w.provider = git })
	all := w.ready()
	require.NotNil(t, all.After[0].Limits)
	requests, limits, _ := strings.Cut(manifest, "limits:")
	w.git.SetFile("main", "web.yaml", requests+"limits:"+strings.ReplaceAll(limits, "memory: 512Mi", "memory: 2Gi"))
	onlyRequest := func(x *Fix) {
		t.Helper()
		require.Len(t, x.After, 1)
		require.Len(t, x.Before, 1)
		assert.Nil(t, x.After[0].Limits)
		assert.Nil(t, x.Before[0].Limits)
		assert.Equal(t, "615Mi", x.After[0].Requests.Memory.String())
		assert.Equal(t, "512Mi", x.Before[0].Requests.Memory.String())
		assert.Contains(t, x.Message, "a memory request of 615Mi")
		assert.Contains(t, x.Message, "The memory limit of the container app is high enough in Git already")
	}
	x := w.ready()
	onlyRequest(x)
	assert.NotEqual(t, all.Version, x.Version, "people have read something else")
	_, err := w.propose(w.Fixer, "somebody", all.Version)
	require.ErrorIs(t, err, ErrChanged)

	git.set(&net.OpError{Op: "dial", Err: errors.New("connection refused")})
	w.exec("UPDATE alert_fixes SET computed_at = now()")
	onlyRequest(w.ready())
	git.set(nil)

	_, err = w.propose(w.Fixer, "somebody", w.fix().Version)
	require.NoError(t, err)
	assert.Contains(t, limitOf(w.file()), "memory: 2Gi")
	assert.Contains(t, w.file(), "memory: 615Mi")
	assert.Contains(t, w.git.Body(1), "never lowered below the current values. This change sets the request to 615Mi.")
	assert.NotContains(t, w.git.Body(1), "were raised to")
	for _, x := range []*Fix{w.fix(), w.again()} {
		assert.Equal(t, AlreadyOpen, x.State)
		onlyRequest(x)
	}
}

// TestFix_FiresAgain has an open pull request with the fix when the alert fires again.
func TestFix_FiresAgain(t *testing.T) {
	w := newWorld(t)
	c, err := w.propose(w.Fixer, "somebody", w.ready().Version)
	require.NoError(t, err)
	w.refire()
	early := *w.evidence
	early.Cause, early.Usage.CollectedAt = troubleshoot.Cause{}, new(time.Now())
	known := w.evidence
	for _, e := range []*troubleshoot.Evidence{&early, known} {
		w.mu.Lock()
		w.evidence = e
		w.mu.Unlock()
		for _, x := range []*Fix{w.fix(), w.again()} {
			assert.Equal(t, AlreadyOpen, x.State, x.Message)
			assert.Equal(t, c.ID, x.Change)
		}
	}
	assert.Equal(t, 2, w.number("SELECT (proposal->>'generation')::int FROM alert_fixes"))

	w.refire()
	w.git.SetPRState(1, provider.StateClosed, false)
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request'")
	w.track("closed")
	assert.Equal(t, Pending, w.fix().State)
	assert.Equal(t, Ready, w.again().State)
}

// TestFix_HigherInPullRequest has an open pull request in which somebody wrote more.
func TestFix_HigherInPullRequest(t *testing.T) {
	for name, tt := range map[string]struct{ request, limit string }{
		"all of it":     {"2Gi", "2Gi"},
		"the limit":     {"512Mi", "2Gi"},
		"exactly as is": {"615Mi", "615Mi"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, func(w *world) { w.signals["oom_kills"], w.signals["oom_events"] = 0, 0 })
			w.analyze()
			require.Len(t, w.git.PullRequests(), 1)
			before, after, _ := strings.Cut(w.file(), "limits:")
			set := func(s, to string) string {
				return regexp.MustCompile(`memory: \S+`).ReplaceAllString(s, "memory: "+to)
			}
			w.git.SetFile(branch, "web.yaml", set(before, tt.request)+"limits:"+set(after, tt.limit))
			w.mu.Lock()
			w.signals["oom_kills"], w.signals["oom_events"] = 1, 1
			w.mu.Unlock()

			x := w.ready()
			c, err := w.propose(w.Fixer, "somebody", x.Version)
			require.NoError(t, err)
			assert.Contains(t, limitOf(w.file()), "memory: "+tt.limit)
			for _, x := range []*Fix{w.fix(), w.again(), w.again()} {
				assert.Equal(t, AlreadyOpen, x.State, x.Message)
				assert.Equal(t, c.ID, x.Change)
			}
			commits := w.git.Commits()
			_, err = w.propose(w.Fixer, "another", w.fix().Version)
			require.NoError(t, err)
			assert.Equal(t, commits, w.git.Commits())

			w.refire()
			for _, x := range []*Fix{w.fix(), w.again(), w.again()} {
				assert.Equal(t, AlreadyOpen, x.State, x.Message)
				assert.Equal(t, c.ID, x.Change)
			}

			w.git.SetPRState(1, provider.StateClosed, false)
			w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request'")
			w.track("closed")
			assert.Equal(t, Ready, w.fix().State)
			assert.Equal(t, Ready, w.again().State)
		})
	}
}

// TestFix_PodTooLarge has a container that fits on the node, in a pod that doesn't.
func TestFix_PodTooLarge(t *testing.T) {
	request := func(memory string) corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(memory)}}
	}
	always := corev1.ContainerRestartPolicyAlways
	for name, tt := range map[string]struct {
		change func(*corev1.PodSpec)
		// added is what only the pods have.
		added func(*corev1.PodSpec)
		state State
	}{
		"alone": {state: Ready},
		"another container": {change: func(s *corev1.PodSpec) {
			s.Containers = append(s.Containers, corev1.Container{Name: "proxy", Resources: request("450Mi")})
		}, state: NotPossible},
		"a small one": {change: func(s *corev1.PodSpec) {
			s.Containers = append(s.Containers, corev1.Container{Name: "proxy", Resources: request("100Mi")})
		}, state: Ready},
		"a sidecar with only a limit": {change: func(s *corev1.PodSpec) {
			s.InitContainers = []corev1.Container{{Name: "proxy", RestartPolicy: &always, Resources: corev1.ResourceRequirements{Limits: request("450Mi").Requests}}}
		}, state: NotPossible},
		"an init container, which has ended by then": {change: func(s *corev1.PodSpec) {
			s.InitContainers = []corev1.Container{{Name: "setup", Resources: request("450Mi")}}
		}, state: Ready},
		"overhead": {added: func(s *corev1.PodSpec) { s.Overhead = request("450Mi").Requests }, state: NotPossible},
		"an injected container": {added: func(s *corev1.PodSpec) {
			s.Containers = append(s.Containers, corev1.Container{Name: "mesh", Resources: request("450Mi")})
		}, state: NotPossible},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, func(w *world) {
				if tt.change != nil {
					tt.change(&w.workload.Spec.Template.Spec)
				}
			})
			pod := corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: shop, Name: "web-0", UID: "p", OwnerReferences: []metav1.OwnerReference{
					{APIVersion: "apps/v1", Kind: "Deployment", Name: "web", UID: "d", Controller: new(true)},
				}},
				Spec: *w.workload.Spec.Template.Spec.DeepCopy(), Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			pod.Spec.NodeName = "a"
			if tt.added != nil {
				tt.added(&pod.Spec)
			}
			api := collecttest.New(t)
			api.Nodes(corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "a"}, Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1000Mi"), corev1.ResourceCPU: resource.MustParse("4")},
				Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			}})
			api.Pods(pod)
			w.east.SendNodes(t, api, time.Now())
			x := w.again()
			assert.Equal(t, tt.state, x.State, "%s: %s", x.Reason, x.Message)
			if tt.state == NotPossible {
				assert.Equal(t, "NodeTooSmall", x.Reason)
				assert.Contains(t, x.Message, "A pod would need 1065Mi of memory with all its containers, and the largest node has only 1000Mi")
			}
		})
	}
}

// TestFix_StaysInPullRequest has an analysis that recommends less than the fix, and less cpu.
func TestFix_StaysInPullRequest(t *testing.T) {
	w := newWorld(t)
	c, err := w.propose(w.Fixer, "somebody", w.ready().Version)
	require.NoError(t, err)
	require.NotNil(t, c.Record.Fix)
	before, body := w.file(), w.git.Body(1)

	w.mu.Lock()
	w.signals["oom_kills"], w.signals["oom_events"] = 0, 0
	w.mu.Unlock()
	w.exec("UPDATE tailoring_status SET status = (status::jsonb - 'lastPRUpdateTime')::json")
	commits := w.git.Commits()
	w.analyze()
	assert.Equal(t, commits, w.git.Commits(), "lower values wait until it is merged or closed")
	assert.Equal(t, before, w.file())
	assert.Equal(t, body, w.git.Body(1))
	assert.Len(t, w.git.PullRequests(), 1)
	assert.Contains(t, w.texts("SELECT status::jsonb->>'conditions' FROM tailoring_status")[0], "because the open pull request has a fix for an alert")
	x := w.again()
	assert.Equal(t, AlreadyOpen, x.State, x.Message)
	assert.Equal(t, c.ID, x.Change)
}

// TestFix_NeedsMoreWhileOpen has a container that needs more or less than the fix while
// nothing else is written yet, because the pull request has only just been updated.
func TestFix_NeedsMoreWhileOpen(t *testing.T) {
	w := newWorld(t)
	first := w.ready()
	c, err := w.propose(w.Fixer, "somebody", first.Version)
	require.NoError(t, err)
	reason, _, ok := strings.Cut(w.git.Body(1), "\n\n## ")
	require.True(t, ok)
	signal := func(kills, memory float64) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.signals["oom_kills"], w.signals["oom_events"], w.signals["oom_memory"] = kills, kills, memory
	}

	// Less would be enough.
	commits, body := w.git.Commits(), w.git.Body(1)
	signal(0, 0)
	w.analyze()
	assert.Equal(t, commits, w.git.Commits())
	assert.Equal(t, body, w.git.Body(1))

	// It was killed with what the fix has.
	signal(1, 615<<20)
	w.analyze()
	require.Equal(t, commits+1, w.git.Commits())
	assert.Contains(t, limitOf(w.file()), "memory: 738Mi")
	assert.True(t, strings.HasPrefix(w.git.Body(1), reason), w.git.Body(1))
	assert.NotContains(t, w.git.Body(1), "can be closed")
	why, _, _ := strings.Cut(strings.TrimPrefix(w.git.Body(1), reason), "\n\n## ")
	const more = "The pull request has more than this fix asked for by now: " +
		"a memory request of 738Mi instead of 615Mi for the container app and a memory limit of 738Mi instead of 615Mi for the container app"
	assert.Equal(t, "\n- "+more, why)
	w.analyze()
	assert.Equal(t, commits+1, w.git.Commits(), "it isn't raised twice")

	x := w.fix()
	assert.Equal(t, AlreadyOpen, x.State, x.Message)
	assert.Equal(t, c.ID, x.Change)
	now, err := w.change(t.Context(), c.ID)
	require.NoError(t, err)
	assert.Equal(t, c.Record.Fix, now.Record.Fix)
	assert.Len(t, w.git.PullRequests(), 1)
	assert.Equal(t, provider.StateOpen, w.git.PullRequests()[0].State)

	// The alert shows what the pull request has, also when nothing looks at it any more, and what
	// was running before it, like its description.
	w.workload = deployment("600Mi")
	w.east.Send(w.T, w.objects()...)
	assert.Contains(t, w.git.Body(1), "| 512Mi | 738Mi |")
	cost := first.Cost.Difference * (738 - 512) / (615 - 512)
	shows := func(x *Fix) {
		t.Helper()
		assert.Equal(t, AlreadyOpen, x.State, x.Message)
		require.Len(t, x.After, 1)
		assert.Equal(t, "738Mi", x.After[0].Limits.Memory.String())
		assert.Equal(t, "738Mi", x.After[0].Requests.Memory.String())
		assert.Nil(t, x.After[0].Requests.CPU, "the fix isn't about it")
		assert.Equal(t, "512Mi", x.Before[0].Limits.Memory.String())
		assert.Equal(t, "512Mi", x.Before[0].Requests.Memory.String())
		assert.Equal(t, 1, strings.Count(x.Message, "The higher requests cost about"), x.Message)
		require.NotNil(t, x.Cost)
		assert.InDelta(t, cost, x.Cost.Difference, 1e-9, "from 512Mi to 738Mi")
	}
	shows(w.fix())
	assert.Contains(t, w.fix().Message, ". "+more+". The higher requests cost about")
	shows(w.again())
	w.exec("UPDATE alerts SET state = 'resolved', ended_at = now()")
	shows(w.fix())
	w.refire()
	shows(w.fix())

	w.exec("UPDATE alerts SET generation = generation - 1")
	w.git.MergePR(1, time.Now(), "abc")
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request'")
	w.track("merged")
	merged := w.fix()
	assert.Equal(t, "FixMerged", merged.Reason, merged.Message)
	assert.Equal(t, "738Mi", merged.After[0].Requests.Memory.String())
	require.NotNil(t, merged.Cost)
	assert.InDelta(t, cost, merged.Cost.Difference, 1e-9)
	assert.NotContains(t, merged.Message, "more than this fix asked for")
	assert.NotContains(t, merged.Message, "cost")
}

// TestFix_RaisedByAnalysis has a normal analysis that writes more, when it may write again.
func TestFix_RaisedByAnalysis(t *testing.T) {
	w := newWorld(t)
	_, err := w.propose(w.Fixer, "somebody", w.ready().Version)
	require.NoError(t, err)
	w.exec("UPDATE tailoring_status SET status = (status::jsonb - 'lastPRUpdateTime')::json")
	w.mu.Lock()
	w.signals["oom_memory"] = 615 << 20
	w.mu.Unlock()
	w.analyze()
	require.Contains(t, limitOf(w.file()), "memory: 738Mi")
	assert.Contains(t, w.git.Body(1), "- The pull request has more than this fix asked for by now: a memory request of 738Mi instead of 615Mi for the container app")
	assert.NotContains(t, w.git.Body(1), "were raised to")
	assert.Equal(t, "738Mi", w.fix().After[0].Limits.Memory.String())
}

// TestFix_AfterMoreWasNeeded asks for a fix when the pull request was raised to more already.
func TestFix_AfterMoreWasNeeded(t *testing.T) {
	w := newWorld(t, func(w *world) { w.signals["oom_kills"], w.signals["oom_events"] = 0, 0 })
	w.analyze()
	require.Len(t, w.git.PullRequests(), 1)
	w.mu.Lock()
	w.signals["oom_kills"], w.signals["oom_events"], w.signals["oom_memory"] = 1, 1, 615<<20
	w.mu.Unlock()
	w.analyze()
	require.Contains(t, limitOf(w.file()), "memory: 738Mi")
	commits := w.git.Commits()

	w.mu.Lock()
	w.signals["oom_memory"] = 512 << 20
	w.mu.Unlock()
	x := w.again()
	assert.Equal(t, "738Mi", x.After[0].Limits.Memory.String())
	assert.Contains(t, x.Message, "a memory limit of 738Mi instead of 615Mi")
	assert.Equal(t, AlreadyOpen, x.State, x.Message)
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.NoError(t, err)
	assert.Equal(t, commits, w.git.Commits())
	assert.Contains(t, limitOf(w.file()), "memory: 738Mi")
	assert.Len(t, w.git.PullRequests(), 1)
}

func TestFix_Closed(t *testing.T) {
	for name, tt := range map[string]struct {
		labels []string
		state  State
	}{
		"closed":  {nil, Ready},
		"ignored": {[]string{engine.SartorIgnoreLabel}, Blocked},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			_, err := w.propose(w.Fixer, "somebody", w.ready().Version)
			require.NoError(t, err)
			w.git.SetPRState(1, provider.StateClosed, false, tt.labels...)
			w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request'")
			w.track("closed")
			x := w.fix()
			assert.Equal(t, tt.state, x.State, x.Message)
			if tt.state != Ready {
				return
			}
			_, err = w.propose(w.Fixer, "somebody", x.Version)
			require.NoError(t, err)
			assert.Len(t, slices.DeleteFunc(w.git.PullRequests(), func(p provider.PullRequest) bool { return p.State != provider.StateOpen }), 1)
		})
	}
}

// track lets the server look at the pull request until it has this state.
func (w *world) track(state string) {
	w.Helper()
	ctx, cancel := context.WithCancel(w.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.Fleet.Run(ctx) }()
	require.Eventually(w, func() bool {
		return w.number("SELECT count(*) FROM tailoring_status WHERE status->>'prState' = '"+state+"'") == 1
	}, 20*time.Second, 5*time.Millisecond, "nobody noticed")
	cancel()
	<-done
}

func TestFix_Merged(t *testing.T) {
	w := newWorld(t)
	c, err := w.propose(w.Fixer, "somebody", w.ready().Version)
	require.NoError(t, err)
	w.git.MergePR(1, time.Now(), "abc")
	w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request'")
	w.track("merged")
	for _, x := range []*Fix{w.fix(), w.again()} {
		assert.Equal(t, NotPossible, x.State)
		assert.Equal(t, "FixMerged", x.Reason)
		assert.Equal(t, Waiting, x.Outcome)
		assert.Equal(t, c.ID, x.Change)
	}
}

// TestFix_LiveFirst has a fix that is live before Sartor has seen that it was merged.
func TestFix_LiveFirst(t *testing.T) {
	w := newWorld(t)
	c, err := w.propose(w.Fixer, "somebody", w.ready().Version)
	require.NoError(t, err)
	w.git.MergePR(1, time.Now(), "abc")
	w.workload = deployment("615Mi")
	w.east.Send(w.T, w.objects()...)
	x := w.again()
	assert.Equal(t, AlreadyOpen, x.State, x.Message)
	assert.Equal(t, c.ID, x.Change)

	w.exec("UPDATE jobs SET run_at = now() WHERE kind = 'track-pull-request'")
	w.track("merged")
	x = w.again()
	assert.Equal(t, "FixMerged", x.Reason, x.Message)
	assert.Equal(t, Waiting, x.Outcome)
}

// TestFix_OtherServer asks a server for the fix whose cluster is connected to another one.
func TestFix_OtherServer(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	here := w.agents
	w.agents = fleettest.NewAgents()
	other := w.server(databasetest.Connect(t, w.url))
	w.agents = here

	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	for _, f := range []*Fixer{w.Fixer, other} {
		running.Go(func() {
			p := f.Pool()
			p.Poll = 5 * time.Millisecond
			jobs.NewRunner(f.DB, logr.Discard()).RunPool(ctx, p)
		})
	}
	defer running.Wait()
	defer cancel()
	c, err := w.propose(other, "somebody", x.Version)
	require.NoError(t, err)
	assert.Equal(t, history.Opened, c.Phase())
	assert.Len(t, w.git.PullRequests(), 1)
	assert.Equal(t, []string{"somebody"}, w.texts("SELECT requested_by->>'name' FROM changes"))
	assert.Equal(t, AlreadyOpen, w.fix().State)
}

func TestFix_AgentAway(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	w.agents.Disconnect("east")
	assert.Equal(t, Ready, w.fix().State, "what was worked out before still counts")
	// It can be connected to another server by now.
	w.wait = time.Second
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.ErrorIs(t, err, ErrBusy)
	assert.Empty(t, w.git.PullRequests())
	assert.Equal(t, Pending, w.fix().State)

	w.exec("UPDATE agents SET closed_at = now(), last_seen_at = now() - interval '1 hour'")
	assert.Equal(t, Pending, w.again().State, "it still waits")

	w.exec("UPDATE agents SET closed_at = NULL, last_seen_at = now()")
	w.agents.Connect("east", w.metrics)
	assert.Equal(t, AlreadyOpen, w.again().State)
	assert.Len(t, w.git.PullRequests(), 1)
}

// TestFix_NoAgent has a cluster whose agent isn't connected anywhere.
func TestFix_NoAgent(t *testing.T) {
	w := newWorld(t)
	x := w.ready()
	w.agents.Disconnect("east")
	w.exec("UPDATE agents SET closed_at = now(), last_seen_at = now() - interval '1 hour'")
	_, err := w.propose(w.Fixer, "somebody", x.Version)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrBusy)
	assert.Empty(t, w.git.PullRequests())
	assert.NotEqual(t, "Sending", w.fix().Reason, "it can be asked for again")
}

func TestFix_NoWorkload(t *testing.T) {
	w := newWorld(t)
	w.exec("UPDATE alerts SET name = '', kind = '', api_group = ''")
	x := w.fix()
	assert.Equal(t, NotPossible, x.State)
	assert.Equal(t, "NoWorkload", x.Reason)
	none, err := w.Fix(t.Context(), visible.Everything(), "none")
	require.NoError(t, err)
	assert.Nil(t, none)
}

func TestOutcome(t *testing.T) {
	after := []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{
		Limits: values("1", "1Gi"),
	}}}
	signals := func(name string, kills int32) []autoscalingv1alpha1.ContainerSignals {
		return []autoscalingv1alpha1.ContainerSignals{{Name: name, OOMKills: &kills}}
	}
	for name, tt := range map[string]struct {
		v    *autoscalingv1alpha1.ChangeVerification
		want Outcome
	}{
		"not known yet":    {nil, Waiting},
		"not live":         {&autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationAwaitingRollout}, Waiting},
		"observed":         {&autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationObserving}, Waiting},
		"killed again":     {&autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationVerified, After: signals("app", 1)}, DidNotHelp},
		"another one died": {&autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationVerified, After: signals("other", 1)}, Helped},
		"verified":         {&autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationVerified, After: signals("app", 0)}, Helped},
		"slowed down":      {&autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationVerified, After: []autoscalingv1alpha1.ContainerSignals{{Name: "app", CPUThrottledPercent: new(int32(40))}}}, DidNotHelp},
		"worse":            {&autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationRegressed}, DidNotHelp},
		"another phase":    {&autoscalingv1alpha1.ChangeVerification{Phase: "Skipped"}, Unclear},
	} {
		t.Run(name, func(t *testing.T) {
			got, text := outcomeOf(&autoscalingv1alpha1.ChangeRecord{Verification: tt.v}, after)
			assert.Equal(t, tt.want, got)
			assert.NotEmpty(t, text)
		})
	}
}

// TestFix_MoreThanItIsAbout has a CPU request that a normal analysis raises in the same pull request.
func TestFix_MoreThanItIsAbout(t *testing.T) {
	const noCPULimit = "limits:\n              memory: 512Mi"
	for name, first := range map[string]bool{"before the fix": true, "after the fix": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, func(w *world) {
				values := &w.workload.Spec.Template.Spec.Containers[0].Resources
				values.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")}
				w.git.SetFile("main", "web.yaml", strings.Replace(manifest, "limits:\n              cpu: 500m\n              memory: 512Mi", noCPULimit, 1))
			})
			busy := func() {
				w.usage.CPU = 0.55
				w.exec("UPDATE tailoring_status SET status = (status::jsonb - 'lastPRUpdateTime')::json")
				w.analyze()
			}
			if first {
				w.signal(map[string]float64{"oom_kills": 0, "oom_events": 0})
				busy()
				w.signal(map[string]float64{"oom_kills": 1, "oom_events": 1})
			}
			x := w.ready()
			assert.Nil(t, x.After[0].Requests.CPU, "the fix isn't about it")
			_, err := w.propose(w.Fixer, "somebody", x.Version)
			require.NoError(t, err)
			if !first {
				busy()
			}
			require.Len(t, w.git.PullRequests(), 1)
			cpu := regexp.MustCompile(`cpu: (\w+)`).FindStringSubmatch(w.file())[1]
			require.NotEqual(t, "500m", cpu)
			more := "The pull request has more than this fix asked for by now: a CPU request of " + cpu + ", up from 500m, for the container app"
			assert.Contains(t, w.git.Body(1), "\n- "+more+"\n")
			for _, x := range []*Fix{w.fix(), w.again()} {
				assert.Equal(t, AlreadyOpen, x.State, x.Message)
				require.Len(t, x.After, 1)
				assert.Equal(t, cpu, x.After[0].Requests.CPU.String())
				assert.Equal(t, "500m", x.Before[0].Requests.CPU.String())
				assert.Equal(t, "615Mi", x.After[0].Limits.Memory.String())
				assert.Contains(t, x.Message, ". "+more)
				now := x.After[0].Requests.CPU.AsApproximateFloat64()
				assert.InDelta(t, 2*730*((now-0.5)*0.04+float64(615-512)/1024*0.005), x.Cost.Difference, 0.01, "it costs something too")
			}
		})
	}
}
