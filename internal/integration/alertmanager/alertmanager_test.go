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
package alertmanager

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
)

const (
	token    = "invented-token-of-alertmanager-1"
	previous = "invented-token-of-alertmanager-0"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	assert.Empty(t, integrationtest.Real(string(body)))
	return body
}

func bearer(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

func at(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return &t
}

func TestProvider(t *testing.T) {
	integrationtest.Run(t, integrationtest.Case{
		Provider: Provider,
		Settings: map[string]string{varToken: token, varPrevious: previous, varClusterLabel: "cluster", varCluster: "home"},
		Service:  http.NotFoundHandler(),
		Alerts: &integrationtest.Alerts{
			Sign:   func(secret string, _ time.Time, _ []byte) http.Header { return bearer(secret) },
			Secret: varToken, Previous: varPrevious,
			Deliveries: []integrationtest.Delivery{
				{Name: "firing", Body: fixture(t, "firing.json"), Want: []integration.Signal{
					{
						Type: integration.AlertSignal, Fingerprint: "5a1b2c3d4e5f6071", GroupKey: `{}:{alertname="KubePodCrashLooping"}`,
						State: integration.Firing, Severity: integration.Warning, Title: "Pod is crash looping.",
						Description: `Pod shop/web-6d5f7c9b8d-x2x4z (web) is in waiting state (reason: "CrashLoopBackOff").`,
						Labels: map[string]string{
							"alertname": "KubePodCrashLooping", "cluster": "east", "container": "web", "namespace": "shop",
							"pod": "web-6d5f7c9b8d-x2x4z", "severity": "warning",
						},
						Cluster: "east", StartsAt: at("2026-01-02T03:04:05.678Z"), SourceURL: "https://prometheus.example.com/graph?g0.expr=up",
					},
					{
						Type: integration.AlertSignal, Fingerprint: "5a1b2c3d4e5f6072", GroupKey: `{}:{alertname="KubePodCrashLooping"}`,
						State: integration.Firing, Severity: integration.Critical, Title: "KubePodCrashLooping",
						Labels:  map[string]string{"alertname": "KubePodCrashLooping", "severity": "page"},
						Cluster: "home", StartsAt: at("2026-01-02T03:05:05Z"),
					},
				}},
				{Name: "resolved", Body: fixture(t, "resolved.json"), Want: []integration.Signal{{
					Type: integration.AlertSignal, Fingerprint: "5a1b2c3d4e5f6073", GroupKey: `{}:{alertname="TargetDown"}`,
					State: integration.Resolved, Severity: integration.Info, Title: "Targets are down", Description: "Half of the targets are down.",
					Labels:  map[string]string{"alertname": "TargetDown", "cluster": "west", "namespace": "shop", "severity": "none"},
					Cluster: "west", StartsAt: at("2026-01-02T03:04:05Z"), EndsAt: at("2026-01-02T04:04:05Z"),
				}}},
			},
			Unknown: []byte(`{"version": "4", "groupKey": "{}:{}", "alerts": [{"status": "suppressed", "fingerprint": "1"}]}`),
		},
	})
}

func configure(settings map[string]string) integration.Configured {
	return Provider.Configure(func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, integration.Deps{})
}

func TestSettings(t *testing.T) {
	for name, settings := range map[string]map[string]string{
		varToken:        {varToken: "short"},
		varPrevious:     {varToken: token, varPrevious: "short"},
		varClusterLabel: {varToken: token, varClusterLabel: "my cluster"},
		varCluster:      {varToken: token, varCluster: "my cluster"},
	} {
		c := configure(settings)
		require.ErrorContains(t, c.Err, name)
		assert.Nil(t, c.Instance)
	}
	c := configure(map[string]string{varToken: token, varClusterLabel: "k8s_cluster"})
	require.NoError(t, c.Err)
	i := c.Instance.(*instance)
	assert.Equal(t, "k8s_cluster", i.clusterLabel)
	assert.False(t, i.CanCheck())
	assert.True(t, i.Repeats())
	require.ErrorIs(t, i.Check(t.Context()), integration.ErrNotSupported)
}

func TestVerify(t *testing.T) {
	i := configure(map[string]string{varToken: token}).Instance.(*instance)
	require.NoError(t, i.VerifyHeaders(bearer(token)))
	require.NoError(t, i.VerifyHeaders(http.Header{"Authorization": {"bearer " + token}}))
	for name, h := range map[string]http.Header{
		"two headers":  {"Authorization": {"Bearer " + token, "Bearer " + token}},
		"basic":        {"Authorization": {"Basic " + token}},
		"only a token": {"Authorization": {token}},
		"two spaces":   {"Authorization": {"Bearer  " + token}},
		"no token":     {"Authorization": {"Bearer "}},
	} {
		require.ErrorIs(t, i.VerifyHeaders(h), integration.ErrUnauthorized, name)
	}
}

func TestParse(t *testing.T) {
	i := configure(map[string]string{varToken: token}).Instance.(*instance)
	body := string(fixture(t, "firing.json"))
	_, err := i.Parse(nil, []byte(strings.Replace(body, `"version": "4"`, `"version": "5"`, 1)))
	require.ErrorContains(t, err, "version 4")

	d, err := i.Parse(nil, []byte(strings.Replace(body, `"5a1b2c3d4e5f6071"`, `""`, 1)))
	require.NoError(t, err)
	assert.Len(t, d.Signals, 1, "one without a fingerprint can't be told from others")
	assert.Empty(t, d.Signals[0].Cluster)

	assert.Equal(t, "https://p.example.com/x", secure("https://me:pw@p.example.com/x"))
	for _, address := range []string{"", "javascript:alert(1)", "http://p.example.com", "https:///x", "https://%"} {
		assert.Empty(t, secure(address), address)
	}
	assert.Equal(t, integration.UnknownSeverity, severityOf("P1"))
}
