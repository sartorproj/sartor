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

// Package keda runs the agent and the server against a real KEDA. See TESTING.md for
// how to start the test clusters; without them the tests are skipped.
package keda

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

const (
	// cart has the trigger as Sartor writes it, with a fallback to its minimum. A KEDA
	// before 2.17 gets none, see noFallback.
	cart = "cart"
	// orders already had a fallback, which is above its minimum.
	orders = "orders"
	// mails also scales on another trigger, so Sartor gives it no fallback.
	mails = "mails"
	// twin is cart without a forecast.
	twin = "twin"

	lowest, highest = 1, 8
	ownFallback     = 2

	// A pod has a request of 100m and a target of 70%.
	perPod = 70
	// quiet needs 1 pod, normal 3, and busy 6 or 7.
	quiet, normal, busy = 30, 160, 420

	metricsImage = "prom/prometheus:v3.5.0"
)

var forecasted = []string{cart, orders, mails}

// world has the real server, agents and KEDA. Only the past load, which a real
// Prometheus serves, is made up.
type world struct {
	t *testing.T
	// test is the whole one, and t can be a part of it.
	test     *testing.T
	dir      string
	east     *cluster
	database string
	db       *pgx.Conn
	port     int
	key      string
	hash     string
	server   *exec.Cmd
	program  string
	load     map[string]*load
	line     *timeline
}

type options struct {
	clusters []*cluster
	// peak is when the load goes up for peakFor, on this day and on every day before.
	// Without it, there is too little load for a forecast until serveMetrics gets one.
	peak time.Time
}

const peakFor = 20 * time.Minute

func newWorld(t *testing.T, o options) *world {
	t.Helper()
	build(t, o.clusters...)
	require.NoError(t, os.RemoveAll(artifacts(t)))
	w := &world{t: t, test: t, dir: t.TempDir(), east: o.clusters[0], port: 18090, program: binaries.server, load: map[string]*load{}}
	for _, c := range o.clusters {
		c.t = t
		c.kubectl("delete", "namespace", shop, agentNamespace, "--ignore-not-found", "--timeout=3m", "--request-timeout=0")
	}
	w.createDatabase("keda_test")
	require.NoError(t, os.Mkdir(filepath.Join(w.dir, "ca"), 0o700))
	w.hash = lastField(w.command("agent-ca", "create", "--dir", filepath.Join(w.dir, "ca")))
	w.key = lastField(w.command("keys", "create", "--name", "test", "--role", "admin"))
	for i, c := range o.clusters {
		w.serveMetrics(c, 19095+i, o.peak)
		w.command("clusters", "create", c.name)
		w.installAgent(c, w.command("clusters", "token", c.name), 19095+i)
	}
	w.east.apply(`
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Atelier
metadata: {name: default}
spec:
  prometheus: {url: "http://127.0.0.1:19095"}
  gitProvider: {type: github, secretRef: {name: none}}
`)
	w.startServer()
	for _, c := range o.clusters {
		w.installShop(c)
	}
	w.line = watchPods(t, w, o.clusters[0])
	for _, c := range o.clusters {
		for _, name := range forecasted {
			if o.peak.IsZero() {
				w.wantTooShort(c, name)
			} else {
				w.wantReady(c, name)
			}
		}
	}
	return w
}

func lastField(text string) string {
	fields := strings.Fields(text)
	return fields[len(fields)-1]
}

func (w *world) createDatabase(name string) {
	w.t.Helper()
	admin := os.Getenv("SARTOR_TEST_DATABASE_URL")
	require.NotEmpty(w.t, admin, "SARTOR_TEST_DATABASE_URL")
	db, err := pgx.Connect(w.t.Context(), admin)
	require.NoError(w.t, err)
	_, err = db.Exec(w.t.Context(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	require.NoError(w.t, err)
	_, err = db.Exec(w.t.Context(), "CREATE DATABASE "+name)
	require.NoError(w.t, err)
	require.NoError(w.t, db.Close(w.t.Context()))
	u, err := url.Parse(admin)
	require.NoError(w.t, err)
	u.Path = "/" + name
	w.database = u.String()
	w.db, err = pgx.Connect(w.t.Context(), w.database)
	require.NoError(w.t, err)
	w.t.Cleanup(func() { _ = w.db.Close(context.Background()) })
}

// command runs one of the server's.
func (w *world) command(args ...string) string {
	w.t.Helper()
	out, err := tryIn(w.dir, []string{"SARTOR_DATABASE_URL=" + w.database, "KUBECONFIG=" + w.east.kubeconfig}, "", w.program, args...)
	require.NoError(w.t, err)
	return out
}

func (w *world) startServer() {
	w.t.Helper()
	w.server = exec.Command(w.program, "--kubeconfig", w.east.kubeconfig, "--addr", fmt.Sprintf("127.0.0.1:%d", w.port),
		"--agent-addr", "0.0.0.0:18443", "--agent-ca-dir", filepath.Join(w.dir, "ca"), "--enable-analysis", "--analysis-interval", "5m")
	w.server.Env = append(os.Environ(), "SARTOR_DATABASE_URL="+w.database)
	log := w.log("server.log")
	w.server.Stdout, w.server.Stderr = log, log
	require.NoError(w.t, w.server.Start())
	server := w.server
	w.test.Cleanup(func() { _ = server.Process.Kill(); _ = server.Wait() })
	eventually(w.t, "the server takes agents", time.Minute, func() error {
		// Another program could have the port, so the server says it itself.
		text, err := os.ReadFile(log.Name())
		if err == nil && bytes.Contains(text, []byte("unable to")) {
			w.t.Fatalf("the server doesn't start: %s", text)
		}
		conn, err := net.DialTimeout("tcp", "127.0.0.1:18443", time.Second)
		if err != nil {
			return err
		}
		return conn.Close()
	})
}

// log appends to a file among the artifacts.
func (w *world) log(name string) *os.File {
	w.t.Helper()
	f, err := os.OpenFile(filepath.Join(artifacts(w.test), name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(w.t, err)
	w.test.Cleanup(func() { _ = f.Close() })
	return f
}

func artifacts(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("SARTOR_KEDA_ARTIFACTS")
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "keda-test-artifacts")
	}
	name, _, _ := strings.Cut(t.Name(), "/")
	dir = filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	return dir
}

// stopServer kills it, as when its machine is gone.
func (w *world) stopServer() {
	w.t.Helper()
	require.NoError(w.t, w.server.Process.Kill())
	_ = w.server.Wait()
}

// serveMetrics starts a Prometheus with the load of 16 days, and of the hours to come. It
// replaces the one before. Without a peak, it has only 2 quiet days.
func (w *world) serveMetrics(c *cluster, port int, peak time.Time) {
	w.t.Helper()
	dir, err := os.MkdirTemp(w.dir, "metrics-"+c.name+"-")
	require.NoError(w.t, err)
	user := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()) // So that the test can remove the files.
	file, err := os.Create(filepath.Join(dir, "load.om"))
	require.NoError(w.t, err)
	out := bufio.NewWriter(file)
	end := time.Now().Add(6*time.Hour).Unix() / 60 * 60
	days := 16
	if peak.IsZero() {
		days = 2
	}
	start := end - int64(time.Duration(days*24+6)*time.Hour/time.Second)
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // Noise of the load.
	_, _ = fmt.Fprintln(out, "# TYPE container_cpu_usage_seconds counter")
	for _, name := range forecasted {
		used := 0.0
		for at := start; at < end; at += 60 {
			used += 60 * float64(loadAt(time.Unix(at, 0), peak)) / 1000 * (1 + 0.03*random.NormFloat64())
			_, _ = fmt.Fprintf(out, "container_cpu_usage_seconds_total{namespace=%q,pod=\"%s-6c9f7d8b5c-x7k2p\",container=\"app\"} %.3f %d\n", shop, name, used, at)
		}
	}
	_, _ = fmt.Fprintln(out, "# TYPE container_memory_working_set_bytes gauge")
	for _, name := range forecasted {
		for at := start; at < end; at += 60 {
			_, _ = fmt.Fprintf(out, "container_memory_working_set_bytes{namespace=%q,pod=\"%s-6c9f7d8b5c-x7k2p\",container=\"app\"} 10000000 %d\n", shop, name, at)
		}
	}
	_, _ = fmt.Fprintln(out, "# EOF")
	require.NoError(w.t, out.Flush())
	require.NoError(w.t, file.Close())
	require.NoError(w.t, os.WriteFile(filepath.Join(dir, "prometheus.yml"), []byte("global: {}\n"), 0o600))
	run(w.t, "", "docker", "run", "--rm", "--user", user, "-v", dir+":/data", "--entrypoint", "promtool", metricsImage,
		"tsdb", "create-blocks-from", "openmetrics", "/data/load.om", "/data/tsdb")
	name := "keda-test-metrics-" + c.name
	_, _ = try("", "docker", "rm", "-f", name)
	run(w.t, "", "docker", "run", "-d", "--name", name, "--network", "host", "--user", user, "-v", dir+":/data", metricsImage,
		"--config.file=/data/prometheus.yml", "--storage.tsdb.path=/data/tsdb", "--storage.tsdb.retention.time=90d",
		fmt.Sprintf("--web.listen-address=0.0.0.0:%d", port))
	w.t.Cleanup(func() { _, _ = try("", "docker", "rm", "-f", name) })
}

// loadAt returns the load at a time, in thousandths of a core.
func loadAt(at, peak time.Time) int {
	if peak.IsZero() {
		return quiet
	}
	since := at.Sub(peak) % (24 * time.Hour)
	if since < 0 {
		since += 24 * time.Hour
	}
	if since < peakFor {
		return busy
	}
	return quiet
}

// installAgent uses the manifests of config/agent.
func (w *world) installAgent(c *cluster, token string, metricsPort int) {
	w.t.Helper()
	root, err := filepath.Abs("../../config/agent")
	require.NoError(w.t, err)
	dir := filepath.Join(w.dir, "agent-"+c.name)
	require.NoError(w.t, os.MkdirAll(dir, 0o750))
	relative, err := filepath.Rel(dir, root)
	require.NoError(w.t, err)
	require.NoError(w.t, os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(fmt.Sprintf(`
namespace: %[1]s
resources: [%[2]s, %[2]s/forecast.yaml]
patches:
- target: {kind: Deployment, name: sartor-agent}
  patch: |
    - {op: replace, path: /spec/template/spec/containers/0/image, value: %[3]s}
    - {op: add, path: /spec/template/spec/containers/0/imagePullPolicy, value: Never}
    - {op: replace, path: /spec/template/spec/containers/0/args, value: %[4]s}
`, agentNamespace, relative, agentNew, w.agentArgs(c, metricsPort, true))), 0o600))
	manifests := run(w.t, "", "kubectl", "kustomize", "--load-restrictor", "LoadRestrictionsNone", dir)
	c.apply(manifests)
	c.apply(fmt.Sprintf(`
apiVersion: v1
kind: Secret
metadata: {name: sartor-agent-token, namespace: %s}
stringData: {token: %q}
`, agentNamespace, token))
	c.rollout(agentNamespace, "sartor-agent")
}

func (w *world) agentArgs(c *cluster, metricsPort int, serve bool) string {
	w.t.Helper()
	args := []string{
		"--server=grpcs://" + c.host + ":18443", "--server-ca-hash=" + w.hash,
		fmt.Sprintf("--prometheus-url=http://%s:%d", c.host, metricsPort),
	}
	if serve {
		args = append(args, "--forecast-bind-address=:8082")
	}
	text, err := json.Marshal(args)
	require.NoError(w.t, err)
	return string(text)
}

// changeAgent replaces the image or the arguments of the agent.
func (w *world) changeAgent(c *cluster, image string, serve bool) {
	w.t.Helper()
	c.kubectl("-n", agentNamespace, "patch", "deployment", "sartor-agent", "--type", "json", "-p", fmt.Sprintf(
		`[{"op": "replace", "path": "/spec/template/spec/containers/0/image", "value": %q},
		  {"op": "replace", "path": "/spec/template/spec/containers/0/args", "value": %s}]`, image, w.agentArgs(c, 19095, serve)))
	c.rollout(agentNamespace, "sartor-agent")
}

func (w *world) installShop(c *cluster) {
	w.t.Helper()
	c.apply("apiVersion: v1\nkind: Namespace\nmetadata: {name: " + shop + "}\n")
	c.apply("apiVersion: autoscaling.sartorproj.io/v1alpha1\nkind: FitProfile\nmetadata: {name: balanced, namespace: " + shop + "}\n" +
		"spec: {strategy: percentile}\n")
	for i, name := range []string{cart, orders, mails, twin} {
		c.apply(fmt.Sprintf(`
apiVersion: apps/v1
kind: Deployment
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  selector: {matchLabels: {app: %[1]s}}
  template:
    metadata: {labels: {app: %[1]s}}
    spec:
      terminationGracePeriodSeconds: 5
      containers:
      - name: app
        image: %[3]s
        imagePullPolicy: Never
        env: [{name: QUEUE, value: "1"}]
        readinessProbe: {httpGet: {path: /healthz, port: 8080}, periodSeconds: 2}
        resources: {requests: {cpu: 100m, memory: 16Mi}, limits: {memory: 64Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  type: NodePort
  selector: {app: %[1]s}
  ports: [{port: 8080, nodePort: %[4]d}]
`, name, shop, appImage, 30100+i))
		c.apply(w.scaledObject(c, name))
		if name != twin {
			c.apply(tailoring(name, "write"))
		}
		// The server needs some usage to check the requests with. setLoad is only for east.
		if l := generate(w.t, w.nodeAddress(c)+":"+strconv.Itoa(30100+i), quiet); c == w.east {
			w.load[name] = l
		}
		c.rollout(shop, name)
	}
}

func tailoring(name, mode string) string {
	return fmt.Sprintf(`
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Tailoring
metadata: {name: %[1]s, namespace: %[2]s}
spec:
  target: {kind: Deployment, name: %[1]s}
  fitProfileRef: {name: balanced}
  writeBack: {repository: "http://127.0.0.1:9/shop.git", path: %[1]s.yaml, branch: main, type: raw}
  autoscaling: {forecast: %[3]q}
`, name, shop, mode)
}

func (w *world) nodeAddress(c *cluster) string {
	w.t.Helper()
	return c.kubectl("get", "nodes", "-o", `jsonpath={.items[0].status.addresses[?(@.type=="InternalIP")].address}`)
}

// scaledObject returns one to which the code that edits files in Git has added the
// trigger and the fallback.
func (w *world) scaledObject(c *cluster, name string) string {
	w.t.Helper()
	more := ""
	if name == orders && !c.noFallback() {
		more = fmt.Sprintf("\n  fallback: {failureThreshold: 3, replicas: %d}", ownFallback)
	}
	text := fmt.Sprintf(`apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: %[1]s
  namespace: %[2]s
spec:
  scaleTargetRef:
    name: %[1]s
  minReplicaCount: %[3]d
  maxReplicaCount: %[4]d
  pollingInterval: 10%[5]s
  advanced:
    horizontalPodAutoscalerConfig:
      behavior:
        scaleDown:
          stabilizationWindowSeconds: 60
  triggers:
  - type: cpu
    metricType: Utilization
    metadata:
      value: "70"
`, name, shop, lowest, highest, more)
	if name == mails {
		text += fmt.Sprintf(`  - type: metrics-api
    name: queue
    metadata:
      url: http://%s.%s.svc:8080/queue
      valueLocation: length
      targetValue: "5"
`, mails, shop)
	}
	if name == twin {
		return text
	}
	place := writer.AutoscalerPlace{Kind: "ScaledObject", Name: name, Namespace: shop, Workload: writer.ManifestTarget{Kind: "Deployment", Name: name}}
	change := writer.TriggerChange{URL: fmt.Sprintf("http://sartor-forecast.%s.svc:8082/v1/%s/%s", agentNamespace, shop, name)}
	if name == cart && !c.noFallback() {
		change.Fallback = new(int32(lowest))
	}
	result, err := writer.SetTrigger([]byte(text), place, agentlink.ForecastTrigger, change)
	require.NoError(w.t, err)
	return string(result.Content)
}

// report returns the forecast of a workload from the API.
func (w *world) report(c *cluster, name string) (r report, err error) {
	path := fmt.Sprintf("http://127.0.0.1:%d/api/v2/clusters/%s/namespaces/%s/workloads/Deployment/%s", w.port, c.name, shop, name)
	request, err := http.NewRequestWithContext(w.t.Context(), http.MethodGet, path, nil)
	if err != nil {
		return r, err
	}
	request.Header.Set("Authorization", "Bearer "+w.key)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return r, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return r, err
	}
	var workload struct{ Autoscaling struct{ Forecast *report } }
	if err := json.Unmarshal(body, &workload); err != nil {
		return r, fmt.Errorf("%w: %s", err, body)
	}
	if workload.Autoscaling.Forecast == nil {
		return r, fmt.Errorf("%s has no forecast: %.300s", name, body)
	}
	return *workload.Autoscaling.Forecast, nil
}

type report struct {
	State, Mode  string
	ErrorPercent float64
	Reasons      []struct{ Code, Message string }
	Trigger      *struct {
		State      string
		Reason     *struct{ Code, Message string }
		LastReadAt *time.Time
	}
}

func (w *world) wantReady(c *cluster, name string) {
	w.t.Helper()
	w.wantReport(c, name, "the server has a forecast for "+name, func(r report) bool { return r.State == "ready" })
}

// wantTooShort waits until only more load is missing for a forecast.
func (w *world) wantTooShort(c *cluster, name string) {
	w.t.Helper()
	w.wantReport(c, name, "the server waits for more load of "+name, func(r report) bool {
		return r.State == "waiting" && len(r.Reasons) == 1 && r.Reasons[0].Code == "NotEnoughHistory"
	})
}

func (w *world) wantReport(c *cluster, name, what string, is func(report) bool) {
	w.t.Helper()
	eventually(w.t, c.name+": "+what, 10*time.Minute, func() error {
		r, err := w.report(c, name)
		if err != nil || is(r) {
			return err
		}
		// It needs the cpu usage in the status of the autoscaler, which the agent
		// sends every 5 minutes, and is only due again later.
		_, err = w.db.Exec(w.t.Context(), "UPDATE jobs SET run_at = now() WHERE kind = 'forecast' AND run_at < now() + interval '1 hour' AND run_at > now() + interval '20 seconds'")
		return errors.Join(fmt.Errorf("the state is %s: %+v", r.State, r.Reasons), err)
	})
}

func (w *world) wantTrigger(c *cluster, name, state string, timeout time.Duration) {
	w.t.Helper()
	eventually(w.t, fmt.Sprintf("%s: the API says %q for the trigger of %s", c.name, state, name), timeout, func() error {
		r, err := w.report(c, name)
		if err == nil && (r.Trigger == nil || r.Trigger.State != state) {
			err = fmt.Errorf("the trigger is %+v", r.Trigger)
		}
		return err
	})
}

// forecast replaces the real forecasts by the same number of pods from now on, so that a
// test doesn't depend on the time of day. The server sends them as any others.
func (w *world) forecast(c *cluster, pods int, validFor time.Duration) {
	w.t.Helper()
	now := time.Now().UTC()
	changed, err := w.db.Exec(w.t.Context(), `UPDATE forecasts SET updated_at = clock_timestamp(), served = (served::jsonb - 'withheld' ||
			jsonb_build_object('start', $2::text, 'validUntil', $3::text, 'runs', jsonb_build_array(jsonb_build_object('steps', 288, 'pods', $4::int))))::json
		WHERE cluster = $1 AND served IS NOT NULL`,
		c.name, now.Truncate(5*time.Minute).Format(time.RFC3339), now.Add(validFor).Format(time.RFC3339), pods)
	require.NoError(w.t, err)
	require.EqualValues(w.t, len(forecasted), changed.RowsAffected())
}

// storedForecast is forecast that also waits until the agent has stored it. While only
// the numbers change, it does that once an hour, and after a minute when a forecast
// counts again.
func (w *world) storedForecast(c *cluster, pods int, validFor time.Duration) {
	w.t.Helper()
	_, err := w.db.Exec(w.t.Context(), `UPDATE forecasts SET updated_at = clock_timestamp(),
		served = (served::jsonb || '{"withheld": "NotAccurate"}')::json WHERE cluster = $1`, c.name)
	require.NoError(w.t, err)
	c.wantAnswer("NotAccurate", 1, forecasted...)
	w.forecast(c, pods, validFor)
	c.wantAnswer("Forecast", pods, forecasted...)
	time.Sleep(100 * time.Second)
}

// wantAgentAway checks the pods while KEDA gets no answer, after 5 from the forecast. The
// load of cart and mails needs 3, and that of orders 1.
func (w *world) wantAgentAway(c *cluster) {
	w.t.Helper()
	if c.noFallback() {
		w.keepsPods("no pod is removed without a fallback", 2*time.Minute, 5, 5, forecasted...)
		return
	}
	w.wantPods(c, "only the load counts", cart, 3, 3)
	w.wantPods(c, "the fallback, which is above the minimum", orders, ownFallback, ownFallback)
	w.keepsPods("no pod is removed without a fallback", time.Minute, 5, 5, mails)
}

// wantVersion checks that the server finds the version of KEDA where the agent sends it.
func (w *world) wantVersion(c *cluster) {
	w.t.Helper()
	eventually(w.t, "the server knows the version of KEDA", time.Minute, func() error {
		var versions []string
		err := w.db.QueryRow(w.t.Context(), `SELECT COALESCE(array_agg(DISTINCT h.content->'metadata'->'labels'->>'app.kubernetes.io/version'), '{}')
			FROM cluster_objects h JOIN clusters c ON c.id = h.cluster_id
			WHERE c.name = $1 AND h.kind = 'HorizontalPodAutoscaler' AND h.name LIKE 'keda-hpa-%'`, c.name).Scan(&versions)
		if err == nil && (len(versions) != 1 || versions[0] != c.keda) {
			err = fmt.Errorf("it has %q instead of %s", versions, c.keda)
		}
		return err
	})
}

// load sends requests to a workload.
type load struct{ level atomic.Int64 }

func generate(t *testing.T, address string, level int) *load {
	t.Helper()
	l := &load{}
	l.level.Store(int64(level))
	// Each request needs a new connection, or all of them would go to the same pods.
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			// A request costs 10 ms.
			time.Sleep(10 * time.Second / time.Duration(l.level.Load()))
			go func() {
				request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/work", nil)
				if err != nil {
					return
				}
				if response, err := c.Do(request); err == nil {
					_ = response.Body.Close()
				}
			}()
		}
	}()
	return l
}

func (w *world) setLoad(level int, workloads ...string) {
	for _, name := range workloads {
		w.load[name].level.Store(int64(level))
	}
	w.t.Logf("%s | the load of %s is %dm", time.Now().UTC().Format(time.TimeOnly), strings.Join(workloads, ", "), level)
}

// timeline has the pods every few seconds.
type timeline struct {
	mu      sync.Mutex
	samples []sample
}

type sample struct {
	at   time.Time
	pods map[string]pods
	load int
}

func watchPods(t *testing.T, w *world, c *cluster) *timeline {
	t.Helper()
	l := &timeline{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if now, err := c.replicas(); err == nil && len(now) == 4 {
				l.mu.Lock()
				l.samples = append(l.samples, sample{time.Now(), now, int(w.load[cart].level.Load())})
				l.mu.Unlock()
			}
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		var out bytes.Buffer
		out.WriteString("time,load,cart,cart ready,orders,mails,twin,twin ready\n")
		for _, s := range l.samples {
			_, _ = fmt.Fprintf(&out, "%s,%d,%d,%d,%d,%d,%d,%d\n", s.at.UTC().Format(time.TimeOnly), s.load, s.pods[cart].wanted, s.pods[cart].ready,
				s.pods[orders].wanted, s.pods[mails].wanted, s.pods[twin].wanted, s.pods[twin].ready)
		}
		_ = os.WriteFile(filepath.Join(artifacts(t), "pods.csv"), out.Bytes(), 0o600)
	})
	return l
}

func (l *timeline) since(at time.Time) (out []sample) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.samples {
		if !s.at.Before(at) {
			out = append(out, s)
		}
	}
	return out
}

// late is how much later an autoscaler can decide the same as another one: they look
// every 15 seconds, at a usage that is measured every 15 seconds.
const late = 60 * time.Second

// neverFewer checks that cart, orders and mails always had as many pods as twin, which
// has the same load and no forecast, or as the load needs. twin can get more than that:
// its pods all start at once when the load is there, and use more cpu while they do.
func (w *world) neverFewer(since time.Time, workloads ...string) {
	w.t.Helper()
	samples := w.line.since(since)
	require.NotEmpty(w.t, samples)
	for _, name := range workloads {
		var fewer time.Time
		for _, s := range samples {
			switch {
			case s.pods[name].wanted >= min(s.pods[twin].wanted, (s.load+perPod-1)/perPod):
				fewer = time.Time{}
			case fewer.IsZero():
				fewer = s.at
			case s.at.Sub(fewer) > late:
				require.Failf(w.t, "too few pods", "%s had %d pods for over %s and the twin without a forecast %d, at %s with a load of %dm",
					name, s.pods[name].wanted, late, s.pods[twin].wanted, s.at.UTC().Format(time.TimeOnly), s.load)
			}
		}
	}
	w.t.Logf("%s | %s never had fewer pods than %s and the load needs for over %s, in %d samples",
		time.Now().UTC().Format(time.TimeOnly), strings.Join(workloads, ", "), twin, late, len(samples))
}

// wantPods waits for a number of pods.
func (w *world) wantPods(c *cluster, why, name string, least, most int) {
	w.t.Helper()
	eventually(w.t, fmt.Sprintf("%s: %s has %d to %d pods: %s", c.name, name, least, most, why), 5*time.Minute, func() error {
		now, err := c.replicas()
		if n := now[name].wanted; err == nil && (n < least || n > most) {
			err = fmt.Errorf("%s has %d pods", name, n)
		}
		return err
	})
}

// keepsPods checks that a number of pods stays in a range.
func (w *world) keepsPods(why string, d time.Duration, least, most int, workloads ...string) {
	w.t.Helper()
	start := time.Now()
	time.Sleep(d)
	for _, s := range w.line.since(start) {
		for _, name := range workloads {
			n := s.pods[name].wanted
			require.Truef(w.t, n >= least && n <= most, "%s had %d pods at %s, not %d to %d: %s", name, n, s.at.UTC().Format(time.TimeOnly), least, most, why)
		}
	}
	w.t.Logf("%s | %s kept %d to %d pods for %s: %s", time.Now().UTC().Format(time.TimeOnly), strings.Join(workloads, ", "), least, most, d, why)
}
