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
package alerts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/alertmanager"
	"github.com/sartorproj/sartor/internal/targetkind"
	"github.com/sartorproj/sartor/internal/visible"
)

const (
	token       = "invented-token-of-alertmanager-1"
	tokenBefore = "invented-token-of-alertmanager-0"

	am = "alertmanager"
	// signed is a receiver that proves itself with the body, and says when something was so.
	signed = "signed"
)

// signedReceiver gets a Delivery as it is.
type signedReceiver struct{}

func (signedReceiver) Check(context.Context) error { return nil }

func (signedReceiver) Verify(h http.Header, body []byte, _ time.Time) error {
	if h.Get("Signature") != fmt.Sprint("signed ", len(body)) {
		return integration.ErrUnauthorized
	}
	return nil
}

func (signedReceiver) Parse(_ http.Header, body []byte) (d integration.Delivery, err error) {
	return d, json.Unmarshal(body, &d)
}

type fixture struct {
	*Alerts

	t   *testing.T
	db  *database.DB
	log *strings.Builder
}

func newFixture(t *testing.T) *fixture { return fixtureFor(t, databasetest.New(t)) }

func fixtureFor(t *testing.T, db *database.DB, more ...string) *fixture {
	t.Helper()
	settings := map[string]string{"SARTOR_ALERTMANAGER_TOKEN": token, "SARTOR_ALERTMANAGER_TOKEN_PREVIOUS": tokenBefore, "SARTOR_SIGNED_KEY": "x"}
	for i := 0; i < len(more); i += 2 {
		settings[more[i]] = more[i+1]
	}
	set := integration.Load([]integration.Provider{alertmanager.Provider, {
		Descriptor: integration.Descriptor{ID: signed, Settings: []integration.Setting{{Variable: "SARTOR_SIGNED_KEY", Required: true}}},
		New:        func(integration.Env, integration.Deps) (integration.Instance, error) { return signedReceiver{}, nil },
	}}, func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, integration.Deps{})
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	log := &strings.Builder{}
	f := &fixture{t: t, db: db, log: log}
	f.Alerts = New(Options{
		DB: db, Integrations: set, TargetKinds: kinds,
		Log: funcr.New(func(prefix, args string) { log.WriteString(prefix + " " + args + "\n") }, funcr.Options{}),
	})
	f.started = time.Now().Add(-2 * settling)
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	_, err := f.db.Exec(f.t.Context(), sql, args...)
	require.NoError(f.t, err)
}

// pass moves everything into the past, as if so much time had gone by.
func (f *fixture) pass(d time.Duration) {
	f.t.Helper()
	for table, columns := range map[string][]string{
		"alerts": {"opened_at", "ended_at", "last_seen_at"}, "alert_signals": {"starts_at", "ends_at", "state_at", "last_seen_at"},
		"incidents": {"started_at", "ended_at", "state_at", "last_seen_at"}, "alert_deliveries": {"received_at"}, "integration_checks": {"last_signal_at"},
	} {
		set := make([]string, 0, len(columns))
		for _, c := range columns {
			set = append(set, c+" = "+c+" - $1::interval")
		}
		f.exec("UPDATE "+table+" SET "+strings.Join(set, ", "), d)
	}
}

func bearer(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

func (f *fixture) send(receiver string, h http.Header, body string) error {
	v, err := f.Begin(receiver, "192.0.2.1:1234", h)
	if err != nil {
		return err
	}
	defer v.End()
	return v.Deliver(f.t.Context(), h, []byte(body))
}

// amAlert is an alert of Alertmanager. It started some time ago, and ended if ended isn't
// negative.
type amAlert struct {
	fingerprint    string
	labels         map[string]string
	started, ended time.Duration
}

const firing = time.Duration(-1)

// amBody is what Alertmanager sends about these alerts.
func amBody(group string, alerts ...amAlert) string {
	list := make([]map[string]any, 0, len(alerts))
	now := time.Now()
	for _, a := range alerts {
		one := map[string]any{
			"status": "firing", "labels": a.labels, "annotations": map[string]string{"summary": "Something is wrong with " + a.fingerprint},
			"startsAt": now.Add(-a.started), "endsAt": time.Time{}, "fingerprint": a.fingerprint,
		}
		if a.ended != firing {
			one["status"], one["endsAt"] = "resolved", now.Add(-a.ended)
		}
		list = append(list, one)
	}
	body, err := json.Marshal(map[string]any{"version": "4", "groupKey": group, "alerts": list})
	if err != nil {
		panic(err)
	}
	return string(body)
}

func (f *fixture) alertmanager(body string) {
	f.t.Helper()
	require.NoError(f.t, f.send(am, bearer(token), body))
}

func (f *fixture) signed(id string, signals ...integration.Signal) {
	f.t.Helper()
	body, err := json.Marshal(integration.Delivery{ID: id, Signals: signals})
	require.NoError(f.t, err)
	require.NoError(f.t, f.send(signed, http.Header{"Signature": {fmt.Sprint("signed ", len(body))}}, string(body)))
}

func (f *fixture) list() []Alert {
	f.t.Helper()
	list, total, err := f.List(f.t.Context(), visible.Everything(), Filter{Limit: 1000})
	require.NoError(f.t, err)
	require.Len(f.t, list, total)
	return list
}

// one returns the only alert.
func (f *fixture) one() *Detail {
	f.t.Helper()
	list := f.list()
	require.Len(f.t, list, 1)
	d, err := f.Get(f.t.Context(), visible.Everything(), list[0].ID)
	require.NoError(f.t, err)
	return d
}

func (f *fixture) detail(id string) *Detail {
	f.t.Helper()
	d, err := f.Get(f.t.Context(), visible.Everything(), id)
	require.NoError(f.t, err)
	return d
}

// placed runs PlaceJob.
func (f *fixture) placed() {
	f.t.Helper()
	require.NoError(f.t, f.placeAgain(f.t.Context(), f.db.InTx))
}

func (f *fixture) maintained() {
	f.t.Helper()
	require.NoError(f.t, f.maintain(f.t.Context(), f.db.InTx))
}

// events returns the actions in the audit log, oldest first.
func (f *fixture) events() (actions []string) {
	f.t.Helper()
	require.NoError(f.t, f.db.Query(f.t.Context(), func(rows pgx.Rows) error {
		var a string
		err := rows.Scan(&a)
		actions = append(actions, a)
		return err
	}, "SELECT action FROM audit_events ORDER BY occurred_at"))
	return actions
}
