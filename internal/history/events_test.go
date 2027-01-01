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
package history

import (
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

func TestRecorder_Events(t *testing.T) {
	db := databasetest.New(t)
	log := audit.NewLog(db, home, logr.Discard())
	s := &tailorings{items: []autoscalingv1alpha1.Tailoring{tailoring("a", "web")}}
	a := &s.items[0]
	r := NewRecorder(s.list, home, logr.Discard())
	version := "2"
	// news saves the changes and returns what is new in the audit log.
	known := map[string]bool{}
	news := func(changes ...autoscalingv1alpha1.ChangeRecord) (actions []audit.Action, last audit.Event) {
		t.Helper()
		version += "0"
		a.ResourceVersion, a.Status.Changes = version, changes
		record(t, db, r)
		events, err := log.Events(t.Context(), audit.Query{Scope: access.Everything(), Limit: 100})
		require.NoError(t, err)
		for _, e := range events {
			if !known[e.ID] {
				known[e.ID] = true
				actions, last = append(actions, e.Action), e
			}
		}
		return actions, last
	}
	old := change(1, "open", at(-1, 0))
	actions, _ := news(old)
	assert.Empty(t, actions, "it is from before there was an audit log")
	old.State = "closed"
	actions, _ = news(old)
	assert.Equal(t, []audit.Action{audit.ChangeClosed}, actions, "but this is news")
	actions, _ = news(old)
	assert.Empty(t, actions)

	c := change(2, "open", metav1.NewTime(time.Now().Add(time.Second)))
	c.Provider = "github"
	actions, e := news(c, old)
	assert.Equal(t, []audit.Action{audit.ChangeOpened}, actions)
	assert.Equal(t, audit.Object{
		Type: audit.TypeChange, ID: e.Object.ID, Cluster: home, Namespace: "apps", Group: "apps", Kind: "Deployment", Name: "web",
	}, e.Object)
	assert.Equal(t, actor.Actor{Kind: actor.System, Name: "sartor", Origin: actor.OriginController}, e.Actor)
	assert.Equal(t, c.PRUrl, e.Details["url"])
	c.Provider = "GitHub"
	actions, _ = news(c, old)
	assert.Empty(t, actions, "nothing happened to the pull request")

	for _, state := range []struct {
		name   string
		action audit.Action
	}{{"closed", audit.ChangeClosed}, {"open", audit.ChangeReopened}, {"merged", audit.ChangeMerged}} {
		c.State = state.name
		if state.name == "merged" {
			c.MergedAt = new(metav1.NewTime(time.Now().Add(2 * time.Second)))
		}
		actions, _ = news(c, old)
		assert.Equal(t, []audit.Action{state.action}, actions)
	}
	for phase, want := range map[autoscalingv1alpha1.VerificationPhase][]audit.Action{
		"Pending": nil, autoscalingv1alpha1.VerificationRegressed: {audit.ChangeRegressed},
	} {
		c.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: phase, CheckedAt: new(metav1.NewTime(time.Now())), Message: "More restarts."}
		actions, e = news(c, old)
		assert.Equal(t, want, actions)
	}
	c.Verification.Phase = autoscalingv1alpha1.VerificationVerified
	actions, _ = news(c, old)
	assert.Equal(t, []audit.Action{audit.ChangeVerified}, actions)

	// The change is lost, but not the audit log.
	_, err := db.Exec(t.Context(), "DELETE FROM changes")
	require.NoError(t, err)
	actions, _ = news(c, old)
	assert.Empty(t, actions)
}

// TestCurrent_Index asks for ids that nobody has in a large table, which must not be read for that.
func TestCurrent_Index(t *testing.T) {
	db := databasetest.New(t)
	for _, sql := range []string{
		"INSERT INTO clusters (name) VALUES ('east')",
		"INSERT INTO workloads (cluster_id, namespace, api_group, kind, name, component) SELECT id, 'shop', 'apps', 'Deployment', 'web', '' FROM clusters",
		`INSERT INTO changes (id, workload_id, tailoring_cluster, tailoring_namespace, tailoring_name, state, created_at, record)
			SELECT 'chg_' || i, w.id, 'east', 'shop', 'web', 'merged', now(), CASE WHEN i % 100 = 0
				THEN jsonb_build_object('formerIds', jsonb_build_array('chg_a' || i, 'chg_b' || i)) ELSE '{}' END
			FROM workloads w, generate_series(1, 20000) i`,
	} {
		_, err := db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	for _, statistics := range []bool{false, true} {
		if statistics {
			_, err := db.Exec(t.Context(), "ANALYZE changes")
			require.NoError(t, err)
		}
		var plan strings.Builder
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error {
			var line string
			err := rows.Scan(&line)
			plan.WriteString(line + "\n")
			return err
		}, "EXPLAIN "+currentChange, "chg_none"))
		assert.Contains(t, plan.String(), "changes_former_ids")
		assert.NotContains(t, plan.String(), "Seq Scan")
	}
	for id, want := range map[string]string{"chg_a300": "chg_300", "chg_b300": "chg_300", "chg_300": "", "chg_none": "", "none": ""} {
		current, err := NewReader(db).Current(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, want, current, id)
	}
}
