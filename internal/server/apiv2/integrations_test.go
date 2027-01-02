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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/metrics/datadog"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

// What isn't there yet says so, and isn't in the features of the server.
func TestNotYet(t *testing.T) {
	c := newTester(t, Options{}, atelier(prometheus(t)))
	c.problem("/cluster-changes?status=x", http.StatusBadRequest, auth.CodeInvalidParameter)
	c.problemOf(c.sendBody(http.MethodPost, "/alerts/a/fix", `{"version": "x"}`, "Content-Type", "application/json"), "/alerts/a/fix", http.StatusNotImplemented, auth.CodeDatabaseRequired)

	for _, path := range []string{"/alerts/a/evidence", "/alerts/a/logs", "/alert-routes", "/alert-routes/a"} {
		c.problem(path, http.StatusNotImplemented, auth.CodeDatabaseRequired)
	}
	for _, r := range [][3]string{
		{http.MethodPut, "/alert-routes/a", `{"position": 1, "destinations": []}`},
		{http.MethodDelete, "/alert-routes/a", ""},
		{http.MethodPost, "/alert-routes/a/test", ""},
	} {
		c.problemOf(c.sendBody(r[0], r[1], r[2], "Content-Type", "application/json"), r[1], http.StatusNotImplemented, auth.CodeDatabaseRequired)
	}
}

// Services send alerts without an API key. Nothing else can be reached without one.
func TestAlertReceivers_NeedNoKey(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	newKey(t, db, "admin")
	c.problem("/alerts", http.StatusUnauthorized, auth.CodeKeyRequired)
	for _, body := range []string{"{}", "not JSON", strings.Repeat("x", maxDelivery+1)} {
		rec := c.sendBody(http.MethodPost, "/alert-receivers/alertmanager", body)
		c.problemOf(rec, "/alert-receivers/alertmanager", http.StatusNotFound, auth.CodeNotFound)
	}
	for _, r := range [][2]string{
		{http.MethodGet, "/alert-receivers/alertmanager"},
		{http.MethodPut, "/alert-receivers/alertmanager"},
		{http.MethodPost, "/alert-receivers/"},
		{http.MethodPost, "/alert-receivers/a/b"},
		{http.MethodPost, "/alert-receivers/../clusters"},
		{http.MethodPost, "/alert-receivers/..%2Fclusters"},
		{http.MethodPost, "/alert-receivers/A"},
		{http.MethodPost, "//alert-receivers/a"},
		{http.MethodPost, "/alerts/a/fix"},
	} {
		rec := c.send(r[0], r[1])
		assert.Equal(t, http.StatusUnauthorized, rec.Code, r)
	}
}

// tool is an integration for tests. passive ones only receive something.
type tool struct {
	err     error
	passive bool
}

func (t *tool) Check(context.Context) error { return t.err }

func (t *tool) CanCheck() bool { return !t.passive }

// tools makes the settings of these integrations, which are all set up with a token.
func tools(db *database.DB, all map[string]*tool) *checks.Checks {
	providers := append(make([]integration.Provider, 0, 1+len(all)), integration.Provider{
		Descriptor: integration.Descriptor{ID: "off", Name: "Off", Settings: []integration.Setting{{Variable: "SARTOR_OFF_TOKEN", Required: true}}},
	})
	for id, i := range all {
		providers = append(providers, integration.Provider{
			Descriptor: integration.Descriptor{
				ID: id, Name: strings.ToUpper(id), Kinds: []integration.Kind{integration.Messaging}, DocsURL: "https://docs.example.com", Rights: []string{"chat:write"},
				Settings: []integration.Setting{
					{Variable: "SARTOR_TOKEN", Secret: true, Required: true, Help: "The token"}, {Variable: "SARTOR_CHANNEL", Default: "C0"},
				},
			},
			New: func(integration.Env, integration.Deps) (integration.Instance, error) {
				if i == nil {
					return nil, errors.New("SARTOR_CHANNEL isn't the id of a channel")
				}
				return i, nil
			},
		})
	}
	lookup := func(name string) (string, bool) {
		value, ok := map[string]string{"SARTOR_TOKEN": "hunter2", "SARTOR_CHANNEL": "C1"}[name]
		return value, ok
	}
	return checks.New(integration.Load(providers, lookup, integration.Deps{}), db, logr.Discard())
}

// newTesterWithKey returns a tester whose key, which isn't in a database, is in every request.
func newTesterWithKey(t *testing.T, o Options, objs ...client.Object) *tester {
	c := newTester(t, o, objs...)
	protected := auth.Middleware(auth.Keys{Secret: map[string]bool{"key": true}}, c.handler.routes())
	c.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer key")
		protected.ServeHTTP(w, r)
	})
	return c
}

func (t *tester) integration(id string, header ...string) (i IntegrationStatus) {
	t.Helper()
	t.get("/integrations/"+id, &i, header...)
	return i
}

func (t *tester) testIntegration(id string, header ...string) (i IntegrationStatus) {
	t.Helper()
	path := "/integrations/" + id + "/test"
	t.answer(http.MethodPost, path, t.send(http.MethodPost, path, header...), http.StatusOK, &i)
	return i
}

func TestIntegrations_NothingSetUp(t *testing.T) {
	c := newTesterWithKey(t, Options{})
	var list IntegrationList
	c.get("/integrations", &list)
	ids := make([]string, 0, len(list.Items))
	for _, i := range list.Items {
		ids = append(ids, i.ID)
		assert.Equal(t, IntegrationNotConfigured, i.State, i.ID)
		assert.False(t, i.Testable, i.ID)
		for _, s := range i.Settings {
			assert.False(t, s.Set, s.Name)
		}
		c.problemOf(c.send(http.MethodPost, "/integrations/"+i.ID+"/test"), i.ID, http.StatusConflict, auth.CodeNotTestable)
	}
	assert.Equal(t, []string{"clickhouse", "datadog", "kargo", "prometheus"}, ids)
	c.problem("/integrations/other", http.StatusNotFound, auth.CodeNotFound)
	c.problemOf(c.send(http.MethodPost, "/integrations/other/test"), "/integrations/other/test", http.StatusNotFound, auth.CodeNotFound)
	rec := c.send(http.MethodPost, "/integrations")
	c.problemOf(rec, "/integrations", http.StatusMethodNotAllowed, auth.CodeMethodNotAllowed)
}

func TestIntegrations_Environment(t *testing.T) {
	db := databasetest.New(t)
	for name, db := range map[string]*database.DB{"database": db, "no database": nil} {
		t.Run(name, func(t *testing.T) {
			works, fails := &tool{}, &tool{err: fmt.Errorf("%w: ask https://me:hunter2@example.com", integration.ErrUnauthorized)}
			c := newTesterWithKey(t, Options{Integrations: tools(db, map[string]*tool{"works": works, "fails": fails, "wrong": nil, "passive": {passive: true}})})
			i := c.integration("works")
			assert.Equal(t, IntegrationStatus{
				ID: "works", Name: "WORKS", Kinds: []IntegrationKind{IntegrationMessaging}, DocsURL: "https://docs.example.com", ConfiguredBy: byEnvironment,
				State: IntegrationNotChecked, Testable: true, Rights: &[]string{"chat:write"},
				Settings: []IntegrationSetting{
					{Name: "SARTOR_TOKEN", Secret: true, Required: true, Set: true, Help: new("The token")}, {Name: "SARTOR_CHANNEL", Set: true, Default: new("C0")},
				},
			}, i)
			i = c.testIntegration("works")
			assert.Equal(t, IntegrationConnected, i.State)
			assert.WithinDuration(t, time.Now(), *i.CheckedAt, time.Minute)
			assert.Equal(t, i, c.integration("works"))

			i = c.testIntegration("fails")
			assert.Equal(t, IntegrationFailed, i.State)
			assert.Contains(t, *i.Message, "refused")
			assert.Equal(t, i, c.integration("fails"))
			fails.err = nil
			i = c.testIntegration("fails")
			assert.Equal(t, IntegrationConnected, i.State)
			assert.Nil(t, i.Message)

			i = c.integration("wrong")
			assert.Equal(t, IntegrationFailed, i.State)
			assert.Equal(t, "SARTOR_CHANNEL isn't the id of a channel", *i.Message)
			assert.Equal(t, IntegrationNotConfigured, c.integration("off").State)
			i = c.integration("passive")
			assert.Equal(t, IntegrationNotChecked, i.State)
			assert.Equal(t, "Nothing was sent yet", *i.Message)
			for _, id := range []string{"wrong", "off", "passive"} {
				assert.False(t, c.integration(id).Testable, id)
				c.problemOf(c.send(http.MethodPost, "/integrations/"+id+"/test"), id, http.StatusConflict, auth.CodeNotTestable)
			}
			rec := c.send(http.MethodGet, "/integrations")
			assert.NotContains(t, rec.Body.String(), "hunter2")
			if db == nil {
				return
			}
			require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return checks.Signal(t.Context(), tx, "passive") }))
			i = c.integration("passive")
			assert.Equal(t, IntegrationConnected, i.State)
			assert.NotNil(t, i.LastSignalAt)
			assert.Nil(t, i.CheckedAt)

			for problem, want := range map[error]IntegrationState{integration.ErrUnauthorized: IntegrationFailed, nil: IntegrationConnected} {
				require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return checks.Delivered(t.Context(), tx, "passive", problem) }))
				i = c.integration("passive")
				assert.Equal(t, want, i.State)
				assert.Equal(t, problem != nil, i.Message != nil)
				assert.NotNil(t, i.CheckedAt)
				assert.False(t, i.Testable)
			}
		})
	}
}

func TestIntegrations_WhoMayTest(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db, Integrations: tools(db, map[string]*tool{"a": {err: integration.ErrUnavailable}})}, atelier(prometheus(t)))
	admin, limited, viewer := newKey(t, db, access.Admin), newKey(t, db, access.Admin, "east"), newKey(t, db, access.Viewer, "east")
	c.problem("/integrations", http.StatusUnauthorized, auth.CodeKeyRequired)
	assert.Equal(t, IntegrationNotChecked, c.integration("a", viewer...).State)
	for name, key := range map[string][]string{"limited": limited, "viewer": viewer} {
		c.problemOf(c.send(http.MethodPost, "/integrations/a/test", key...), name, http.StatusForbidden, auth.CodeForbidden)
	}
	open := newTester(t, Options{Integrations: tools(nil, map[string]*tool{"a": {}})})
	open.problemOf(open.send(http.MethodPost, "/integrations/a/test"), "no keys at all", http.StatusUnauthorized, auth.CodeKeyRequired)
	c.problemOf(c.send(http.MethodPost, "/integrations/a/test"), "no key", http.StatusUnauthorized, auth.CodeKeyRequired)
	assert.Equal(t, IntegrationFailed, c.testIntegration("a", admin...).State)
	assert.Equal(t, IntegrationConnected, c.testIntegration("prometheus", admin...).State)

	var events AuditEventList
	c.get("/audit-events?action=integration.test", &events, admin...)
	require.Len(t, events.Items, 2, "only the tests that were made")
	assert.Equal(t, "prometheus", events.Items[0].Object.ID)
	assert.Equal(t, "a", events.Items[1].Object.ID)
	assert.Equal(t, "failed", string(events.Items[1].Result))
}

func TestIntegrations_Metrics(t *testing.T) {
	at := metav1.NewTime(newest)
	a := atelier(prometheus(t))
	c := newTesterWithKey(t, Options{}, a)
	i := c.integration("prometheus")
	assert.Equal(t, IntegrationNotChecked, i.State)
	assert.Equal(t, byAtelier, i.ConfiguredBy)
	assert.True(t, i.Testable)
	assert.True(t, i.Settings[0].Set)
	i = c.testIntegration("prometheus")
	assert.Equal(t, IntegrationConnected, i.State)
	assert.NotNil(t, i.CheckedAt)
	assert.Equal(t, IntegrationNotChecked, c.integration("prometheus").State, "what the controller finds is what counts")
	assert.Equal(t, IntegrationNotConfigured, c.integration("clickhouse").State)

	a = atelier(prometheus(t))
	a.Status.PrometheusConnected, a.Status.LastPrometheusCheck = true, &at
	i = newTesterWithKey(t, Options{}, a).integration("prometheus")
	assert.Equal(t, IntegrationConnected, i.State)
	assert.True(t, i.CheckedAt.Equal(newest))

	click := atelier(prometheus(t))
	click.Spec.MetricsSource = &autoscalingv1alpha1.MetricsSourceConfig{
		Type: autoscalingv1alpha1.MetricsSourceClickHouse, ClickHouse: &autoscalingv1alpha1.ClickHouseConfig{URL: "http://127.0.0.1:1/?token=hunter2"},
	}
	c = newTesterWithKey(t, Options{}, click)
	assert.Equal(t, IntegrationNotConfigured, c.integration("prometheus").State)
	i = c.testIntegration("clickhouse")
	assert.Equal(t, IntegrationFailed, i.State)
	assert.NotContains(t, *i.Message, "hunter2")
	c.problemOf(c.send(http.MethodPost, "/integrations/prometheus/test"), "", http.StatusConflict, auth.CodeNotTestable)
}

// A tool that is more than a source of metrics has one entry.
func TestIntegrations_MetricsAndMore(t *testing.T) {
	click := func(url string) *autoscalingv1alpha1.Atelier {
		return &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: autoscalingv1alpha1.AtelierSpec{
			MetricsSource: &autoscalingv1alpha1.MetricsSourceConfig{
				Type: autoscalingv1alpha1.MetricsSourceClickHouse, ClickHouse: &autoscalingv1alpha1.ClickHouseConfig{URL: url},
			},
		}}
	}
	answers := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer answers.Close()
	works, fails := &tool{}, &tool{err: integration.ErrUnauthorized}
	both := []IntegrationKind{IntegrationMessaging, IntegrationMetrics}

	for name, test := range map[string]struct {
		tool     *tool
		url      string
		want     IntegrationState
		messages []string
	}{
		"both work":      {works, answers.URL, IntegrationConnected, nil},
		"tool fails":     {fails, answers.URL, IntegrationFailed, []string{"the credential was refused"}},
		"metrics fail":   {works, "http://127.0.0.1:1", IntegrationFailed, []string{"Metrics: "}},
		"both fail":      {fails, "http://127.0.0.1:1", IntegrationFailed, []string{"the credential was refused. Metrics: "}},
		"metrics, wrong": {nil, answers.URL, IntegrationFailed, []string{"SARTOR_CHANNEL"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTesterWithKey(t, Options{Integrations: tools(nil, map[string]*tool{"clickhouse": test.tool})}, click(test.url))
			var list IntegrationList
			c.get("/integrations", &list)
			assert.Len(t, list.Items, 5)
			i := c.integration("clickhouse")
			assert.Equal(t, both, i.Kinds)
			assert.Equal(t, byEnvironment, i.ConfiguredBy)
			assert.Equal(t, "SARTOR_TOKEN", i.Settings[0].Name)
			assert.Equal(t, "spec.metricsSource.clickhouse.url", i.Settings[2].Name)
			i = c.testIntegration("clickhouse")
			assert.Equal(t, test.want, i.State)
			for _, message := range test.messages {
				assert.Contains(t, *i.Message, message)
			}
			if test.messages == nil {
				assert.Nil(t, i.Message)
				assert.NotNil(t, i.CheckedAt)
			}
		})
	}

	t.Run("not used for metrics", func(t *testing.T) {
		c := newTesterWithKey(t, Options{Integrations: tools(nil, map[string]*tool{"clickhouse": works})}, prometheus(t))
		i := c.testIntegration("clickhouse")
		assert.Equal(t, IntegrationConnected, i.State)
		assert.Equal(t, both, i.Kinds)
		assert.Len(t, i.Settings, 2)
	})
	t.Run("only used for metrics", func(t *testing.T) {
		off := tools(nil, map[string]*tool{"clickhouse": works})
		off.Set = integration.Load([]integration.Provider{{Descriptor: integration.Descriptor{
			ID: "clickhouse", Name: "More", Kinds: []integration.Kind{integration.Messaging},
			Settings: []integration.Setting{{Variable: "SARTOR_OFF_TOKEN", Required: true}},
		}}}, func(string) (string, bool) { return "", false }, integration.Deps{})
		i := newTesterWithKey(t, Options{Integrations: off}, click(answers.URL)).testIntegration("clickhouse")
		assert.Equal(t, IntegrationConnected, i.State)
		assert.Equal(t, byAtelier, i.ConfiguredBy)
		assert.Equal(t, "More", i.Name)
		assert.Equal(t, both, i.Kinds)
	})
}

func TestIntegrations_Datadog(t *testing.T) {
	at := metav1.NewTime(newest)
	a := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	a.Spec.MetricsSource = &autoscalingv1alpha1.MetricsSourceConfig{
		Type: autoscalingv1alpha1.MetricsSourceDatadog, Datadog: &autoscalingv1alpha1.DatadogConfig{Site: "datadoghq.eu"},
	}
	a.Status.MetricsSourceType, a.Status.MetricsSourceConnected = autoscalingv1alpha1.MetricsSourceDatadog, true
	a.Status.LastMetricsSourceCheck = &at
	for name, test := range map[string]struct {
		settings map[string]string
		by       string
		state    IntegrationState
		set      int
	}{
		"metrics": {nil, byAtelier, IntegrationConnected, 1},
		"metrics and logs": {map[string]string{
			"SARTOR_DATADOG_SITE": "datadoghq.eu", "SARTOR_DATADOG_API_KEY": "invented-api", "SARTOR_DATADOG_APP_KEY": "invented-app",
		}, byEnvironment, IntegrationNotChecked, 4},
	} {
		t.Run(name, func(t *testing.T) {
			set := integration.Load([]integration.Provider{datadog.Provider}, func(name string) (string, bool) { v, ok := test.settings[name]; return v, ok }, integration.Deps{})
			c := newTesterWithKey(t, Options{Integrations: checks.New(set, nil, logr.Discard())}, a.DeepCopy())
			i := c.integration("datadog")
			assert.Equal(t, test.state, i.State)
			assert.EqualValues(t, test.by, i.ConfiguredBy)
			assert.Equal(t, []IntegrationKind{IntegrationLogs, IntegrationMetrics}, i.Kinds)
			assert.True(t, i.Testable)
			count := 0
			for _, s := range i.Settings {
				if s.Set {
					count++
				}
			}
			assert.Equal(t, test.set, count)
		})
	}
	assert.Equal(t, new(true), service.MetricsSourceSummaryOf(a).Connected)
}

func TestIntegrationEntry_CheckedAt(t *testing.T) {
	early, late := newest.Add(-time.Hour), newest
	at := func(own, metrics *time.Time) *time.Time {
		return integrationEntry{
			own: &IntegrationStatus{State: IntegrationConnected, CheckedAt: own}, metrics: &IntegrationStatus{State: IntegrationConnected, CheckedAt: metrics},
		}.status().CheckedAt
	}
	assert.Equal(t, &early, at(&early, &late))
	assert.Equal(t, &early, at(&late, &early))
	assert.Nil(t, at(&late, nil))
	assert.Nil(t, at(nil, &late))
}

func TestIntegrations_Kargo(t *testing.T) {
	db := databasetest.New(t)
	agents := clusters.NewStore(db)
	for name, collectors := range map[string]string{
		"east":  `[{"capability":"collector.kargo/v1","kind":"Promotion","state":"active"},{"capability":"collector.kargo/v1","kind":"Stage","state":"active"}]`,
		"west":  `[{"capability":"collector.kargo/v1","kind":"Promotion","state":"forbidden","message":"no permission"},{"capability":"collector.kargo/v1","kind":"Stage","state":"active"}]`,
		"north": `[{"capability":"collector.kargo/v1","kind":"Promotion","state":"notInstalled"}]`,
		"gone":  `[]`,
		"new":   `[]`,
		"off":   `[{"capability":"other","kind":"Deployment","state":"active"}]`,
		"old":   `[{"capability":"other","kind":"Deployment","state":"forbidden"}]`,
	} {
		require.NoError(t, agents.Create(t.Context(), name, actor.Actor{Kind: actor.System}))
		capability, seen := agentlink.CapabilityKargo, "now()"
		switch name {
		case "old":
			capability = "snapshot/v1"
		case "gone":
			seen = "now() - interval '1 day'"
		}
		_, err := db.Exec(t.Context(), `UPDATE agents SET registered_at = `+seen+`, connected_at = `+seen+`, last_seen_at = `+seen+`, capabilities = ARRAY[$2], collectors = $3
			FROM clusters c WHERE c.id = cluster_id AND c.name = $1`, name, capability, collectors)
		require.NoError(t, err)
		if name != "gone" {
			_, err = db.Exec(t.Context(), `INSERT INTO agent_certificates (fingerprint, cluster_id, public_key, certificate, expires_at)
				SELECT sha256(name::bytea), id, '', '', now() + interval '1 day' FROM clusters WHERE name = $1`, name)
			require.NoError(t, err)
		}
	}
	c := newTester(t, Options{Database: db, Agents: agents})
	i := c.integration("kargo", newKey(t, db, access.Admin)...)
	assert.Equal(t, IntegrationFailed, i.State, "the worst of them")
	assert.Equal(t, byAgent, i.ConfiguredBy)
	assert.False(t, i.Testable)
	states := map[string]IntegrationState{}
	for _, k := range *i.Clusters {
		states[k.Cluster] = k.State
		if k.Cluster == "west" {
			assert.Equal(t, "no permission", *k.Message)
		}
		if k.Cluster == "off" {
			assert.Equal(t, "Not turned on in the agent", *k.Message)
		}
	}
	assert.Equal(t, map[string]IntegrationState{
		"east": IntegrationConnected, "west": IntegrationFailed, "north": IntegrationNotConfigured, "gone": IntegrationNotChecked,
		"new": IntegrationNotChecked, "off": IntegrationNotConfigured,
	}, states)

	i = c.integration("kargo", newKey(t, db, access.Viewer, "east", "old", "off")...)
	assert.Equal(t, IntegrationConnected, i.State, "a key only shows its clusters")
	assert.Len(t, *i.Clusters, 2)

	i = c.integration("kargo", keyFor(t, db, apikey.Key{Role: access.Viewer, Clusters: []string{"w*"}, Namespaces: []string{"shop"}})...)
	require.Len(t, *i.Clusters, 1)
	assert.Equal(t, IntegrationFailed, i.State)
	assert.Equal(t, "Ask somebody who can see the whole cluster", *(*i.Clusters)[0].Message, "the message can name other namespaces")
}

func TestShow_NothingYet(t *testing.T) {
	for want, kinds := range map[string][]IntegrationKind{
		"Nothing was received yet":         {IntegrationAlerts, IntegrationLogs},
		"Nothing was sent yet":             {IntegrationMessaging},
		"Nothing was sent or received yet": {IntegrationMessaging, IntegrationAlerts},
	} {
		i := IntegrationStatus{Kinds: kinds}
		show(&i, checks.Result{}, false)
		assert.Equal(t, IntegrationNotChecked, i.State)
		assert.Equal(t, want, *i.Message)
	}
}

func TestShow_Polled(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		result  checks.Result
		state   IntegrationState
		message string
	}{
		"nothing yet":                  {checks.Result{}, IntegrationNotChecked, ""},
		"read":                         {checks.Result{LastPollAt: &now}, IntegrationConnected, ""},
		"not everything":               {checks.Result{LastPollAt: &now, PollMessage: "one is missing"}, IntegrationConnected, "one is missing"},
		"not everything, checked":      {checks.Result{CheckedAt: &now, LastPollAt: &now, PollMessage: "one is missing"}, IntegrationConnected, "one is missing"},
		"fails":                        {checks.Result{LastPollAt: &now, PollCode: integration.CodeUnavailable, PollMessage: "away"}, IntegrationFailed, "away"},
		"fails from the start":         {checks.Result{PollCode: integration.CodeUnavailable, PollMessage: "away"}, IntegrationFailed, "away"},
		"fails although the key is ok": {checks.Result{CheckedAt: &now, PollCode: integration.CodeUnavailable, PollMessage: "away"}, IntegrationFailed, "away"},
		"both fail":                    {checks.Result{CheckedAt: &now, Code: integration.CodeUnauthorized, Message: "View data", PollCode: integration.CodeUnauthorized, PollMessage: "no"}, IntegrationFailed, "View data"},
	} {
		i := IntegrationStatus{Kinds: []IntegrationKind{IntegrationAlerts}}
		show(&i, c.result, true)
		assert.Equal(t, c.state, i.State, name)
		assert.Equal(t, c.message, value(i.Message, ""), name)
		assert.Equal(t, c.result.LastPollAt != nil, i.LastPollAt != nil, name)
	}
}
