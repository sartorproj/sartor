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
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

const eastPath = "/clusters/east/namespaces/apps/workloads/Deployment/"

func bareDeployment(name string, annotations map[string]string) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: name, Annotations: annotations}}
}

func codesOf(e EffectiveSettings) (codes []string) {
	for _, b := range e.Writes.BlockedBy {
		codes = append(codes, b.Code)
	}
	return codes
}

func namesOf(changes []SettingChange) (names []string) {
	for _, c := range changes {
		names = append(names, c.Name)
	}
	return names
}

func settingOf(t *testing.T, list []EffectiveSetting, name string) EffectiveSetting {
	t.Helper()
	i := slices.IndexFunc(list, func(s EffectiveSetting) bool { return s.Name == name })
	require.GreaterOrEqual(t, i, 0, name)
	return list[i]
}

// newPolicyTester returns a server that knows the clusters with an agent.
func newPolicyTester(t *testing.T, db *database.DB, objs ...client.Object) *tester {
	t.Helper()
	kube := fakeClient(objs...)
	f := fleet.New(fleet.Options{
		DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(), Kubernetes: kube, Own: store.Kubernetes{Client: kube},
		Cluster: home, Log: logr.Discard(),
	})
	return newTesterFor(t, Options{Database: db, Agents: clusters.NewStore(db), Fleet: f}, kube)
}

func TestPolicies(t *testing.T) {
	db := databasetest.New(t)
	own := tailoring("", "apps", "web")
	own.Spec.AnalysisWindow = new(autoscalingv1alpha1.Duration("72h"))
	profile := &autoscalingv1alpha1.FitProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "balanced"}, Spec: autoscalingv1alpha1.FitProfileSpec{Strategy: "percentile"},
	}
	east := fleettest.NewCluster(t, db, "east", own, profile, bareDeployment("web", nil),
		bareDeployment("api", map[string]string{policies.AnnotationWriteBack: "disabled"}))
	c := newPolicyTester(t, db, tailoring("", "apps", "web"), tailoring("east", "apps", "api"), prometheus(t))
	admin, operator, viewer := newKey(t, db, access.Admin), newKey(t, db, access.Operator), newKey(t, db, access.Viewer)
	limited := newKey(t, db, access.Admin, "west")

	put := func(path, body string, status int, out any, key []string, header ...string) {
		t.Helper()
		rec := c.sendBody(http.MethodPut, path, body, slices.Concat(key, header)...)
		c.answer(http.MethodPut, path, rec, status, out)
		assert.NotEmpty(t, rec.Header().Get("ETag"))
	}
	refused := func(method, path, body string, status int, code string, header ...string) {
		t.Helper()
		c.problemOf(c.sendBody(method, path, body, header...), path, status, code)
	}

	var p Policy
	body := `{"priority": 10, "scope": {"include": [{"clusters": ["east"]}]}, "preset": "balanced", "settings": {"analysisWindow": "14d"},
		"guardrails": {"maxCPU": "2"}, "mode": "recommend"}`
	put("/policies/east", body, http.StatusCreated, &p, admin)
	put("/policies/east", body, http.StatusOK, &p, admin)
	var one Policy
	c.get("/policies/east", &one, viewer...)
	assert.Equal(t, p, one)
	var list PolicyList
	c.get("/policies", &list, viewer...)
	assert.Equal(t, 2, *list.Items[0].Matching)
	list.Items[0].Matching = nil
	assert.Equal(t, []Policy{p}, list.Items)
	c.get("/policies", &list, limited...)
	assert.Empty(t, list.Items)
	var presets PolicyPresetList
	c.get("/policy-presets", &presets, viewer...)
	assert.NotEmpty(t, presets.Items)

	refused(http.MethodPut, "/policies/other", body, http.StatusForbidden, auth.CodeForbidden, operator...)
	taken := c.problemOf(c.sendBody(http.MethodPut, "/policies/other", body, admin...), "/policies/other", http.StatusConflict, auth.CodePriorityTaken)
	assert.Equal(t, "east", taken.Policy)
	west := `{"priority": 10, "scope": {"include": [{"clusters": ["west"]}]}}`
	taken = c.problemOf(c.sendBody(http.MethodPut, "/policies/other", west, limited...), "/policies/other", http.StatusConflict, auth.CodePriorityTaken)
	assert.Empty(t, taken.Policy, "the key can't see it")
	refused(http.MethodPut, "/policies/east", west, http.StatusForbidden, auth.CodeForbidden, limited...)
	refused(http.MethodPut, "/policies/east", west, http.StatusPreconditionRequired, auth.CodeRevisionRequired, admin...)
	refused(http.MethodPut, "/policies/east", body, http.StatusPreconditionFailed, auth.CodeRevisionMismatch, append(slices.Clone(admin), "If-None-Match", "*")...)
	refused(http.MethodPut, "/policies/east", body, http.StatusBadRequest, auth.CodeInvalidParameter, append(slices.Clone(admin), "If-None-Match", `"1"`)...)
	refused(http.MethodPut, "/policies/other", body, http.StatusBadRequest, auth.CodeInvalidParameter, limited...)
	refused(http.MethodPut, "/policies/other", `{"priority": 1, "a": 1}`, http.StatusBadRequest, auth.CodeInvalidParameter, admin...)
	refused(http.MethodPut, "/policies/east", body, http.StatusPreconditionFailed, auth.CodeRevisionMismatch, append(slices.Clone(admin), "If-Match", `"0"`)...)
	refused(http.MethodDelete, "/policies/east", "", http.StatusPreconditionFailed, auth.CodeRevisionMismatch, append(slices.Clone(admin), "If-Match", "x")...)
	refused(http.MethodGet, "/policies/none", "", http.StatusNotFound, auth.CodeNotFound, admin...)

	// A Tailoring in the workload's own cluster.
	var e EffectiveSettings
	c.get(eastPath+"web/effective-settings", &e, viewer...)
	require.NotNil(t, e.Tailoring)
	require.Len(t, e.Policies, 1)
	window := settingOf(t, e.Settings, "analysisWindow")
	assert.Equal(t, "72h", window.Value.Value)
	assert.Equal(t, policies.Source{Type: policies.FromTailoring, Namespace: "apps", Name: "web", Cluster: "east"}, window.Source)
	assert.Equal(t, "14d", window.Overrode[0].Value)
	assert.Equal(t, policies.FromFitProfile, settingOf(t, e.Settings, "strategy").Source.Type)
	assert.Equal(t, "2", settingOf(t, e.Guardrails, "maxCPU").Value.Value)
	assert.Equal(t, []string{policies.BlockRecommendOnly, policies.BlockNoFile, policies.BlockWritesDisabled}, codesOf(e))

	// One elsewhere that names the cluster.
	c.get(eastPath+"api/effective-settings", &e, viewer...)
	assert.Equal(t, home, e.Tailoring.Cluster)
	assert.Contains(t, codesOf(e), policies.BlockOptedOut)

	// None at all.
	created := bareDeployment("created", nil)
	created.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "job", UID: "1", Controller: new(true)}}
	east.Send(t, bareDeployment("job", nil), created)
	c.get("/policies", &list, viewer...)
	assert.Equal(t, 2, *list.Items[0].Matching, "api, which still has a Tailoring, and job, but not what job has created")
	east.Set(t, "closed_at = now()")
	job := eastPath + "job/override"
	var o Override
	settings := `{"reason": "slow", "settings": {"analysisWindow": "2d", "strategy": "percentile"}, "writeBack": {"repository": "a", "path": "b", "type": "raw"}}`
	put(job, settings, http.StatusCreated, &o, operator)
	put(job, settings, http.StatusOK, &o, operator)
	c.get(job, &o, viewer...)
	assert.Equal(t, "slow", *o.Reason)
	c.get(eastPath+"job/effective-settings", &e, viewer...)
	assert.Nil(t, e.Tailoring)
	assert.Equal(t, policies.FromOverride, settingOf(t, e.Settings, "analysisWindow").Source.Type)
	assert.Equal(t, "a", e.Writes.WriteBack.Repository)
	assert.Equal(t, []string{policies.BlockRecommendOnly, policies.BlockWritesDisabled, policies.BlockClusterUnavailable}, codesOf(e))

	// The server's own cluster still has a controller.
	c.get(webPath+"/effective-settings", &e, viewer...)
	assert.Equal(t, []string{policies.BlockNoFile, policies.BlockControllerRunning}, codesOf(e))
	assert.Empty(t, e.Policies)

	refused(http.MethodPut, webPath+"/override", settings, http.StatusBadRequest, auth.CodeInvalidParameter, operator...)
	refused(http.MethodPut, eastPath+"none/override", `{}`, http.StatusNotFound, auth.CodeNotFound, operator...)
	refused(http.MethodPut, job, `{}`, http.StatusForbidden, auth.CodeForbidden, viewer...)
	refused(http.MethodPut, job, `{}`, http.StatusForbidden, auth.CodeForbidden, limited...)
	refused(http.MethodGet, job, "", http.StatusForbidden, auth.CodeForbidden, limited...)
	refused(http.MethodGet, eastPath+"job/effective-settings", "", http.StatusForbidden, auth.CodeForbidden, limited...)
	refused(http.MethodGet, webPath+"/override", "", http.StatusNotFound, auth.CodeNotFound, viewer...)
	put(webPath+"/override", `{"paused": true}`, http.StatusCreated, &o, operator)

	// Previews save nothing.
	post := func(path, body string, out any, key []string) {
		t.Helper()
		c.answer(http.MethodPost, path, c.sendBody(http.MethodPost, path, body, key...), http.StatusOK, out)
	}
	var change OverridePreview
	post(job+":preview", `{}`, &change, operator)
	assert.Equal(t, []string{"analysisWindow"}, namesOf(change.Changes))
	assert.Equal(t, "14d", change.Changes[0].After.Value)
	post(job+":preview", `{"override": `+settings+`}`, &change, operator)
	assert.Empty(t, change.Changes)
	refused(http.MethodPost, job+":preview", `{}`, http.StatusForbidden, auth.CodeForbidden, viewer...)
	refused(http.MethodPost, job+":preview", `{"override": {"settings": {"analysisWindow": "x"}}}`, http.StatusBadRequest, auth.CodeInvalidParameter, operator...)

	var preview PolicyPreview
	post("/policies:preview", `{"name": "east", "policy": `+body+`}`, &preview, admin)
	assert.Empty(t, preview.Items)
	assert.Equal(t, 2, preview.Matching)
	post("/policies:preview", `{"name": "east"}`, &preview, admin)
	require.Len(t, preview.Items, 2)
	assert.Equal(t, 2, preview.Changed)
	assert.Zero(t, preview.Matching)
	assert.Equal(t, "job", preview.Items[1].Workload.Name)
	assert.Contains(t, namesOf(preview.Items[1].Changes), "guardrails.maxCPU")
	assert.NotContains(t, namesOf(preview.Items[1].Changes), "analysisWindow", "the override decides about it")
	refused(http.MethodPost, "/policies:preview", `{"name": "east"}`, http.StatusForbidden, auth.CodeForbidden, operator...)
	refused(http.MethodPost, "/policies:preview", `{"name": "east"}`, http.StatusNotFound, auth.CodeNotFound, limited...)
	refused(http.MethodPost, "/policies:preview", `{"name": "none"}`, http.StatusNotFound, auth.CodeNotFound, admin...)
	refused(http.MethodPost, "/policies:preview", `{"name": "other", "policy": `+body+`}`, http.StatusConflict, auth.CodePriorityTaken, admin...)

	var overrides OverrideList
	c.get("/overrides?pageSize=1", &overrides, viewer...)
	require.Len(t, overrides.Items, 1)
	assert.Equal(t, "east", overrides.Items[0].Workload.Cluster)
	c.get("/overrides?pageSize=1&pageToken="+*overrides.NextPageToken, &overrides, viewer...)
	require.Len(t, overrides.Items, 1)
	assert.Equal(t, home, overrides.Items[0].Workload.Cluster)
	assert.Nil(t, overrides.NextPageToken)
	c.get("/overrides", &overrides, limited...)
	assert.Empty(t, overrides.Items)

	// Also when the workload is gone.
	east.Send(t)
	assert.Equal(t, http.StatusNoContent, c.send(http.MethodDelete, job, append(slices.Clone(operator), "If-Match", `"1"`)...).Code)
	refused(http.MethodDelete, job, "", http.StatusNotFound, auth.CodeNotFound, operator...)
	assert.Equal(t, http.StatusNoContent, c.send(http.MethodDelete, "/policies/east", admin...).Code)

	for path, item := range c.spec.Paths.Map() {
		if op := item.Get; op != nil && op.Tags[0] == "policies" {
			assert.True(t, c.answered[op.OperationID], "%s was never asked for", path)
		}
	}
}

func TestPolicies_WithoutDatabase(t *testing.T) {
	c := newTester(t, Options{}, full(), prometheus(t))
	for _, path := range []string{"/policies", "/policies/a", "/overrides", webPath + "/override"} {
		c.problem(path, http.StatusNotImplemented, auth.CodeDatabaseRequired)
	}
	var e EffectiveSettings
	c.get(webPath+"/effective-settings", &e)
	assert.NotNil(t, e.Tailoring)
	c.problem(eastPath+"web/effective-settings", http.StatusNotFound, auth.CodeNotFound)
}

// The phase is worked out in Go and in SQL.
func TestChanges_PhasesInTheDatabase(t *testing.T) {
	db := databasetest.New(t)
	all := analyzed("", "apps", "web", "250m")
	phases := []autoscalingv1alpha1.VerificationPhase{
		"", autoscalingv1alpha1.VerificationAwaitingRollout, autoscalingv1alpha1.VerificationObserving, autoscalingv1alpha1.VerificationVerified,
		autoscalingv1alpha1.VerificationRegressed, autoscalingv1alpha1.VerificationInconclusive,
	}
	for i, phase := range phases {
		record := change(i+1, "merged", i+1)
		record.Verification, record.RolledOutAt = nil, nil
		if phase != "" {
			record.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: phase, CheckedAt: record.MergedAt}
		}
		if i > 1 {
			record.RolledOutAt = new(metav1.NewTime(newest))
		}
		all.Status.Changes = append(all.Status.Changes, record)
	}
	all.Status.Changes = append(all.Status.Changes, change(8, "open", 8), change(9, "closed", 9))
	record(t, db, all)

	saved := newTester(t, Options{Database: db})
	live := newTester(t, Options{}, all)
	for phase, count := range map[history.Phase]int{
		history.Opened: 1, history.Merged: 2, history.RolledOut: 1, history.Verified: 1, history.Regressed: 1, history.Inconclusive: 1,
		history.Closed: 1, history.Proposed: 0,
	} {
		var a, b ChangeList
		saved.get(fmt.Sprintf("/changes?phase=%s", phase), &a)
		live.get(fmt.Sprintf("/changes?phase=%s", phase), &b)
		assert.Len(t, a.Items, count, phase)
		assert.Equal(t, b.Items, a.Items, phase)
	}
	var every ChangeList
	saved.get("/changes?phase=all&phase=opened", &every)
	assert.Len(t, every.Items, 8)
	var one ChangeDetail
	saved.get("/changes/"+history.ChangesOf(all, home)[3].ID, &one)
	assert.Equal(t, PhaseVerified, one.Phase)
}

// The API tells a change of only the trigger from an old one without values, with a
// database and without.
func TestChanges_Trigger(t *testing.T) {
	db := databasetest.New(t)
	all := analyzed("", "apps", "web", "250m")
	trigger := &autoscalingv1alpha1.ChangeTrigger{
		ScaledObject: "web", Action: autoscalingv1alpha1.ChangeTriggerAdded, URL: "http://agent/v1/apps/web",
		Result: autoscalingv1alpha1.ChangeTriggerRead, AppliedAt: &metav1.Time{Time: newest},
	}
	only, both, old := change(3, "merged", 3), change(2, "merged", 2), change(1, "merged", 1)
	only.Before, only.Written, only.Baseline, only.Verification = nil, nil, nil, nil
	only.Trigger, only.RolledOutAt = trigger, trigger.AppliedAt
	both.Trigger = trigger
	both.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationVerified, CheckedAt: both.MergedAt}
	old.Before, old.Written, old.Baseline = nil, nil, nil
	old.Verification = &autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationInconclusive, CheckedAt: old.MergedAt}
	all.Status.Changes = append(all.Status.Changes, only, both, old)
	record(t, db, all)

	for name, c := range map[string]*tester{
		"database": newTester(t, Options{Database: db}), "live": newTester(t, Options{}, all),
	} {
		t.Run(name, func(t *testing.T) {
			ids := history.ChangesOf(all, home)
			var got [3]ChangeDetail
			for i := range got {
				c.get("/changes/"+ids[i].ID, &got[i])
			}
			assert.Equal(t, PhaseRolledOut, got[0].Phase)
			assert.Nil(t, got[0].Verification)
			assert.Empty(t, got[0].Written)
			require.NotNil(t, got[0].Trigger)
			assert.Equal(t, ChangeTriggerAdded, got[0].Trigger.Action)
			require.NotNil(t, got[0].Trigger.Result)
			assert.Equal(t, ChangeTriggerRead, *got[0].Trigger.Result)

			assert.Equal(t, PhaseVerified, got[1].Phase)
			assert.NotEmpty(t, got[1].Written)
			assert.NotNil(t, got[1].Trigger)

			assert.Equal(t, PhaseInconclusive, got[2].Phase)
			assert.Empty(t, got[2].Written)
			assert.Nil(t, got[2].Trigger)
		})
	}
}

const policyPath, overridePath = "/policies/a", eastPath + "web/override"

// policyRequests are all requests that need the policies or the changes.
var policyRequests = []struct{ method, path, body string }{
	{http.MethodGet, "/policies", ""},
	{http.MethodGet, policyPath, ""},
	{http.MethodPut, policyPath, `{"priority": 2}`},
	{http.MethodDelete, policyPath, ""},
	{http.MethodPost, "/policies:preview", `{"name": "a", "policy": {"priority": 1}}`},
	{http.MethodGet, "/overrides", ""},
	{http.MethodGet, overridePath, ""},
	{http.MethodPut, overridePath, `{"paused": true}`},
	{http.MethodDelete, overridePath, ""},
	{http.MethodPost, overridePath + ":preview", `{"override": {"paused": true}}`},
	{http.MethodGet, eastPath + "web/effective-settings", ""},
	{http.MethodGet, "/changes", ""},
	{http.MethodGet, "/changes/chg_0123456789abcdef", ""},
}

// TestEffectiveSettings_NobodyApproves has a policy that requires an approval, from when people could
// sign in to the server.
func TestEffectiveSettings_NobodyApproves(t *testing.T) {
	db := databasetest.New(t)
	fleettest.NewCluster(t, db, "east", tailoring("", "apps", "web"), bareDeployment("web", nil))
	c := newPolicyTester(t, db, prometheus(t))
	path := webOf("east") + "/effective-settings"
	admin := newKey(t, db, access.Admin)
	var e EffectiveSettings
	c.get(path, &e, admin...)
	assert.NotContains(t, codesOf(e), policies.BlockSignInRequired)
	_, _, err := policies.NewStore(db).Put(t.Context(), access.Everything(), "ask", policies.Condition{},
		policies.Content{Priority: 1, Enabled: true, Guardrails: policies.Guardrails{Approval: &policies.ApprovalRule{Required: true}}})
	require.NoError(t, err)
	c.get(path, &e, admin...)
	assert.Contains(t, codesOf(e), policies.BlockSignInRequired)
}

// TestEffectiveSettings_InGitInstead has an automatic policy and an agent that can't change pods.
func TestEffectiveSettings_InGitInstead(t *testing.T) {
	db := databasetest.New(t)
	tl := tailoring("", "apps", "web")
	tl.Spec.WriteBack = autoscalingv1alpha1.WriteBackConfig{Repository: "acme/web", Path: "web.yaml", Type: autoscalingv1alpha1.WriteBackTypeRaw}
	east := fleettest.NewCluster(t, db, "east", tl, bareDeployment("web", nil))
	_, _, err := policies.NewStore(db).Put(t.Context(), access.Everything(), "auto", policies.Condition{}, policies.Content{
		Priority: 1, Enabled: true, Settings: policies.Settings{ApplyWith: new(policies.ApplyWithAgent), ApplyAutomatically: new(true)},
	})
	require.NoError(t, err)
	c := newPolicyTester(t, db, prometheus(t))
	east.Set(t, "capabilities = array_append(capabilities, 'apply/v1'), kubernetes_version = 'v1.37.0'")
	admin := newKey(t, db, access.Admin)
	var e EffectiveSettings
	c.get(webOf("east")+"/effective-settings", &e, admin...)
	assert.Equal(t, ApplyWith(policies.ApplyWithAgent), e.Writes.ApplyWith)
	assert.Equal(t, new(true), e.Writes.Automatic)

	east.Set(t, "capabilities = array_remove(capabilities, 'apply/v1')")
	e = EffectiveSettings{}
	c.get(webOf("east")+"/effective-settings", &e, admin...)
	assert.Equal(t, ApplyWith(policies.ApplyWithPullRequest), e.Writes.ApplyWith)
	assert.Nil(t, e.Writes.Automatic)
}

// TestPolicies_DatabaseAway checks that nothing is answered or saved with an old or an
// empty set of policies while the database is away.
func TestPolicies_DatabaseAway(t *testing.T) {
	url := databasetest.URL(t)
	proxy := databasetest.NewProxy(t, url)
	db := databasetest.Connect(t, proxy.URL)
	fleettest.NewCluster(t, db, "east", bareDeployment("web", nil))
	c := newPolicyTester(t, db, tailoring("", "apps", "web"), prometheus(t))
	admin := newKey(t, db, access.Admin)
	for path, content := range map[string]string{policyPath: `{"priority": 1, "settings": {"analysisWindow": "14d"}}`, overridePath: `{"settings": {"analysisWindow": "3d"}}`} {
		require.Equal(t, http.StatusCreated, c.sendBody(http.MethodPut, path, content, admin...).Code)
	}
	withKeys := c.Handler
	kube := fakeClient(tailoring("", "apps", "web"), prometheus(t))
	// The middleware needs the database for the keys, so for what everybody can read only
	// the handler is asked.
	open := New(Options{
		Service: service.New(service.Options{Store: store.Kubernetes{Client: kube}}), Cluster: home, Database: db, Agents: clusters.NewStore(db),
		Fleet: fleet.New(fleet.Options{
			DB: db, Clusters: clusters.NewStore(db), Agents: fleettest.NewAgents(), Kubernetes: kube, Own: store.Kubernetes{Client: kube},
			Cluster: home, Log: logr.Discard(),
		}),
	})
	proxy.Cut()
	for _, r := range policyRequests {
		t.Run(r.method+" "+r.path, func(t *testing.T) {
			c.Handler = withKeys
			if r.method == http.MethodGet {
				c.Handler = open
			}
			rec := c.sendBody(r.method, r.path, r.body, admin...)
			c.problemOf(rec, r.path, http.StatusServiceUnavailable, auth.CodeDatabaseUnavailable)
		})
	}
	proxy.Restore()
	c.Handler = withKeys
	require.Eventually(t, func() bool { return c.send(http.MethodGet, policyPath, admin...).Code == http.StatusOK }, 10*time.Second, 10*time.Millisecond)
	var p Policy
	c.get(policyPath, &p, admin...)
	assert.Equal(t, int32(1), p.Priority)
	var o Override
	c.get(overridePath, &o, admin...)
	assert.False(t, o.Paused)
}

// TestPolicies_PartlyUnreadable has one table that can't be read. Every answer that
// needs it is an error, not one with a part of the truth.
func TestPolicies_PartlyUnreadable(t *testing.T) {
	db := databasetest.New(t)
	fleettest.NewCluster(t, db, "east", bareDeployment("web", nil))
	c := newPolicyTester(t, db, tailoring("", "apps", "web"), prometheus(t))
	admin := newKey(t, db, access.Admin)
	for path, content := range map[string]string{policyPath: `{"priority": 1}`, overridePath: `{"settings": {"analysisWindow": "3d"}}`} {
		require.Equal(t, http.StatusCreated, c.sendBody(http.MethodPut, path, content, admin...).Code)
	}
	for table, working := range map[string][]string{
		"policies": {"GET /overrides", "GET " + overridePath, "PUT " + overridePath, "DELETE " + overridePath, "GET /changes", "GET /changes/chg_0123456789abcdef"},
		"workload_overrides": {"GET /policies", "GET " + policyPath, "PUT " + policyPath, "DELETE " + policyPath,
			"GET /changes", "GET /changes/chg_0123456789abcdef"},
		"cluster_objects": {"GET " + policyPath, "PUT " + policyPath, "DELETE " + policyPath, "GET " + overridePath, "PUT " + overridePath,
			"DELETE " + overridePath, "GET /overrides", "GET /changes", "GET /changes/chg_0123456789abcdef"},
	} {
		_, err := db.Exec(t.Context(), "ALTER TABLE "+table+" RENAME TO away")
		require.NoError(t, err)
		for _, r := range policyRequests {
			if name := r.method + " " + r.path; !slices.Contains(working, name) {
				rec := c.sendBody(r.method, r.path, r.body, admin...)
				assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s without %s: %s", name, table, rec.Body)
			}
		}
		_, err = db.Exec(t.Context(), "ALTER TABLE away RENAME TO "+table)
		require.NoError(t, err)
	}
	var p Policy
	c.get(policyPath, &p, admin...)
	assert.Equal(t, int64(1), p.Revision)
}
