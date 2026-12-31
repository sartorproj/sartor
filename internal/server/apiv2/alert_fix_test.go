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

	// Without any keys everybody may do everything else.
	propose(http.StatusUnauthorized, auth.CodeKeyRequired, fix, body)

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
