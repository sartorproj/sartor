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

package integrationenv

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	"github.com/sartorproj/sartor/internal/metrics/prometheus"
)

const (
	appsNamespace  = "example-apps"
	storyNamespace = "example-story"
	mebibyte       = 1 << 20
	// stepTimeout covers the 5 minute steps of the queries: what happened now
	// is visible from the next full step on.
	stepTimeout = 8 * time.Minute
)

// sources returns Sartor's clients of the two real backends, which got the
// same metrics from the same targets.
func sources(t *testing.T, c client.Client) map[string]metrics.Source {
	t.Helper()
	prom, err := prometheus.NewClient(prometheus.Config{URL: nodePort(t, c, 30090), ClusterLabel: "cluster"})
	require.NoError(t, err)
	click, err := clickhouse.NewClient(clickhouse.Config{
		URL: nodePort(t, c, 30123), Username: "sartor", Password: credential(t, c, "clickhouse-password"),
		Preset: clickhouse.PresetPrometheusNames, ClusterAttribute: "cluster",
	})
	require.NoError(t, err)
	return map[string]metrics.Source{"Prometheus": prom, "ClickHouse": click}
}

// TestMetricsSources reads a workload with steady usage from both backends.
func TestMetricsSources(t *testing.T) {
	c := cluster(t)
	w := metrics.Workload{Kind: metrics.KindDeployment, Name: "example-api", Cluster: testCluster}
	for name, source := range sources(t, c) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, source.CheckConnection(t.Context()))

			eventually(t, "the state is known", 2*time.Minute, func(ctx context.Context) error {
				state, err := source.GetWorkloadState(ctx, appsNamespace, w)
				if err != nil {
					return err
				}
				if !state.Exists || state.Pods != 2 || state.Replicas == nil || *state.Replicas != 2 {
					return fmt.Errorf("unexpected state %+v", state)
				}
				api := state.Containers["api"]
				if api.Requests.Memory == nil || api.Requests.Memory.Cmp(resource.MustParse("96Mi")) != 0 {
					return fmt.Errorf("unexpected resources %+v", api)
				}
				return nil
			})
			nodeMemory, err := source.GetLargestNodeMemory(t.Context(), testCluster)
			require.NoError(t, err)
			require.NotNil(t, nodeMemory)
			assert.Positive(t, nodeMemory.Value())

			eventually(t, "usage is known", stepTimeout, func(ctx context.Context) error {
				usage, err := source.GetContainerMetrics(ctx, appsNamespace, w, time.Hour)
				if err != nil {
					return err
				}
				if len(usage) != 1 || usage[0].ContainerName != "api" || usage[0].P99Memory == nil {
					return fmt.Errorf("unexpected usage %+v", usage)
				}
				// The container holds 40 MiB.
				if used := usage[0].P99Memory.Value() / mebibyte; used < 40 || used > 60 {
					return fmt.Errorf("it uses %d MiB", used)
				}
				return nil
			})

			other := w
			other.Cluster = "other-cluster"
			state, err := source.GetWorkloadState(t.Context(), appsNamespace, other)
			require.NoError(t, err)
			assert.False(t, state.Exists, "the same workload of another cluster")
		})
	}
	t.Run("ClickHouse with a wrong password", func(t *testing.T) {
		const wrong = "a-wrong-password"
		click, err := clickhouse.NewClient(clickhouse.Config{URL: nodePort(t, c, 30123), Username: "sartor", Password: wrong})
		require.NoError(t, err)
		err = click.CheckConnection(t.Context())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), wrong)
	})
}

// TestAlertStory follows a bad rollout through the real tools: the container is
// OOM-killed, Prometheus fires, Alertmanager delivers to Sartor, which finds the
// workload, and both metrics backends know about the kill and the rollout before
// it. People get one message in Slack for each alert, with the change that caused
// it, and can read the logs of the container that was killed. Sartor is replaced
// while the alerts fire, and is away when they end.
func TestAlertStory(t *testing.T) {
	c := cluster(t)
	s := newSartor(t, c, "--role", "viewer")
	chat := newFakeChat(t, c, s.token, s.workflow)
	t.Cleanup(func() { s.checkLogs() })

	require.NoError(t, client.IgnoreAlreadyExists(c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: storyNamespace}})))
	name := "example-worker"
	require.NoError(t, deploy(t.Context(), c, name, 8, "64Mi"))
	key := client.ObjectKey{Namespace: storyNamespace, Name: name}
	t.Cleanup(func() {
		_ = c.Delete(context.Background(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: storyNamespace, Name: name}})
	})
	rolledOut(t, c, key)
	s.recording(t)

	changed := time.Now().Truncate(time.Second)
	prometheusAddress := nodePort(t, c, 30090)
	t.Cleanup(func() { s.recordAlerts(t, prometheusAddress, changed) })
	require.NoError(t, deploy(t.Context(), c, name, 48, "24Mi"))
	fired := map[string]alert{}
	eventually(t, "both alerts arrived", 3*time.Minute, func(ctx context.Context) error {
		found, err := s.alerts(ctx, alertFiring, changed)
		if err == nil && len(found) != 2 {
			err = fmt.Errorf("%d alerts fire", len(found))
		}
		// The agent sends new workloads every 10 seconds. An alert that is faster gets
		// its workload when it is repeated.
		for title, a := range found {
			if err == nil && a.Unmatched != "" {
				err = fmt.Errorf("%s: %s", title, a.Unmatched)
			}
		}
		fired = found
		return err
	})
	started := fired[outOfMemory].Signals[0].StartsAt
	for title, labels := range map[string]map[string]string{
		outOfMemory: {"severity": "critical", "cluster": testCluster},
		// This one says no cluster. The settings of Sartor do.
		restarted: {"severity": "warning"},
	} {
		a, ok := fired[title]
		require.True(t, ok, "%s is among %v", title, fired)
		assert.Equal(t, "alertmanager", a.Receiver)
		assert.Equal(t, labels["severity"], a.Severity)
		assert.Equal(t, testCluster, a.Cluster)
		assert.Equal(t, workloadIdentity{Cluster: testCluster, Namespace: storyNamespace, Group: "apps", Kind: "Deployment", Name: name}, a.Workload)
		assert.Empty(t, a.Unmatched)
		require.Len(t, a.Signals, 1)
		signal := a.Signals[0]
		assert.NotEmpty(t, signal.Fingerprint)
		assert.True(t, signal.StartsAt.After(changed), "the alert started after the change")
		assert.Contains(t, signal.Labels["pod"], name)
		delete(signal.Labels, "pod")
		labels["alertname"], labels["namespace"], labels["container"] = title, storyNamespace, "worker"
		assert.Equal(t, labels, signal.Labels)
	}
	var receiver integrationStatus
	require.NoError(t, s.request(t.Context(), http.MethodGet, "/api/v2/integrations/alertmanager", &receiver))
	assert.Equal(t, "connected", receiver.State, receiver.Message)

	t.Run("cause", func(t *testing.T) {
		s.skipWithout(t, "/api/v2/alerts/"+fired[outOfMemory].ID+"/evidence")
		for _, a := range fired {
			chat.told(t, a, s.explained(t, a, changed))
		}
	})
	t.Run("logs", func(t *testing.T) {
		operator := s.with(newKey(t, "--role", "operator"))
		operator.skipWithout(t, "/api/v2/alerts/"+fired[outOfMemory].ID+"/logs")
		s.checkLogsOfWorker(t, operator, fired[outOfMemory])
	})

	s.checkLogs() // They go with the pod.
	s.replace(t)

	t.Run("evidence", func(t *testing.T) {
		w := metrics.Workload{Kind: metrics.KindDeployment, Name: name, Cluster: testCluster}
		for backend, source := range sources(t, c) {
			t.Run(backend, func(t *testing.T) {
				t.Parallel()
				eventually(t, "the kill is known", stepTimeout, func(ctx context.Context) error {
					signals, err := source.(metrics.SafetySignalReader).GetSafetySignals(ctx, storyNamespace, w, time.Hour)
					if err != nil {
						return err
					}
					s := signals["worker"]
					if s.OOMKills == nil || *s.OOMKills < 1 || s.Restarts == nil || *s.Restarts < 1 {
						return fmt.Errorf("unexpected signals %+v", s)
					}
					if s.OOMKillMemory == nil || math.Abs(*s.OOMKillMemory-24*mebibyte) > 1 {
						return fmt.Errorf("unexpected memory at the kill %+v", s)
					}
					return nil
				})
				window, err := source.(metrics.WindowSignalReader).GetWindowSignals(t.Context(), storyNamespace, w, time.Hour, 0)
				require.NoError(t, err)
				require.NotNil(t, window.LastRollout)
				assert.False(t, window.LastRollout.Before(changed), "the bad version was created at %s, not before %s", window.LastRollout, changed)
				assert.True(t, window.LastRollout.Before(started), "the rollout came before the alert")
			})
		}
	})

	// Alertmanager repeats every 15 seconds.
	eventually(t, "the alerts were repeated to the new server", 4*time.Minute, func(ctx context.Context) error {
		found, err := s.alerts(ctx, alertFiring, changed)
		if err != nil {
			return err
		}
		for title, a := range fired {
			if found[title].ID == "" || found[title].Signals[0].SeenCount < a.Signals[0].SeenCount+2 {
				return fmt.Errorf("unexpected alert %+v", found[title])
			}
			same(t, a, found[title])
		}
		return nil
	})

	// Sartor is away while the alerts end, so Alertmanager has to try again.
	s.checkLogs()
	s.scale(t, 0)
	require.NoError(t, deploy(t.Context(), c, name, 8, "64Mi"))
	rolledOut(t, c, key)
	eventually(t, "nothing fires in Prometheus", 3*time.Minute, func(ctx context.Context) error {
		return quiet(ctx, prometheusAddress)
	})
	time.Sleep(15 * time.Second) // Alertmanager's attempts now all fail.
	s.scale(t, 1)
	eventually(t, "the alerts were resolved", 3*time.Minute, func(ctx context.Context) error {
		found, err := s.alerts(ctx, alertResolved, changed)
		if err != nil {
			return err
		}
		for title, a := range fired {
			ended := found[title]
			if ended.ID != a.ID {
				return fmt.Errorf("%s isn't among %v", title, found)
			}
			same(t, a, ended)
			if assert.NotNil(t, ended.EndedAt) {
				assert.True(t, ended.EndedAt.After(a.Signals[0].StartsAt))
			}
			assert.Equal(t, alertResolved, ended.Signals[0].State)
		}
		return nil
	})
	t.Run("messages", func(t *testing.T) {
		// What people hear about an alert came together with its evidence.
		s.skipWithout(t, "/api/v2/alerts/"+fired[outOfMemory].ID+"/evidence")
		for _, a := range fired {
			chat.over(t, a)
		}
	})
	still, err := s.alerts(t.Context(), alertFiring, changed)
	require.NoError(t, err)
	assert.Empty(t, still)

	var all struct {
		Items []alert `json:"items"`
	}
	require.NoError(t, s.request(t.Context(), http.MethodGet, "/api/v2/alerts?pageSize=100", &all))
	for _, a := range all.Items {
		assert.NotContains(t, a.Title, "Watchdog", "it always fires and isn't about anything")
	}
}

// chatChannel is SARTOR_SLACK_CHANNEL of sartor/server.yaml.
const chatChannel = "C0EXAMPLE9"

// workerLog is in the log of the container that is killed, followed by a password.
const (
	workerLog      = "Reading the whole input at once"
	workerPassword = "invented-for-this-test"
)

type evidence struct {
	Cause struct {
		Confidence string `json:"confidence"`
		Summary    string `json:"summary"`
		Change     string `json:"change"`
	} `json:"cause"`
	Changes struct {
		Items []recordedChange `json:"items"`
	} `json:"changes"`
	Logs struct {
		Status string `json:"status"`
		Lines  int    `json:"lines"`
	} `json:"logs"`
}

type recordedChange struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	At       time.Time        `json:"at"`
	Workload workloadIdentity `json:"workload"`
	Fields   []struct {
		Path   string `json:"path"`
		Before string `json:"before"`
		After  string `json:"after"`
	} `json:"fields"`
}

// explained checks that the evidence says that the rollout after changed is the
// likely cause, and returns how it says so.
func (s *sartor) explained(t *testing.T, a alert, changed time.Time) string {
	t.Helper()
	var e evidence
	read := func(ctx context.Context) error {
		e = evidence{}
		return s.request(ctx, http.MethodGet, "/api/v2/alerts/"+a.ID+"/evidence", &e)
	}
	eventually(t, a.Title+" has a cause and logs", 3*time.Minute, func(ctx context.Context) error {
		err := read(ctx)
		if err == nil && (e.Cause.Change == "" || e.Logs.Status != "ready") {
			err = fmt.Errorf("the evidence is %+v", e)
		}
		return err
	})
	// The rest of the story is worth a look even if this is wrong.
	for end := time.Now().Add(30 * time.Second); e.Cause.Confidence != "likely" && time.Now().Before(end); time.Sleep(2 * time.Second) {
		require.NoError(t, read(t.Context()))
	}
	assert.Equal(t, "likely", e.Cause.Confidence, "the cause is %+v", e.Cause)
	assert.Positive(t, e.Logs.Lines)
	i := slices.IndexFunc(e.Changes.Items, func(c recordedChange) bool { return c.ID == e.Cause.Change })
	require.GreaterOrEqual(t, i, 0, "the change is among %+v", e.Changes.Items)
	change := e.Changes.Items[i]
	assert.Equal(t, "spec", change.Type)
	assert.Equal(t, a.Workload, change.Workload)
	assert.False(t, change.At.Before(changed), "it is the bad rollout, not the one before")
	limit := map[string]string{}
	for _, f := range change.Fields {
		if strings.HasSuffix(f.Path, "limits.memory") {
			limit[f.Before] = f.After
		}
	}
	assert.Equal(t, map[string]string{"64Mi": "24Mi"}, limit, "%+v", change.Fields)
	word := map[string]string{"likely": "Likely", "possible": "Possible"}[e.Cause.Confidence]
	require.NotEmpty(t, word, "the cause is %+v", e.Cause)
	return word + " cause: " + e.Cause.Summary
}

// alert returns the messages about an alert, and what was said in their threads.
func (f *fakeChat) alert(a alert) (posts, answers []chatRequest) {
	for _, r := range f.about(a.Title) {
		if r.channel == chatChannel && r.path == slackPost && r.thread == "" {
			posts = append(posts, r)
		}
	}
	for _, r := range f.about(chatChannel) {
		if r.path == slackPost && slices.ContainsFunc(posts, func(p chatRequest) bool { return p.ts == r.thread }) {
			answers = append(answers, r)
		}
	}
	return posts, answers
}

// told waits until the message about an alert names its cause. It can be sent
// before the cause is known, and changes then.
func (f *fakeChat) told(t *testing.T, a alert, cause string) {
	t.Helper()
	eventually(t, "people know the cause of "+a.Title, time.Minute, func(context.Context) error {
		for _, r := range f.about(a.Title) {
			if r.channel == chatChannel && r.thread == "" && strings.Contains(r.body, cause) {
				return nil
			}
		}
		return fmt.Errorf("%q isn't in %+v", cause, f.about(a.Title))
	})
}

// over checks, at the end, that there was one message about an alert and one
// answer to it, which says that it is over.
func (f *fakeChat) over(t *testing.T, a alert) {
	t.Helper()
	eventually(t, "people heard once of "+a.Title, time.Minute, func(context.Context) error {
		if posts, answers := f.alert(a); len(posts) != 1 || len(answers) != 1 || !strings.Contains(answers[0].body, "It is over") {
			return fmt.Errorf("the messages are %+v, and the answers %+v", posts, answers)
		}
		return nil
	})
	for _, r := range f.about(a.Title) {
		assert.NotContains(t, r.body, workerLog, "logs are never in messages")
	}
}

// checkLogsOfWorker reads the logs of the container that was killed.
func (s *sartor) checkLogsOfWorker(t *testing.T, operator *sartor, a alert) {
	t.Helper()
	path := "/api/v2/alerts/" + a.ID + "/logs"
	assert.ErrorContains(t, s.request(t.Context(), http.MethodGet, path, nil), "403", "a viewer can't read logs")
	var logs struct {
		Status string `json:"status"`
		Items  []struct {
			Pod       string `json:"pod"`
			Container string `json:"container"`
			Redacted  int    `json:"redacted"`
			Lines     []struct {
				Text string `json:"text"`
			} `json:"lines"`
		} `json:"items"`
	}
	// While Kubernetes waits to start the container again, its current log is that
	// of the one that was killed. After that it is the previous one.
	eventually(t, "the logs of "+a.Title+" are ready", 2*time.Minute, func(ctx context.Context) error {
		logs.Status, logs.Items = "", nil
		if err := operator.request(ctx, http.MethodGet, path, &logs); err != nil {
			return err
		}
		if logs.Status != "ready" {
			return fmt.Errorf("status is %q", logs.Status)
		}
		return nil
	})
	killed := false
	for _, item := range logs.Items {
		assert.Equal(t, "worker", item.Container)
		var text strings.Builder
		for _, line := range item.Lines {
			text.WriteString(line.Text + "\n")
		}
		assert.NotContains(t, text.String(), workerPassword)
		if strings.Contains(text.String(), workerLog) {
			killed = true
			assert.Contains(t, a.Signals[0].Labels["pod"]+a.Title, item.Pod)
			assert.Positive(t, item.Redacted)
		}
	}
	assert.True(t, killed, "the log of the killed container is among %+v", logs.Items)
}

const (
	alertFiring   = "firing"
	alertResolved = "resolved"
	// The names of the rules in metrics/prometheus.yaml.
	outOfMemory = "ContainerOutOfMemory"
	restarted   = "ContainerRestarted"
)

type workloadIdentity struct {
	Cluster, Namespace, Group, Kind, Name string
}

// alert is one of Sartor's API.
type alert struct {
	ID         string           `json:"id"`
	Receiver   string           `json:"receiver"`
	State      string           `json:"state"`
	Severity   string           `json:"severity"`
	Title      string           `json:"title"`
	Cluster    string           `json:"cluster"`
	Workload   workloadIdentity `json:"workload"`
	Unmatched  string           `json:"unmatched"`
	Generation int              `json:"generation"`
	OpenedAt   time.Time        `json:"openedAt"`
	EndedAt    *time.Time       `json:"endedAt"`
	Signals    []alertSignal    `json:"signals"`
}

type alertSignal struct {
	Fingerprint string            `json:"fingerprint"`
	State       string            `json:"state"`
	Labels      map[string]string `json:"labels"`
	StartsAt    time.Time         `json:"startsAt"`
	SeenCount   int               `json:"seenCount"`
}

// alerts returns the alerts of the story with the state by the name of their
// rule, without those of an earlier run. Two of the same rule are an error.
func (s *sartor) alerts(ctx context.Context, state string, since time.Time) (map[string]alert, error) {
	var list struct {
		Items []alert `json:"items"`
	}
	path := "/api/v2/alerts?pageSize=100&state=" + state + "&since=" + since.UTC().Format(time.RFC3339)
	if err := s.request(ctx, http.MethodGet, path, &list); err != nil {
		return nil, err
	}
	found := map[string]alert{}
	for _, item := range list.Items {
		var a alert
		if err := s.request(ctx, http.MethodGet, "/api/v2/alerts/"+item.ID, &a); err != nil {
			return nil, err
		}
		// An alert that fires again within 30 minutes still has its old signals.
		a.Signals = slices.DeleteFunc(a.Signals, func(s alertSignal) bool { return s.StartsAt.Before(since) })
		if len(a.Signals) == 0 {
			continue
		}
		labels := a.Signals[0].Labels
		if labels["namespace"] != storyNamespace {
			continue
		}
		rule := labels["alertname"]
		if _, twice := found[rule]; twice {
			return nil, fmt.Errorf("there are two alerts of %s", rule)
		}
		found[rule] = a
	}
	return found, nil
}

// same checks that a repetition or the end didn't make another alert.
func same(t *testing.T, before, now alert) {
	t.Helper()
	assert.Equal(t, before.ID, now.ID)
	assert.Equal(t, before.Generation, now.Generation)
	assert.Equal(t, before.OpenedAt, now.OpenedAt)
	assert.Equal(t, before.Workload, now.Workload)
	if assert.Len(t, now.Signals, 1) {
		assert.Equal(t, before.Signals[0].Fingerprint, now.Signals[0].Fingerprint)
	}
}

// quiet returns an error while an alert of the story fires in Prometheus.
func quiet(ctx context.Context, address string) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address+"/api/v1/alerts", nil)
	if err != nil {
		return err
	}
	answer, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer func() { _ = answer.Body.Close() }()
	var active struct {
		Status string `json:"status"`
		Data   struct {
			Alerts []struct {
				Labels map[string]string `json:"labels"`
			} `json:"alerts"`
		} `json:"data"`
	}
	if err := json.NewDecoder(answer.Body).Decode(&active); err != nil {
		return err
	}
	if active.Status != "success" {
		return fmt.Errorf("the answer of Prometheus is %q", active.Status)
	}
	for _, a := range active.Data.Alerts {
		if a.Labels["namespace"] == storyNamespace {
			return fmt.Errorf("%s still fires", a.Labels["alertname"])
		}
	}
	return nil
}

// deploy creates or changes a Deployment whose container takes megabytes of
// memory again and again.
func deploy(ctx context.Context, c client.Client, name string, megabytes int, limit string) error {
	var base appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: appsNamespace, Name: "example-api"}, &base); err != nil {
		return err
	}
	labels := map[string]string{"app": name}
	memory := corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(limit)}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: storyNamespace, Name: name},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: new(int64),
					Containers: []corev1.Container{{
						Name:  "worker",
						Image: base.Spec.Template.Spec.Containers[0].Image,
						Command: []string{"sh", "-c", fmt.Sprintf(
							"echo '%s, password=%s'; while dd if=/dev/zero of=/dev/null bs=%dM count=1; do sleep 2; done; exit 1", workerLog, workerPassword, megabytes)},
						Resources: corev1.ResourceRequirements{Requests: memory, Limits: memory},
					}},
				},
			},
		},
	}
	err := c.Create(ctx, d)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	var current appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKeyFromObject(d), &current); err != nil {
		return err
	}
	current.Spec.Template = d.Spec.Template
	return c.Update(ctx, &current)
}
