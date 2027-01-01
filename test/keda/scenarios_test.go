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

package keda

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	eastEnv = "SARTOR_KEDA_KUBECONFIG"
	westEnv = "SARTOR_KEDA_KUBECONFIG_2"
)

// The server forecasts the load of a real Prometheus, and pods are there before the load
// is. They go away when it has gone.
func TestBeforeTheLoad(t *testing.T) {
	east := openCluster(t, "east", eastEnv)
	w := newWorld(t, options{clusters: []*cluster{east}})
	// Only now, because nobody knows how long the start takes.
	peak := time.Now().Add(14 * time.Minute).Truncate(5 * time.Minute).Add(5 * time.Minute)
	w.serveMetrics(east, 19095, peak)
	for _, name := range forecasted {
		w.wantReady(east, name)
	}
	start := time.Now()
	require.Greater(t, time.Until(peak), 11*time.Minute, "the test started too late")
	t.Logf("the load goes up at %s for %s", peak.UTC().Format(time.TimeOnly), peakFor)

	time.Sleep(time.Until(peak.Add(-10 * time.Second)))
	now, err := east.replicas()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, now[cart].ready, 6, "the pods are ready before the load comes")
	assert.Equal(t, lowest, now[twin].wanted, "without a forecast, there is one pod")
	for _, s := range w.line.since(start) {
		if s.pods[cart].wanted > lowest {
			t.Logf("the first pod was added %s before the load", peak.Sub(s.at).Round(time.Second))
			break
		}
	}

	w.setLoad(busy, cart, orders, mails, twin)
	time.Sleep(time.Until(peak.Add(peakFor)))
	w.setLoad(quiet, cart, orders, mails, twin)
	end := time.Now()
	for _, name := range []string{cart, orders, mails, twin} {
		w.wantPods(east, "the load is gone", name, lowest, lowest+1)
	}
	t.Logf("nearly all pods were gone %s after the load", time.Since(end).Round(time.Second))
	// The forecast has steps of 5 minutes, and the one after the load can have a part of it.
	time.Sleep(time.Until(end.Add(8 * time.Minute)))
	for _, name := range []string{cart, orders, mails, twin} {
		w.wantPods(east, "the load is gone", name, lowest, lowest)
	}
	short := map[string]time.Duration{}
	samples := w.line.since(peak)
	for i, s := range samples[1:] {
		for _, name := range []string{cart, twin} {
			if s.load == busy && s.pods[name].ready*perPod < busy {
				short[name] += s.at.Sub(samples[i].at)
			}
		}
	}
	t.Logf("too few ready pods for the load: %s with a forecast, %s without", short[cart].Round(time.Second), short[twin].Round(time.Second))
	assert.Less(t, short[cart], short[twin])
	t.Logf("all pods were gone %s after the load", time.Since(end).Round(time.Second))
	w.neverFewer(start, forecasted...)
}

// Each part that can be away is, one after the other. The forecast is 5 pods. cart and
// mails need 3 for their load, as twin does. orders needs 1, and its fallback has 2,
// if KEDA is new enough for one.
func TestOutages(t *testing.T) {
	east := openCluster(t, "east", eastEnv)
	w := newWorld(t, options{clusters: []*cluster{east}, peak: time.Now().Add(-12 * time.Hour)})
	w.wantVersion(east)
	normalWith5 := func(t *testing.T) {
		t.Helper()
		w.t, east.t = t, t
		w.setLoad(normal, cart, mails, twin)
		w.setLoad(quiet, orders)
		w.wantConnected(east) // It can take 5 minutes after the server was away.
		w.forecast(east, 5, 24*time.Hour)
		east.wantAnswer("Forecast", 5, forecasted...)
		for _, name := range forecasted {
			w.wantPods(east, "the forecast", name, 5, 5)
		}
		w.wantPods(east, "the load", twin, 3, 3)
	}
	step := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			normalWith5(t)
			start := time.Now()
			f(t)
			w.neverFewer(start, cart, mails)
		})
		w.t, east.t = t, t
		if t.Failed() {
			t.FailNow()
		}
	}

	step("server and agent restart", func(t *testing.T) {
		w.storedForecast(east, 5, 24*time.Hour)
		w.stopServer()
		defer w.startServer()
		east.kubectl("-n", agentNamespace, "delete", "pod", "-l", "app.kubernetes.io/name=sartor-agent")
		east.rollout(agentNamespace, "sartor-agent")
		east.wantAnswer("Forecast", 5, forecasted...)
		w.keepsPods("the agent has stored the forecast", 2*time.Minute, 5, 5, forecasted...)
	})
	step("old forecast", func(t *testing.T) {
		w.forecast(east, 5, 90*time.Second)
		eventually(t, "the agent has the short forecast", time.Minute, func() error {
			a, err := east.answer(cart)
			if err == nil && (a.ValidUntil == nil || time.Until(*a.ValidUntil) > 2*time.Minute) {
				err = fmt.Errorf("it is valid until %s", a.ValidUntil)
			}
			return err
		})
		w.stopServer()
		defer w.startServer()
		east.wantAnswer("Expired", 1, forecasted...)
		w.wantPods(east, "only the load counts", cart, 3, 3)
		w.wantPods(east, "only the load counts", mails, 3, 3)
		w.wantPods(east, "only the load counts, without a fallback", orders, 1, 1)
	})
	step("metrics", func(t *testing.T) {
		run(t, "", "docker", "stop", "keda-test-metrics-east")
		defer run(t, "", "docker", "start", "keda-test-metrics-east")
		w.runForecasts()
		east.wantAnswer("Forecast", 5, forecasted...)
		w.keepsPods("the last forecast counts", 2*time.Minute, 5, 5, forecasted...)
	})
	step("agent", func(t *testing.T) {
		east.kubectl("-n", agentNamespace, "scale", "deployment/sartor-agent", "--replicas=0")
		w.wantAgentAway(east)
		w.setLoad(busy, cart, mails, twin)
		w.wantPods(east, "pods are still added", cart, 6, 8)
		w.wantPods(east, "pods are still added", mails, 6, 8)
		w.setLoad(normal, cart, mails, twin)
		east.kubectl("-n", agentNamespace, "scale", "deployment/sartor-agent", "--replicas=1")
		east.rollout(agentNamespace, "sartor-agent")
		east.wantAnswer("Forecast", 5, forecasted...)
	})
	step("wrong clock", func(t *testing.T) {
		w.changeAgent(east, agentWrongClock, true)
		defer w.changeAgent(east, agentNew, true)
		east.wantAnswer("ClockWrong", 1, forecasted...)
		w.wantPods(east, "only the load counts", cart, 3, 3)
		w.wantPods(east, "only the load counts, without a fallback", orders, 1, 1)
	})
	step("API server", func(t *testing.T) {
		const manifest = "/etc/kubernetes/manifests/kube-apiserver.yaml"
		run(t, "", "docker", "exec", east.node, "mv", manifest, "/root/")
		eventually(t, "the API server is gone", time.Minute, func() error {
			if _, err := east.try("get", "namespaces"); err == nil {
				return fmt.Errorf("it still answers")
			}
			return nil
		})
		time.Sleep(2 * time.Minute)
		running := run(t, "", "docker", "exec", east.node, "sh", "-c", "crictl pods -q --state ready --namespace "+shop+" --name '^cart-' | wc -l")
		assert.Equal(t, "5", running, "the pods still run")
		run(t, "", "docker", "exec", east.node, "mv", "/root/kube-apiserver.yaml", manifest)
		eventually(t, "the API server is back", 5*time.Minute, func() error { _, err := east.replicas(); return err })
		// The agent and KEDA stop without it, and Kubernetes waits up to 5 minutes until
		// it starts them again.
		east.wantAnswerWithin(7*time.Minute, "Forecast", 5, forecasted...)
		east.rollout("keda", "keda-operator")
		for _, name := range forecasted {
			w.wantPods(east, "the forecast counts again", name, 5, 5)
		}
		w.keepsPods("the forecast counts again", time.Minute, 5, 5, forecasted...)
	})
	step("KEDA", func(t *testing.T) {
		east.kubectl("-n", "keda", "scale", "deployment/keda-operator", "--replicas=0")
		w.keepsPods("no pod is removed", 90*time.Second, 5, 5, forecasted...)
		w.setLoad(busy, cart, mails, twin)
		w.wantPods(east, "pods are still added", cart, 6, 8)
		w.setLoad(normal, cart, mails, twin)
		east.kubectl("-n", "keda", "scale", "deployment/keda-operator", "--replicas=1")
		east.rollout("keda", "keda-operator")
	})
}

// runForecasts makes all forecasts due now and waits until they ran.
func (w *world) runForecasts() {
	w.t.Helper()
	var before time.Time
	require.NoError(w.t, w.db.QueryRow(w.t.Context(), "SELECT clock_timestamp()").Scan(&before))
	_, err := w.db.Exec(w.t.Context(), "UPDATE jobs SET run_at = now() WHERE kind = 'forecast'")
	require.NoError(w.t, err)
	eventually(w.t, "the forecasts were due and ran", 3*time.Minute, func() error {
		var due int
		err := w.db.QueryRow(w.t.Context(), "SELECT count(*) FROM jobs WHERE kind = 'forecast' AND (run_at <= $1 OR leased_until > now())", before.Add(time.Second)).Scan(&due)
		if err == nil && due > 0 {
			err = fmt.Errorf("%d are due", due)
		}
		return err
	})
}

const (
	blockAll = `
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: forecast, namespace: sartor-agent}
spec:
  podSelector: {matchLabels: {app.kubernetes.io/name: sartor-agent}}
  policyTypes: [Ingress]
`
	// Only the operator of KEDA needs to reach the agent.
	allowOperator = blockAll + `  ingress:
  - from:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: keda}}
      podSelector: {matchLabels: {app: keda-operator}}
    ports: [{port: 8082}]
`
)

// KEDA can't reach the agent, and the forecast is turned off with the trigger in place.
func TestBlockedAndOff(t *testing.T) {
	east := openCluster(t, "east", eastEnv)
	w := newWorld(t, options{clusters: []*cluster{east}, peak: time.Now().Add(-12 * time.Hour)})
	start := time.Now()
	w.setLoad(normal, cart, mails, twin)
	w.forecast(east, 5, 24*time.Hour)
	for _, name := range forecasted {
		w.wantPods(east, "the forecast", name, 5, 5)
	}
	w.wantTrigger(east, cart, "read", 7*time.Minute)
	stranger := func() (string, error) {
		return east.try("-n", shop, "exec", "deployment/"+twin, "--", "/program", "get",
			"http://sartor-forecast."+agentNamespace+".svc:8082/v1/shop/cart")
	}
	answer, err := stranger()
	require.NoError(t, err, "without a policy every pod gets an answer")
	require.Contains(t, answer, "pods")

	east.apply(blockAll)
	blocked := time.Now()
	w.wantAgentAway(east)
	w.wantTrigger(east, cart, "notRead", 20*time.Minute)
	t.Logf("the API noticed it after %s", time.Since(blocked).Round(time.Second))

	east.apply(allowOperator)
	for _, name := range forecasted {
		w.wantPods(east, "only the operator of KEDA is allowed, and the forecast counts", name, 5, 5)
	}
	w.wantTrigger(east, cart, "read", 7*time.Minute)
	refused, err := stranger()
	require.Error(t, err, "another pod got %s", refused)
	require.ErrorContains(t, err, "no answer:")
	east.kubectl("-n", agentNamespace, "delete", "networkpolicy", "forecast")

	for _, name := range forecasted {
		east.apply(tailoring(name, "off"))
	}
	east.wantAnswer("Off", 1, forecasted...)
	w.wantPods(east, "off, so only the load counts", cart, 3, 3)
	w.wantPods(east, "off, so only the load counts", mails, 3, 3)
	w.wantPods(east, "off isn't a failure, so the fallback doesn't count", orders, 1, 1)

	// KEDA refuses a minimum of 0 with only a cpu trigger, but not with the one of the
	// forecast next to it, and cpu doesn't count for whether the workload is active.
	least := func(pods int) {
		east.kubectl("-n", shop, "patch", "scaledobject", cart, "--type", "merge", "-p", fmt.Sprintf(`{"spec": {"minReplicaCount": %d, "cooldownPeriod": 20}}`, pods))
	}
	least(0)
	w.keepsPods("the minimum is 0, but there is load", 2*time.Minute, 3, 4, cart)
	least(lowest)

	w.changeAgent(east, agentNew, false)
	if east.noFallback() {
		w.keepsPods("only the load counts", time.Minute, 1, 1, orders)
	} else {
		w.wantPods(east, "the agent doesn't serve forecasts any more, so the fallback counts", orders, ownFallback, ownFallback)
	}
	w.keepsPods("only the load counts", time.Minute, 3, 4, cart)
	w.neverFewer(start, cart, mails)
}

// The agent or the server is still the version before forecasts, or is that again.
func TestVersions(t *testing.T) {
	east := openCluster(t, "east", eastEnv)
	w := newWorld(t, options{clusters: []*cluster{east}, peak: time.Now().Add(-12 * time.Hour)})
	start := time.Now()
	w.setLoad(normal, cart, mails, twin)
	w.forecast(east, 5, 24*time.Hour)
	for _, name := range forecasted {
		w.wantPods(east, "the forecast", name, 5, 5)
	}

	// An older agent doesn't know the flag, so it goes back with the image.
	w.changeAgent(east, agentOld, false)
	w.wantConnected(east)
	w.wantAgentAway(east) // The older one has no forecasts.
	w.changeAgent(east, agentNew, true)
	east.wantAnswer("Forecast", 5, forecasted...)
	for _, name := range forecasted {
		w.wantPods(east, "the newer agent is back", name, 5, 5)
	}

	// An older server has a database of its own, because it can't use a newer one.
	w.storedForecast(east, 5, 8*time.Minute)
	w.stopServer()
	w.program = binaries.serverOld
	w.createDatabase("keda_test_old")
	w.key = lastField(w.command("keys", "create", "--name", "test", "--role", "admin"))
	w.command("clusters", "create", east.name)
	token := w.command("clusters", "token", east.name)
	w.startServer()
	east.kubectl("-n", agentNamespace, "delete", "secret", "sartor-agent-identity")
	w.installAgent(east, token, 19095)
	east.kubectl("-n", agentNamespace, "rollout", "restart", "deployment/sartor-agent")
	east.rollout(agentNamespace, "sartor-agent")
	w.wantConnected(east)
	east.wantAnswer("Forecast", 5, forecasted...)
	east.wantAnswerWithin(10*time.Minute, "Expired", 1, forecasted...)
	w.wantPods(east, "the older server sends no forecasts, so only the load counts", cart, 3, 3)
	w.wantPods(east, "the older server sends no forecasts, so only the load counts", mails, 3, 3)
	w.neverFewer(start, cart, mails)
}

func (w *world) wantConnected(c *cluster) {
	w.t.Helper()
	eventually(w.t, "the agent is connected", 7*time.Minute, func() error {
		var connected bool
		err := w.db.QueryRow(w.t.Context(), `SELECT EXISTS (SELECT FROM agents a JOIN clusters c ON c.id = a.cluster_id
			WHERE c.name = $1 AND a.last_seen_at > now() - interval '30 seconds')`, c.name).Scan(&connected)
		if err == nil && !connected {
			err = fmt.Errorf("it isn't")
		}
		return err
	})
}

// Two clusters have the same workloads, with other forecasts.
func TestTwoClusters(t *testing.T) {
	east, west := openCluster(t, "east", eastEnv), openCluster(t, "west", westEnv)
	w := newWorld(t, options{clusters: []*cluster{east, west}, peak: time.Now().Add(-12 * time.Hour)})
	w.forecast(east, 5, 24*time.Hour)
	w.forecast(west, 3, 24*time.Hour)
	east.wantAnswer("Forecast", 5, forecasted...)
	west.wantAnswer("Forecast", 3, forecasted...)
	for _, name := range forecasted {
		w.wantPods(east, "its own forecast", name, 5, 5)
		w.wantPods(west, "its own forecast", name, 3, 3)
	}
	west.apply(tailoring(cart, "off"))
	west.wantAnswer("Off", 1, cart)
	w.wantPods(west, "off in this cluster", cart, 1, 1)
	west.wantAnswer("Forecast", 3, orders, mails)
	east.wantAnswer("Forecast", 5, forecasted...)
	w.keepsPods("off in the other cluster", time.Minute, 5, 5, forecasted...)
}
