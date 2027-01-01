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
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/integration"
)

const (
	// logsNamespace is one that the agent reads logs in, and quietNamespace isn't.
	logsNamespace  = "example-logs"
	quietNamespace = "example-quiet"
	logWorkload    = "example-web"
	logContainer   = "app"
	// bareCluster has no agent.
	bareCluster = "example-bare"
	// fromKubernetes is what the container writes itself, and the services don't have.
	fromKubernetes = "written by the container"
)

// alertLogs is what the API says about the logs of an alert.
type alertLogs struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Items   []struct {
		Pod       string     `json:"pod"`
		Container string     `json:"container"`
		Previous  bool       `json:"previous"`
		Source    string     `json:"source"`
		Redacted  int        `json:"redacted"`
		ExpiresAt *time.Time `json:"expiresAt"`
		Lines     []struct {
			Text string `json:"text"`
		} `json:"lines"`
	} `json:"items"`
}

// visibleIn writes lines and waits until they can be read, which the collector doesn't. A
// service without them isn't asked again for 10 minutes.
func visibleIn(store logStore) func(*testing.T, []logLine) {
	return func(t *testing.T, lines []logLine) {
		t.Helper()
		store.write(t, lines)
		reader := store.reader(t, nil)
		eventually(t, "the lines are there", time.Minute, func(ctx context.Context) error {
			for _, l := range lines {
				got, err := reader.Logs(ctx, integration.LogQuery{
					Cluster: l.cluster, Namespace: l.namespace, Pods: []string{l.pod}, Container: l.container, From: l.at.Add(-time.Second), To: l.at.Add(time.Second),
				})
				if err == nil && !slices.ContainsFunc(got.Lines, func(g integration.LogLine) bool { return g.Time.Equal(l.at) }) {
					err = fmt.Errorf("the line of %s isn't there", l.at)
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
}

func (l alertLogs) text() string {
	var out strings.Builder
	for _, item := range l.Items {
		for _, line := range item.Lines {
			out.WriteString(line.Text + "\n")
		}
	}
	return out.String()
}

// logAlerts has a workload in two namespaces, and alerts about it.
type logAlerts struct {
	*sartor

	loki, clickhouse func(*testing.T, []logLine)
}

// TestAlertLogSources reads logs for alerts with the real agent, Loki and ClickHouse: the
// services are only asked for what the agent can't read.
func TestAlertLogSources(t *testing.T) {
	c := cluster(t)
	a := &logAlerts{
		sartor: newSartor(t, c, "--role", "operator"), loki: toLoki(nodePort(t, c, 30310), "labels", "cluster", "namespace", "pod", "container"),
		clickhouse: visibleIn(logStores(t, c)["ClickHouse with the collector"]),
	}
	t.Cleanup(a.checkLogs)
	a.recording(t)
	for _, in := range []string{logsNamespace, quietNamespace} {
		a.deploy(t, in)
	}

	t.Run("running pod", func(t *testing.T) {
		pod := a.pod(t, logsNamespace)
		a.loki(t, a.lines(logsNamespace, pod, "only in Loki"))
		logs := a.read(t, a.fire(t, logsNamespace, pod), "ready")
		require.Len(t, logs.Items, 1, logs.Message)
		assert.Equal(t, "agent", logs.Items[0].Source)
		assert.Contains(t, logs.text(), fromKubernetes)
		assert.NotContains(t, logs.text(), "only in Loki")
		a.deleted(t) // The others need one without these lines.
	})
	t.Run("deleted pod", func(t *testing.T) {
		pod := a.deleted(t)
		a.loki(t, a.lines(logsNamespace, pod, "the last words", "password="+workerPassword))
		logs := a.read(t, a.fire(t, logsNamespace, pod), "ready")
		a.from(t, logs, "loki", pod, "the last words")
	})
	t.Run("logs off", func(t *testing.T) {
		pod := a.pod(t, quietNamespace)
		a.clickhouse(t, a.lines(quietNamespace, pod, "the agent doesn't read this", "password="+workerPassword))
		logs := a.read(t, a.fire(t, quietNamespace, pod), "ready")
		a.from(t, logs, "clickhouse", pod, "the agent doesn't read this")
	})
	t.Run("no agent", func(t *testing.T) {
		// The controller reports workloads like this from a cluster without an agent.
		a.sql(t, "INSERT INTO clusters (name) VALUES ('"+bareCluster+"') ON CONFLICT DO NOTHING")
		a.sql(t, "INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, '"+logsNamespace+"', 'apps', 'Deployment', '"+
			logWorkload+"', '' FROM clusters WHERE name = '"+bareCluster+"' ON CONFLICT DO NOTHING")
		pod := a.deleted(t)
		lines := a.lines(logsNamespace, pod, "nobody else reads this", "password="+workerPassword)
		for i := range lines {
			lines[i].cluster = bareCluster
		}
		a.clickhouse(t, append(a.lines(logsNamespace, pod, "of another cluster"), lines...))
		id := a.fireIn(t, bareCluster, logsNamespace, pod)
		a.from(t, a.read(t, id, "ready"), "clickhouse", pod, "nobody else reads this")
	})
	t.Run("service down", func(t *testing.T) {
		pod := a.deleted(t)
		a.scale(t, "integration-env/loki", 0)
		id := a.fire(t, logsNamespace, pod)
		logs := a.read(t, id, "gone")
		assert.Empty(t, logs.Items)
		assert.Contains(t, logs.Message, "Loki could not be asked: ")
		assert.Contains(t, logs.Message, "ClickHouse has no lines of "+pod+"/"+logContainer)
		assert.NotContains(t, logs.Message, "://")

		a.scale(t, "integration-env/loki", 1)
		a.loki(t, a.lines(logsNamespace, pod, "there again", "password="+workerPassword))
		a.from(t, a.read(t, id, "ready"), "loki", pod, "there again")
	})
	t.Run("agent away", func(t *testing.T) {
		pod := a.pod(t, logsNamespace)
		a.scale(t, "sartor-agent/sartor-agent", 0)
		defer func() {
			a.scale(t, "sartor-agent/sartor-agent", 1)
			a.recording(t)
		}()
		a.loki(t, a.lines(logsNamespace, pod, "without an agent", "password="+workerPassword))
		id := a.fire(t, logsNamespace, pod)
		time.Sleep(15 * time.Second)
		assert.Empty(t, a.read(t, id, "pending", "unavailable").Items, "it may come back in a moment")
		// Nobody wants to wait for 5 minutes.
		a.sql(t, "UPDATE agents SET last_seen_at = now() - interval '6 minutes'")
		a.from(t, a.read(t, id, "ready"), "loki", pod, "without an agent")
	})
}

func (a *logAlerts) sql(t *testing.T, statement string) {
	t.Helper()
	a.kubectl(t.Context(), "exec", "deployment/postgresql", "--", "psql", "--username=sartor", "--dbname=sartor", "--set=ON_ERROR_STOP=1", "--command", statement)
}

// from checks that the logs are these two lines of a service, without the password.
func (a *logAlerts) from(t *testing.T, logs alertLogs, source, pod, line string) {
	t.Helper()
	require.Len(t, logs.Items, 1, logs.Message)
	item := logs.Items[0]
	assert.Equal(t, []any{source, pod, logContainer, false, 1}, []any{item.Source, item.Pod, item.Container, item.Previous, item.Redacted})
	assert.Equal(t, line+"\npassword=REDACTED\n", logs.text())
	assert.NotNil(t, item.ExpiresAt, "it is stored")
	assert.NotContains(t, logs.Message, workerPassword)
}

// lines are of the last seconds, as those before an alert are.
func (a *logAlerts) lines(in, pod string, texts ...string) []logLine {
	out := make([]logLine, 0, len(texts))
	for i, text := range texts {
		at := time.Now().Add(-time.Minute + time.Duration(i)*time.Second)
		out = append(out, logLine{at: at, cluster: testCluster, namespace: in, pod: pod, container: logContainer, text: text})
	}
	return out
}

// fire sends an alert like Alertmanager, and returns its id.
func (a *logAlerts) fire(t *testing.T, in, pod string) string {
	t.Helper()
	return a.fireIn(t, testCluster, in, pod)
}

func (a *logAlerts) fireIn(t *testing.T, cluster, in, pod string) (id string) {
	t.Helper()
	name := "ExampleLogs" + fmt.Sprint(time.Now().UnixNano())
	labels := map[string]string{"alertname": name, "cluster": cluster, "namespace": in, "deployment": logWorkload, "pod": pod, "container": logContainer}
	started, sent := time.Now().Add(-5*time.Minute/2), 0
	eventually(t, "the alert has its workload", time.Minute, func(ctx context.Context) error {
		// The agent sends new workloads every 10 seconds, and an alert gets its own when it is
		// repeated. The same delivery within a minute would be ignored.
		sent++
		postJSON(t, a.address+"/api/v2/alert-receivers/alertmanager", map[string]string{"Authorization": "Bearer " + a.alertToken}, map[string]any{
			"version": "4", "groupKey": name, "status": "firing", "receiver": "sartor", "groupLabels": labels, "commonLabels": labels,
			"alerts": []any{map[string]any{"status": "firing", "labels": labels, "annotations": map[string]string{"description": fmt.Sprint("sent ", sent)}, "startsAt": started, "fingerprint": name[len(name)-16:]}},
		})
		var list struct {
			Items []struct {
				ID       string           `json:"id"`
				Title    string           `json:"title"`
				Workload workloadIdentity `json:"workload"`
			} `json:"items"`
		}
		if err := a.request(ctx, http.MethodGet, "/api/v2/alerts?pageSize=100", &list); err != nil {
			return err
		}
		for _, item := range list.Items {
			if item.Title == name && item.Workload.Name == logWorkload {
				id = item.ID
				return nil
			}
		}
		return errors.New("it isn't there")
	})
	return id
}

// read waits until the logs have one of these statuses.
func (a *logAlerts) read(t *testing.T, id string, statuses ...string) (logs alertLogs) {
	t.Helper()
	eventually(t, "the logs are "+strings.Join(statuses, " or "), 3*time.Minute, func(ctx context.Context) error {
		logs = alertLogs{}
		if err := a.request(ctx, http.MethodGet, "/api/v2/alerts/"+id+"/logs", &logs); err != nil {
			return err
		}
		for _, status := range statuses {
			if logs.Status == status {
				return nil
			}
		}
		return fmt.Errorf("status is %q: %s", logs.Status, logs.Message)
	})
	return logs
}

func (a *logAlerts) scale(t *testing.T, deployment string, replicas int32) {
	t.Helper()
	in, name, _ := strings.Cut(deployment, "/")
	key := client.ObjectKey{Namespace: in, Name: name}
	var d appsv1.Deployment
	require.NoError(t, a.c.Get(context.Background(), key, &d))
	d.Spec.Replicas = &replicas
	require.NoError(t, a.c.Update(context.Background(), &d))
	rolledOut(t, a.c, key)
}

// deploy creates the workload in a namespace.
func (a *logAlerts) deploy(t *testing.T, in string) {
	t.Helper()
	require.NoError(t, client.IgnoreAlreadyExists(a.c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: in}})))
	var base appsv1.Deployment
	require.NoError(t, a.c.Get(t.Context(), client.ObjectKey{Namespace: appsNamespace, Name: "example-api"}, &base))
	labels := map[string]string{"app": logWorkload}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: in, Name: logWorkload},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: new(int64),
					Containers: []corev1.Container{{
						Name: logContainer, Image: base.Spec.Template.Spec.Containers[0].Image,
						Command: []string{"sh", "-c", "echo '" + fromKubernetes + "'; while :; do sleep 1; done"},
					}},
				},
			},
		},
	}
	require.NoError(t, client.IgnoreAlreadyExists(a.c.Create(t.Context(), d)))
	t.Cleanup(func() { _ = a.c.Delete(context.Background(), d) })
	rolledOut(t, a.c, client.ObjectKeyFromObject(d))
}

func (a *logAlerts) pod(t *testing.T, in string) string {
	t.Helper()
	var list corev1.PodList
	require.NoError(t, a.c.List(t.Context(), &list, client.InNamespace(in), client.MatchingLabels{"app": logWorkload}))
	for _, pod := range list.Items {
		if pod.DeletionTimestamp == nil {
			return pod.Name
		}
	}
	require.Fail(t, "there is no pod")
	return ""
}

// deleted deletes the pod and returns its name.
func (a *logAlerts) deleted(t *testing.T) string {
	t.Helper()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: logsNamespace, Name: a.pod(t, logsNamespace)}}
	require.NoError(t, a.c.Delete(t.Context(), pod))
	eventually(t, "the pod is gone", time.Minute, func(ctx context.Context) error {
		if err := a.c.Get(ctx, client.ObjectKeyFromObject(pod), pod); err == nil {
			return errors.New("it is still there")
		}
		return nil
	})
	rolledOut(t, a.c, client.ObjectKey{Namespace: logsNamespace, Name: logWorkload})
	return pod.Name
}
