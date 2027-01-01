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
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/auth"
)

// TestAlertFix asks for fixes over the API. Package alertfix tests how they get to Git.
func TestAlertFix(t *testing.T) {
	c, db := newHidingTester(t)
	const alert, fix, body = "/alerts/shop-alert", "/alerts/shop-alert/fix", `{"version": "one"}`
	exec(t, db, "UPDATE alerts SET kind = 'Deployment', api_group = 'apps', name = 'web' WHERE id = 'shop-alert'")
	exec(t, db, `INSERT INTO alert_fixes (alert_id, version, state, reason, message, proposal)
		SELECT id, 'one', 'ready', 'OOMKilled', 'It was killed', jsonb_build_object(
			'generation', generation, 'place', md5(concat_ws('|', cluster_id, namespace, api_group, kind, name)),
			'before', '[{"name": "app", "limits": {"memory": "512Mi"}}]'::jsonb, 'after', '[{"name": "app", "limits": {"memory": "615Mi"}}]'::jsonb,
			'cost', '{"difference": 1.5, "currency": "USD"}'::jsonb, 'target', '{"repository": "acme/apps", "path": "web.yaml"}'::jsonb)
		FROM alerts WHERE id = 'shop-alert'`)
	propose := func(status int, code, path, body string, header ...string) {
		t.Helper()
		rec := c.sendBody(http.MethodPost, path, body, header...)
		var p auth.Problem
		require.Equal(t, status, rec.Code, rec.Body)
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &p))
		assert.Equal(t, code, p.Code)
	}

	key := func(role access.Role, namespace string) []string {
		return keyFor(t, db, apikey.Key{Role: role, Clusters: []string{"east"}, Namespaces: []string{namespace}})
	}
	operator := key(access.Operator, "shop")
	propose(http.StatusUnauthorized, auth.CodeKeyRequired, fix, body)
	propose(http.StatusForbidden, auth.CodeForbidden, fix, body, key(access.Viewer, "shop")...)
	propose(http.StatusNotFound, auth.CodeNotFound, fix, body, key(access.Operator, "bank")...)
	propose(http.StatusNotFound, auth.CodeNotFound, "/alerts/"+hidden+"-alert/fix", body, operator...)
	propose(http.StatusNotFound, auth.CodeNotFound, "/alerts/none/fix", body, operator...)
	propose(http.StatusConflict, auth.CodeFixChanged, fix, `{"version": "two"}`, operator...)
	admin := newKey(t, db, access.Admin)
	var events AuditEventList
	c.get("/audit-events?action=fix.propose", &events, admin...)
	assert.Empty(t, events.Items, "nothing was sent")

	var d AlertDetail
	c.get(alert, &d, key(access.Viewer, "shop")...)
	x := d.ProposedFix
	assert.Equal(t, FixReady, x.State)
	assert.Equal(t, "one", *x.Version)
	assert.Equal(t, "OOMKilled", *x.Reason)
	require.NotNil(t, x.After)
	assert.Equal(t, "615Mi", (*x.After)[0].Limits.Memory.String())
	assert.InDelta(t, 1.5, x.CostPerMonth.Difference, 0.001)
	assert.Equal(t, "acme/apps", x.Target.Repository)
	assert.Nil(t, x.Change)

	// It is about another workload for a moment, which this fix isn't for.
	exec(t, db, "UPDATE alerts SET namespace = 'bank', name = 'vault' WHERE id = 'shop-alert'")
	d = AlertDetail{}
	c.get(alert, &d, key(access.Viewer, "bank")...)
	assert.Equal(t, FixPending, d.ProposedFix.State)
	assert.Nil(t, d.ProposedFix.After)
	assert.Nil(t, d.ProposedFix.Target)
	propose(http.StatusConflict, auth.CodeFixChanged, fix, body, key(access.Operator, "bank")...)
	propose(http.StatusNotFound, auth.CodeNotFound, fix, body, operator...)
	assert.Equal(t, http.StatusNotFound, c.send(http.MethodGet, alert, operator...).Code)
	exec(t, db, "UPDATE alerts SET namespace = 'shop', name = 'web' WHERE id = 'shop-alert'")

	// There is a pull request already.
	web := analyzed("east", "shop", "web", "250m")
	open := change(10, "open", 1)
	open.Written[0].Limits = &autoscalingv1alpha1.ResourceValues{Memory: ptr.To(resource.MustParse("615Mi"))}
	web.Status.Changes = []autoscalingv1alpha1.ChangeRecord{open}
	record(t, db, web)
	exec(t, db, `UPDATE alert_fixes SET state = 'alreadyOpen', change_id = (SELECT h.id FROM changes h JOIN workloads w ON w.id = h.workload_id JOIN clusters c ON c.id = w.cluster_id
		WHERE c.name = 'east' AND w.namespace = 'shop' AND w.name = 'web' AND h.state = 'open')`)
	var sent Change
	c.answer(http.MethodPost, fix, c.sendBody(http.MethodPost, fix, body, operator...), http.StatusAccepted, &sent)
	assert.Equal(t, 10, *sent.Number)
	d = AlertDetail{}
	c.get(alert, &d, operator...)
	assert.Equal(t, FixAlreadyOpen, d.ProposedFix.State)
	assert.Equal(t, sent.ID, *d.ProposedFix.Change)

	exec(t, db, "UPDATE alert_fixes SET state = 'notPossible', reason = 'OtherCause', message = 'It was changed', version = '', change_id = ''")
	propose(http.StatusConflict, auth.CodeFixNotPossible, fix, body, operator...)
	d = AlertDetail{}
	c.get(alert, &d, operator...)
	assert.Equal(t, FixNotPossible, d.ProposedFix.State)
	require.NotNil(t, d.ProposedFix.Recommendation, "the normal one stays")
	assert.Equal(t, http.StatusOK, c.send(http.MethodGet, (*d.ProposedFix.Recommendation)[len(auth.PathV2):], operator...).Code)
}

// TestAlertFix_NoKeys has a server without any API keys, where everybody may do everything
// else. It also analyzes nothing.
func TestAlertFix_NoKeys(t *testing.T) {
	db := databasetest.New(t)
	c := newTester(t, Options{Database: db})
	addAgent(t, db, "east")
	addAgent(t, db, hidden+"-cluster")
	addAlertsAndChanges(t, db)
	const fix, body = "/alerts/shop-alert/fix", `{"version": "one"}`
	c.problemOf(c.sendBody(http.MethodPost, fix, body), fix, http.StatusUnauthorized, auth.CodeKeyRequired)

	operator := newKey(t, db, access.Operator)
	c.problemOf(c.sendBody(http.MethodPost, fix, body, operator...), fix, http.StatusConflict, auth.CodeFixNotPossible)
	var d AlertDetail
	c.get("/alerts/shop-alert", &d, operator...)
	assert.Equal(t, FixNotPossible, d.ProposedFix.State)
	assert.Equal(t, "NotSupported", *d.ProposedFix.Reason)
}

func TestAlertFix_Fails(t *testing.T) {
	c, db := newHidingTester(t)
	operator := keyFor(t, db, apikey.Key{Role: access.Operator, Clusters: []string{"east"}, Namespaces: []string{"shop"}})
	exec(t, db, "ALTER TABLE alert_fixes RENAME TO away")
	assert.Equal(t, http.StatusServiceUnavailable, c.send(http.MethodGet, "/alerts/shop-alert", operator...).Code)
	assert.Equal(t, http.StatusServiceUnavailable, c.sendBody(http.MethodPost, "/alerts/shop-alert/fix", `{"version": "one"}`, operator...).Code)
	exec(t, db, "ALTER TABLE away RENAME TO alert_fixes")

	// It was merged, and helped.
	web := analyzed("east", "shop", "web", "250m")
	merged := change(10, "merged", 1)
	merged.Written[0].Limits = &autoscalingv1alpha1.ResourceValues{Memory: ptr.To(resource.MustParse("615Mi"))}
	merged.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationVerified}
	web.Status.Changes = []autoscalingv1alpha1.ChangeRecord{merged}
	record(t, db, web)
	exec(t, db, `INSERT INTO alert_fixes (alert_id, version, state, reason, message, proposal, change_id)
		SELECT a.id, 'one', 'alreadyOpen', 'OOMKilled', 'It was killed', jsonb_build_object(
			'generation', a.generation, 'place', md5(concat_ws('|', a.cluster_id, a.namespace, a.api_group, a.kind, a.name)),
			'after', '[{"name": "app", "limits": {"memory": "615Mi"}}]'::jsonb,
			'for', '{"home": "east", "key": {"Namespace": "shop", "Name": "web"}}'::jsonb), h.id
		FROM alerts a, changes h JOIN workloads w ON w.id = h.workload_id JOIN clusters c ON c.id = w.cluster_id
		WHERE a.id = 'shop-alert' AND c.name = 'east' AND w.namespace = 'shop' AND w.name = 'web' AND h.record->>'prNumber' = '10'`)
	const fix, body = "/alerts/shop-alert/fix", `{"version": "one"}`
	c.problemOf(c.sendBody(http.MethodPost, "/alerts/none/fix", body, operator...), "/alerts/none/fix", http.StatusNotFound, auth.CodeNotFound)
	var d AlertDetail
	c.get("/alerts/shop-alert", &d, operator...)
	require.NotNil(t, d.ProposedFix.Outcome, "%+v", d.ProposedFix)
	assert.Equal(t, AlertFixOutcome("helped"), *d.ProposedFix.Outcome)

	// Somebody else has just asked for it.
	exec(t, db, `UPDATE alert_fixes SET state = 'ready', change_id = '', proposal = jsonb_set(proposal, '{asked}', jsonb_build_object('by', '{"kind": "apiKey", "id": "another"}'::jsonb, 'at', now()))`)
	c.problemOf(c.sendBody(http.MethodPost, fix, body, operator...), fix, http.StatusServiceUnavailable, auth.CodeTimeout)
}
