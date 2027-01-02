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

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin/signintest"
	"github.com/sartorproj/sartor/internal/store"
)

const draining, drainsPath = "/api/v2/clusters/east/draining", "/api/v2/clusters/east/drains"

func drainSettings(mode string) string {
	return fmt.Sprintf(`{"mode": %q, "maxNodesPerDay": 3, "readyTimeoutSeconds": 300, "removalTimeoutSeconds": 1800, "allowSelfApproval": false}`, mode)
}

// drainRig is a whole server with an agent that empties nodes.
type drainRig struct {
	*asking
	agent *fleettest.Drainer
	fleet *fleet.Fleet
}

func newDrainRig(t *testing.T, writes bool) *drainRig {
	t.Helper()
	r, agents := &drainRig{}, fleettest.NewAgents()
	r.asking = newAskingWith(t, func(o *handlerOptions) {
		o.agents = clusters.NewStore(o.database)
		kube := fake.NewClientBuilder().WithScheme(scheme).Build()
		o.fleet = fleet.New(fleet.Options{
			WriteToGit: writes, DB: o.database, Clusters: o.agents, Agents: agents, Kubernetes: kube, Own: store.Kubernetes{Client: kube},
			People: o.signIn, Namespace: "sartor", Cluster: "home", Log: logr.Discard(),
		})
		r.fleet = o.fleet
	})
	east := fleettest.NewCluster(t, r.db, "east")
	east.Set(t, "capabilities = array_append(capabilities, 'drain/v1')")
	agents.Connect("east", "")
	r.agent = agents.Drain("east")
	r.agent.Plan(consolidation.DrainPlan{
		Node: "node-a", NodeUID: "uid-a", CollectedAt: time.Now().UTC(), Stay: []consolidation.DrainPod{}, Blockers: []consolidation.DrainBlocker{},
		Evict: []consolidation.DrainPod{{Namespace: "shop", Name: "example-1", UID: "uid-1", FitsOn: "node-b"}},
	})
	r.agent.Plan(consolidation.DrainPlan{
		Node: "node-b", NodeUID: "uid-b", CollectedAt: time.Now().UTC(), Stay: []consolidation.DrainPod{}, Evict: []consolidation.DrainPod{},
		Blockers: []consolidation.DrainBlocker{{Code: consolidation.CodePodWithoutController, Object: consolidation.Object{Kind: "Pod", Namespace: "shop", Name: "bare"}, Message: "Nothing would start it again."}},
	})
	return r
}

func (r *drainRig) eventually(what string, check func() bool) {
	r.Helper()
	require.Eventually(r, check, 40*time.Second, 50*time.Millisecond, what)
}

func (r *drainRig) start() {
	ctx, stop := context.WithCancel(context.WithoutCancel(r.Context()))
	var running sync.WaitGroup
	running.Go(func() { r.fleet.Run(ctx) })
	r.Cleanup(func() { stop(); running.Wait() })
}

// everywhere returns the browser of somebody with a role for whole clusters.
func (r *drainRig) everywhere(name, role string) *signintest.Browser {
	r.Helper()
	r.rule(r.alice, name, fmt.Sprintf(`{"role": %q, "subject": {"type": "group", "provider": "main", "id": %q}}`, role, name))
	return r.as(map[string]any{"sub": name, "name": name, "groups": []string{name}})
}

func (r *drainRig) read(b *signintest.Browser) (d apiv2.ClusterDraining) {
	r.Helper()
	rec := b.Send(http.MethodGet, draining, "")
	require.Equal(r, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(r, json.Unmarshal(rec.Body.Bytes(), &d))
	return d
}

// TestDraining has everything that people do from the settings to the stop, and those who may not.
func TestDraining(t *testing.T) {
	r := newDrainRig(t, true)
	approver, operator, viewer := r.everywhere("approvers", "approver"), r.everywhere("operators", "operator"), r.everywhere("viewers", "viewer")
	inShop := r.approver // This one has the role for one namespace.

	d := r.read(viewer)
	assert.Equal(t, apiv2.DrainMode("off"), d.Settings.Mode, "it is off until somebody turns it on")
	assert.Nil(t, d.SettingsAt)
	assert.True(t, d.CanDrain)
	assert.True(t, d.Connected)
	assert.Nil(t, d.Current)
	assert.Equal(t, auth.CodeForbidden, codeOf(inShop.Send(http.MethodGet, draining, "")), "it tells about all namespaces")
	assert.Equal(t, auth.CodeDrainingOff, codeOf(operator.Send(http.MethodPost, drainsPath, `{"node": "node-a"}`)))
	for _, b := range []*signintest.Browser{approver, operator, viewer, inShop} {
		assert.Equal(t, auth.CodeForbidden, codeOf(b.Send(http.MethodPut, draining, drainSettings("on"))), "only admins turn it on")
	}
	rec := r.alice.Send(http.MethodPut, draining, `{"mode": "on", "maxNodesPerDay": 999, "readyTimeoutSeconds": 300, "removalTimeoutSeconds": 1800, "allowSelfApproval": false}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "maxNodesPerDay")

	rec = r.alice.Send(http.MethodPut, draining, drainSettings("on"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, r.events(audit.Query{Action: string(audit.DrainSettings)}), 1)
	for body, code := range map[string]string{`{"node": ""}`: auth.CodeInvalidParameter, `{"node": "a\u0000b"}`: auth.CodeInvalidParameter} {
		assert.Equal(t, code, codeOf(operator.Send(http.MethodPost, drainsPath, body)), body)
	}
	assert.Equal(t, auth.CodeForbidden, codeOf(viewer.Send(http.MethodPost, drainsPath, `{"node": "node-a"}`)))
	rec = operator.Send(http.MethodPost, drainsPath, `{"node": "node-a"}`)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	r.start()
	r.eventually("there is no plan", func() bool { return r.read(viewer).Current != nil })

	d = r.read(approver)
	assert.Equal(t, "node-a", d.Current.Node)
	assert.Equal(t, "operators", d.Current.RequestedBy.Name)
	assert.Equal(t, "node-b", d.Current.Plan.Evict[0].FitsOn)
	a := d.Current.Approval
	require.NotNil(t, a)
	assert.Equal(t, apiv2.ApprovalPending, a.State)
	assert.True(t, a.MayDecide.Approve)
	assert.Equal(t, auth.CodeForbidden, *r.read(viewer).Current.Approval.MayDecide.Code)
	one := drainsPath + "/" + d.Current.ID
	approve := fmt.Sprintf(`{"digest": %q}`, a.Digest)
	for name, b := range map[string]*signintest.Browser{"viewer": viewer, "operator": operator, "one namespace": inShop} {
		assert.Equal(t, auth.CodeForbidden, codeOf(b.Send(http.MethodPost, one+"/approve", approve)), name)
	}
	key := bearer(r.key(apikey.Key{Role: access.Admin}))
	assert.Equal(t, auth.CodeSessionRequired, codeOf(do(r, http.MethodPost, one+"/approve", key, approve)), "a key isn't a person")
	assert.Equal(t, auth.CodeChangeDiffers, codeOf(approver.Send(http.MethodPost, one+"/approve", `{"digest": "another"}`)))
	assert.Equal(t, http.StatusNotFound, approver.Send(http.MethodPost, drainsPath+"/drn_none/approve", approve).Code)
	assert.Equal(t, http.StatusBadRequest, approver.Send(http.MethodPost, one+"/reject", fmt.Sprintf(`{"digest": %q, "comment": " "}`, a.Digest)).Code)
	assert.Empty(t, r.agent.Started())

	rec = approver.Send(http.MethodPost, one+"/approve", approve)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	r.eventually("the agent wasn't asked", func() bool { return len(r.agent.Started()) == 1 })
	assert.Equal(t, auth.CodeDrainBusy, codeOf(operator.Send(http.MethodPost, drainsPath, `{"node": "node-b"}`)))

	for name, b := range map[string]*signintest.Browser{"viewer": viewer, "one namespace": inShop} {
		assert.Equal(t, auth.CodeForbidden, codeOf(b.Send(http.MethodPost, one+"/stop", `{}`)), name)
	}
	rec = operator.Send(http.MethodPost, one+"/stop", `{"message": "not now"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	r.eventually("the agent wasn't told to stop", func() bool { return len(r.agent.Stopped()) > 0 })
	d = r.read(viewer)
	require.NotNil(t, d.Current)
	assert.Equal(t, "operators", d.Current.Stop.By.Name)
	assert.Equal(t, "not now", *d.Current.Stop.Message)
	require.Len(t, r.events(audit.Query{Action: string(audit.ApprovalApprove)}), 1)
	require.Len(t, r.events(audit.Query{Action: string(audit.DrainStop)}), 1)
}

// TestDraining_Recommends is a server that doesn't change anything.
func TestDraining_Recommends(t *testing.T) {
	r := newDrainRig(t, false)
	rec := r.alice.Send(http.MethodPut, draining, drainSettings("on"))
	assert.Equal(t, auth.CodeChangesDisabled, codeOf(rec), rec.Body.String())
	require.Equal(t, http.StatusOK, r.alice.Send(http.MethodPut, draining, drainSettings("dryRun")).Code)
	r.start()
	r.eventually("there is no plan", func() bool { return r.read(r.alice).Current != nil })
	d := r.read(r.alice)
	assert.False(t, d.CanStart)
	assert.True(t, d.Current.DryRun)
	assert.Nil(t, d.Current.Approval)
	assert.Equal(t, auth.CodeChangesDisabled, codeOf(r.alice.Send(http.MethodPost, drainsPath+"/"+d.Current.ID+"/approve", `{"digest": "x"}`)))
	assert.Equal(t, auth.CodeApprovalEnded, codeOf(r.alice.Send(http.MethodPost, drainsPath+"/"+d.Current.ID+"/reject", `{"digest": "x", "comment": "no"}`)))
	assert.Empty(t, r.agent.Started())
}

// TestBlockerFix_Refused has what doesn't get a pull request.
func TestBlockerFix_Refused(t *testing.T) {
	r := newDrainRig(t, true)
	operator, viewer := r.everywhere("operators", "operator"), r.everywhere("viewers", "viewer")
	const fixes = "/api/v2/clusters/east/blocker-fixes"
	body := func(namespace, path string) string {
		return fmt.Sprintf(`{"code": "doNotDisrupt", "object": {"group": "apps", "kind": "Deployment", "namespace": %q, "name": "example"}%s}`, namespace, path)
	}
	assert.Equal(t, auth.CodeForbidden, codeOf(viewer.Send(http.MethodPost, fixes, body("shop", ""))))
	assert.Equal(t, auth.CodeForbidden, codeOf(r.member("bankers", "operator", "bank").Send(http.MethodPost, fixes, body("shop", ""))))
	for _, path := range []string{"../a.yaml", "/a.yaml", "a/../b.yaml", "a.txt", "a.yaml?x", ".yaml/"} {
		rec := operator.Send(http.MethodPost, fixes, body("shop", fmt.Sprintf(`, "path": %q`, path)))
		assert.Equal(t, auth.CodeInvalidParameter, codeOf(rec), path)
	}
	rec := operator.Send(http.MethodPost, fixes, body("shop", ""))
	assert.Equal(t, auth.CodeFixNotPossible, codeOf(rec), rec.Body.String())
}

// TestDraining_NoEvent has a database that can't store events. Nothing of a drain changes then.
func TestDraining_NoEvent(t *testing.T) {
	r := newDrainRig(t, true)
	approver := r.everywhere("approvers", "approver")
	require.Equal(t, http.StatusOK, r.alice.Send(http.MethodPut, draining, drainSettings("on")).Code)
	r.start()
	r.eventually("there is no plan", func() bool { return r.read(r.alice).Current != nil })
	_, err := r.db.Exec(t.Context(), `CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'refused'; END $$;
		CREATE TRIGGER refuse BEFORE INSERT ON audit_events FOR EACH STATEMENT EXECUTE FUNCTION refuse()`)
	require.NoError(t, err)
	_, err = r.db.Exec(t.Context(), `UPDATE drain_settings SET answer = '{"nodes": 1, "blocked": [{"node": "node-b", "blockers": [{"code": "doNotDisrupt",
		"object": {"group": "apps", "kind": "Deployment", "namespace": "shop", "name": "example"}, "message": "It has the annotation.",
		"workload": {"group": "apps", "kind": "Deployment", "namespace": "shop", "name": "example"},
		"fix": {"text": "Remove it.", "git": {"annotation": "karpenter.sh/do-not-disrupt"}}}]}]}', plan_at = now() + interval '1 hour'`)
	require.NoError(t, err)
	before := r.read(approver)
	one, digest := drainsPath+"/"+before.Current.ID, before.Current.Approval.Digest
	for _, step := range []struct{ method, path, body string }{
		{http.MethodPut, draining, drainSettings("off")},
		{http.MethodPost, drainsPath, `{"node": "node-b"}`},
		{http.MethodPost, one + "/approve", fmt.Sprintf(`{"digest": %q}`, digest)},
		{http.MethodPost, one + "/reject", fmt.Sprintf(`{"digest": %q, "comment": "no"}`, digest)},
		{http.MethodPost, one + "/stop", `{}`},
		{http.MethodPost, "/api/v2/clusters/east/blocker-fixes", `{"code": "doNotDisrupt", "object": {"group": "apps", "kind": "Deployment", "namespace": "shop", "name": "example"}}`},
	} {
		rec := r.alice.Send(step.method, step.path, step.body)
		assert.Equal(t, http.StatusInternalServerError, rec.Code, "%s: %s", step.path, rec.Body)
		after := r.read(approver)
		assert.Equal(t, before.Settings, after.Settings, step.path)
		require.NotNil(t, after.Current, step.path)
		assert.Equal(t, before.Current.ID, after.Current.ID, step.path)
		assert.Equal(t, apiv2.ApprovalPending, after.Current.Approval.State, step.path)
		assert.Nil(t, after.Search.Wanted, step.path)
	}
	assert.Empty(t, r.agent.Started())
}

// TestBlockerFix has the pull request that an operator gets for a blocker, and a Git that is away.
func TestBlockerFix(t *testing.T) {
	a := newApplying(t)
	_, err := a.db.Exec(t.Context(), `INSERT INTO drain_settings (cluster_id, mode, max_per_day, ready_timeout, removal_timeout, allow_self, set_by, answer)
		SELECT id, 'dryRun', 1, '5m', '30m', false, '{}', '{"nodes": 1, "blocked": [{"node": "node-b", "blockers": [{"code": "notSafeToEvict",
		"object": {"group": "apps", "kind": "Deployment", "namespace": "shop", "name": "web"}, "message": "It has local storage.",
		"workload": {"group": "apps", "kind": "Deployment", "namespace": "shop", "name": "web"},
		"fix": {"text": "Allow it.", "git": {"annotation": "example.com/safe", "value": "true"}}}]}]}' FROM clusters WHERE name = 'east'`)
	require.NoError(t, err)
	send := func() *httptest.ResponseRecorder {
		return a.alice.Send(http.MethodPost, "/api/v2/clusters/east/blocker-fixes", `{"code": "notSafeToEvict", "object": {"group": "apps", "kind": "Deployment", "namespace": "shop", "name": "web"}}`)
	}
	rec := send()
	assert.Equal(t, auth.CodeFixNotPossible, codeOf(rec), "it isn't analyzed yet: %s", rec.Body)
	a.gitAway.Store(true)
	a.start()
	a.eventually("it isn't analyzed", func() bool { rec = send(); return codeOf(rec) != auth.CodeFixNotPossible })
	assert.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	a.gitAway.Store(false)
	for _, created := range []bool{true, false} {
		rec = send()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var pr apiv2.ProposeBlockerFix200JSONResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pr))
		assert.Equal(t, created, pr.Created, "a second time it is the same one")
	}
	require.Len(t, a.git.PullRequests(), 1)
	done := 0
	for _, e := range a.events(audit.Query{Action: string(audit.FixPropose)}) {
		if e.Result == audit.Succeeded {
			done++
		}
	}
	assert.Equal(t, 2, done)
}

// TestDraining_WhoDecides has a plan that somebody asked for, who can't approve it alone.
func TestDraining_WhoDecides(t *testing.T) {
	r := newDrainRig(t, true)
	approver := r.everywhere("approvers", "approver")
	key := bearer(r.key(apikey.Key{Role: access.Admin}))
	decide := func(b *signintest.Browser, how, body string) string {
		return codeOf(b.Send(http.MethodPost, drainsPath+"/"+r.read(approver).Current.ID+"/"+how, body))
	}
	asked := func(d apiv2.ClusterDraining, by string) bool {
		return d.Current != nil && d.Current.RequestedBy != nil && d.Current.RequestedBy.Name == by
	}
	require.Equal(t, http.StatusOK, r.alice.Send(http.MethodPut, draining, drainSettings("on")).Code)
	require.Equal(t, http.StatusAccepted, r.alice.Send(http.MethodPost, drainsPath, `{"node": "node-a"}`).Code)
	r.start()
	r.eventually("there is no plan", func() bool { return asked(r.read(r.alice), "Alice") })
	own := r.read(r.alice).Current
	assert.Equal(t, auth.CodeOwnRequest, *own.Approval.MayDecide.Code)
	assert.Contains(t, *own.Approval.MayDecide.Message, "somebody else has to approve it")
	approve := fmt.Sprintf(`{"digest": %q, "comment": "fine"}`, own.Approval.Digest)
	assert.Equal(t, auth.CodeOwnRequest, decide(r.alice, "approve", approve))

	rec := do(r, http.MethodGet, drainsPath+"/"+own.ID, key, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var seen apiv2.NodeDrain
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &seen))
	assert.Equal(t, auth.CodeSessionRequired, *seen.Approval.MayDecide.Code)
	assert.Equal(t, auth.CodeInvalidParameter, decide(approver, "reject", `{"digest": "", "comment": "no"}`))
	assert.Equal(t, auth.CodeInvalidParameter, decide(approver, "reject", fmt.Sprintf(`{"digest": %q, "comment": %q}`, own.Approval.Digest, strings.Repeat("x", 1001))))
	rec = approver.Send(http.MethodPost, drainsPath+"/"+own.ID+"/reject", fmt.Sprintf(`{"digest": %q, "comment": "not this week"}`, own.Approval.Digest))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	d := r.read(approver)
	require.NotEmpty(t, d.Last)
	assert.Equal(t, "not this week", *d.Last[0].Message)
	assert.Equal(t, auth.CodeDrainEnded, codeOf(r.alice.Send(http.MethodPost, drainsPath+"/"+own.ID+"/stop", `{}`)))

	// A key can be the one of whoever wants to approve it.
	require.Equal(t, http.StatusAccepted, do(r, http.MethodPost, drainsPath, key, `{"node": "node-a"}`).Code)
	r.eventually("there is no other plan", func() bool { c := r.read(approver).Current; return c != nil && c.ID != own.ID && c.RequestedBy != nil })
	current := r.read(approver).Current
	assert.Equal(t, auth.CodeRequesterUnknown, *current.Approval.MayDecide.Code)
	assert.Equal(t, auth.CodeRequesterUnknown, decide(approver, "approve", fmt.Sprintf(`{"digest": %q}`, current.Approval.Digest)))
	assert.Empty(t, r.agent.Started())

	require.Equal(t, http.StatusOK, r.alice.Send(http.MethodPut, "/api/v2/clusters/east/brake", `{"level": "stop"}`).Code)
	hold := r.read(approver).Hold
	require.NotNil(t, hold)
	assert.Equal(t, "brake", hold.Code)
}
