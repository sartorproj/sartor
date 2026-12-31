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

package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

func (f *fleetTester) source(header ...string) service.MetricsSourceSummary {
	f.Helper()
	var s Settings
	f.get("/settings", &s, header...)
	return s.MetricsSource
}

// newSourceTester returns a server that knows keys, and that of an admin.
func newSourceTester(t *testing.T, a *autoscalingv1alpha1.Atelier) (*fleetTester, []string) {
	t.Helper()
	c := newFleetTester(t, a)
	c.tester = newTesterFor(t, Options{Database: c.db, Agents: clusters.NewStore(c.db), Fleet: c.fleet}, c.k8s)
	return c, keyFor(t, c.db, apikey.Key{Role: access.Admin})
}

func setSource(t *testing.T, f *fleetTester, cluster string, source clusters.MetricsSource) {
	t.Helper()
	require.NoError(t, clusters.NewStore(f.db).SetMetrics(t.Context(), cluster, &source, nil, actor.Actor{Kind: actor.System}))
}

// TestSettings_ServerChecks has no controller, so the status of the Atelier says nothing.
func TestSettings_ServerChecks(t *testing.T) {
	works := newBackend(t)
	a := atelierOf(works, "cluster")
	// From the time when a controller was there.
	a.Status.PrometheusConnected = false
	c, key := newSourceTester(t, a)

	s := c.source(key...)
	assert.Nil(t, s.Connected, "nobody checked it yet")
	assert.Empty(t, s.Message)
	assert.Equal(t, service.CheckedByServer, s.CheckedBy)
	assert.Equal(t, IntegrationNotChecked, c.integration("prometheus", key...).State)

	require.Equal(t, IntegrationConnected, c.testIntegration("prometheus", key...).State)
	s = c.source(key...)
	assert.True(t, *s.Connected)
	assert.WithinDuration(t, time.Now(), *s.CheckedAt, time.Minute)
	i := c.integration("prometheus", key...)
	assert.Equal(t, IntegrationConnected, i.State, "a test counts for all")
	assert.NotNil(t, i.CheckedAt)

	// The result was about another backend.
	a.Spec.Prometheus.URL = "http://user:hunter2@127.0.0.1:1/?token=hunter2"
	require.NoError(t, c.k8s.Update(t.Context(), a))
	assert.Nil(t, c.source(key...).Connected)
	assert.Equal(t, IntegrationFailed, c.testIntegration("prometheus", key...).State)
	s = c.source(key...)
	assert.False(t, *s.Connected)
	assert.NotEmpty(t, s.Message)
	assert.NotContains(t, s.Message, "hunter2")
}

// TestSettings_AgentsCheck has clusters whose agents read the metrics, so the backend of the
// Atelier doesn't have to be there.
func TestSettings_AgentsCheck(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	c, key := newSourceTester(t, atelierOf(&backend{url: gone.URL}, ""))
	east, west := c.cluster(home, nil), c.cluster("west", nil)
	store := clusters.NewStore(c.db)

	s := c.source(key...)
	assert.Nil(t, s.Connected)
	assert.Equal(t, service.CheckedByAgents, s.CheckedBy)
	require.Len(t, s.Clusters, 2)
	assert.Nil(t, s.Clusters[0].Connected)

	require.NoError(t, store.SetMetricsCheck(t.Context(), east.ID, ""))
	assert.Nil(t, c.source(key...).Connected, "one of them isn't known")
	require.NoError(t, store.SetMetricsCheck(t.Context(), west.ID, ""))
	s = c.source(key...)
	assert.True(t, *s.Connected)
	assert.NotNil(t, s.CheckedAt)
	i := c.integration("prometheus", key...)
	assert.Equal(t, IntegrationConnected, i.State)
	assert.False(t, i.Testable)
	c.problemOf(c.send(http.MethodPost, "/integrations/prometheus/test", key...), "", http.StatusConflict, auth.CodeNotTestable)

	require.NoError(t, store.SetMetricsCheck(t.Context(), west.ID, "Get http://user:hunter2@prometheus: refused"))
	s = c.source(key...)
	assert.False(t, *s.Connected)
	assert.Equal(t, "The metrics can't be read in: west", s.Message)
	byName := map[string]service.ClusterMetrics{}
	for _, in := range s.Clusters {
		byName[in.Cluster] = in
	}
	assert.True(t, *byName[home].Connected)
	assert.False(t, *byName["west"].Connected)
	assert.Contains(t, byName["west"].Message, "refused")
	assert.NotContains(t, byName["west"].Message, "hunter2")
	assert.Equal(t, "agent", byName["west"].Source)
	assert.Equal(t, "prometheus", byName["west"].Type)

	// Who only sees some of it isn't told about the rest.
	s = c.source(keyFor(t, c.db, apikey.Key{Role: access.Viewer, Clusters: []string{home}})...)
	assert.True(t, *s.Connected)
	assert.Len(t, s.Clusters, 1)
	s = c.source(keyFor(t, c.db, apikey.Key{Role: access.Viewer, Clusters: []string{"west"}, Namespaces: []string{"apps"}})...)
	assert.False(t, *s.Connected)
	assert.Equal(t, "Ask somebody who can see the whole cluster", s.Clusters[0].Message)

	// The last result doesn't count once the agent is away for long.
	west.Set(t, "last_seen_at = now() - interval '1 day', registered_at = now() - interval '2 days'")
	s = c.source(key...)
	assert.Nil(t, s.Connected)
	west.Set(t, "last_seen_at = now(), closed_at = now()")
	assert.False(t, *c.source(key...).Connected, "an update of the agent takes minutes")

	// Now the server reads some of them too, and that doesn't work.
	setSource(t, c, "west", clusters.MetricsCentral)
	s = c.source(key...)
	assert.Equal(t, service.CheckedByServer, s.CheckedBy)
	assert.Nil(t, s.Connected)
	require.Equal(t, IntegrationFailed, c.testIntegration("prometheus", key...).State)
	s = c.source(key...)
	assert.False(t, *s.Connected)
	for _, in := range s.Clusters {
		assert.Equal(t, map[string]string{home: "agent", "west": "central"}[in.Cluster], in.Source)
	}
}

// TestSettings_ServerChecksGit has no controller either.
func TestSettings_ServerChecksGit(t *testing.T) {
	const token = "hunter2hunter2"
	var status atomic.Int32
	status.Store(http.StatusUnauthorized)
	git := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = fmt.Fprintf(w, `{"message": %q}`, token)
	}))
	t.Cleanup(git.Close)
	a := atelierOf(newBackend(t), "")
	a.Spec.GitProvider = autoscalingv1alpha1.GitProviderConfig{
		Type: autoscalingv1alpha1.GitProviderGitHub, BaseURL: git.URL, SecretRef: corev1.SecretReference{Name: "git"},
	}
	a.Status.GitProviderConnected = true
	c, key := newSourceTester(t, a)
	require.NoError(t, c.k8s.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "sartor", Name: "git"}, Data: map[string][]byte{"token": []byte(token)},
	}))
	shown := func() GitProviderSettings {
		var s Settings
		c.get("/settings", &s, key...)
		return s.GitProvider
	}
	assert.Equal(t, engine.ReasonWriteBackDisabled, *shown().Reason)
	c.fleet.WriteToGit, c.fleet.Namespace = true, "sartor"
	assert.Equal(t, GitProviderSettings{Type: "github"}, shown(), "nobody checked it yet")

	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	running.Go(func() { c.fleet.Run(ctx) })
	t.Cleanup(func() { cancel(); running.Wait() })
	require.Eventually(t, func() bool { return shown().Connected != nil }, 10*time.Second, 20*time.Millisecond)
	s := shown()
	assert.False(t, *s.Connected)
	assert.Equal(t, engine.ReasonTokenRefused, *s.Reason)
	assert.NotContains(t, *s.Message, token)
	assert.WithinDuration(t, time.Now(), *s.CheckedAt, time.Minute)
}
