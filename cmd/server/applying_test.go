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
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/fleet"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/incluster"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin/signintest"
	"github.com/sartorproj/sartor/internal/store"
)

const withAgent = `{"priority": 9, "settings": {"applyWith": "agent"}}`

// applying is a whole server with an agent that applies changes in the namespace shop.
type applying struct {
	*asking
	agent *fleettest.Applier
	git   *fakegit.Provider
	start func()
}

func newApplying(t *testing.T) *applying {
	t.Helper()
	a := &applying{git: fakegit.New("main", map[string]string{"web.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
spec:
  template:
    spec:
      containers:
        - name: app
          resources:
            requests:
              cpu: 200m
              memory: 1Gi
`})}
	atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}}
	atelier.Spec.GitProvider.Type = autoscalingv1alpha1.GitProviderGitHub
	atelier.Spec.GitProvider.SecretRef.Name = "git"
	atelier.Spec.PRSettings = &autoscalingv1alpha1.PRSettingsConfig{BaseBranch: "main"}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "sartor", Name: "git"}}
	secret.Data = map[string][]byte{"token": []byte("t")}
	agents := fleettest.NewAgents()
	a.asking = newAskingWith(t, func(o *handlerOptions) {
		o.agents = clusters.NewStore(o.database)
		kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(atelier, secret).Build()
		o.fleet = fleet.New(fleet.Options{
			WriteToGit: true, DB: o.database, Clusters: o.agents, Agents: agents,
			Kubernetes: kube, Own: store.Kubernetes{Client: kube}, People: o.signIn,
			NewGitProvider: func(provider.Config) (provider.Provider, error) { return a.git, nil }, Namespace: "sartor",
			Cluster: "home", Log: logr.Discard(), Jitter: func(*autoscalingv1alpha1.Tailoring) float64 { return 0 },
		})
		a.start = sync.OnceFunc(func() {
			ctx, stop := context.WithCancel(context.WithoutCancel(t.Context()))
			var running sync.WaitGroup
			running.Go(func() { o.fleet.Run(ctx) })
			t.Cleanup(func() { stop(); running.Wait() })
		})
	})
	requests := corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("1Gi"),
	}
	objects := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}},
		&autoscalingv1alpha1.Tailoring{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web", Generation: 1},
			Spec: autoscalingv1alpha1.TailoringSpec{Target: autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"},
				WriteBack: autoscalingv1alpha1.WriteBackConfig{
					Repository: "https://github.com/acme/apps", Type: autoscalingv1alpha1.WriteBackTypeRaw, Path: "web.yaml",
				}},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web"},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "app", Resources: corev1.ResourceRequirements{Requests: requests},
			}}}}},
		},
	}
	east := fleettest.NewCluster(t, a.db, "east", objects...)
	metrics := &fleettest.Prometheus{Containers: []string{"app"}, CPU: 0.1, Memory: 300 << 20}
	agents.Connect("east", metrics.Start(t))
	a.agent = agents.Apply(t, east, "shop")
	return a
}

func (a *applying) eventually(what string, check func() bool) {
	a.Helper()
	require.Eventually(a, check, 40*time.Second, 50*time.Millisecond, what)
}

func (a *applying) happened(action audit.Action) bool {
	a.Helper()
	return len(a.events(audit.Query{Action: string(action)})) == 1
}

// asked returns the changes that wait for an approval.
func (a *applying) asked() []apiv2.Change {
	a.Helper()
	rec := a.approver.Send(http.MethodGet, "/api/v2/changes?approval=pending", "")
	require.Equal(a, http.StatusOK, rec.Code, rec.Body.String())
	var list apiv2.ChangeList
	require.NoError(a, json.Unmarshal(rec.Body.Bytes(), &list))
	return list.Items
}

// TestApplying has everything that people do from the policy to the undo, and those who may not.
func TestApplying(t *testing.T) {
	a := newApplying(t)
	rec := a.alice.Send(http.MethodPut, "/api/v2/policies/agent", withAgent)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	bank := a.member("bankers", "approver", "bank")
	a.allow("readers", "viewer", "shop", "bankers")
	viewer := a.member("viewers", "viewer", "shop")
	a.start()
	a.eventually("nobody was asked", func() bool { return len(a.asked()) == 1 })
	c := a.read(a.approver, a.asked()[0].ID)
	id, digest := c.ID, c.Approval.Digest
	assert.Equal(t, apiv2.ApplyWithAgent, c.ApplyWith)
	assert.Equal(t, apiv2.ApplyWithAgent, c.Approval.ApplyWith)
	assert.Nil(t, c.Approval.Repository)

	// Nothing but the session of somebody with the role for the namespace approves it.
	key, own := a.key(apikey.Key{Role: access.Admin}), a.token(a.approver, "write").Token
	for _, token := range []string{key, testAPIKey, own} {
		rec := do(a, http.MethodPost, "/api/v2/changes/"+id+"/approve", bearer(token), fmt.Sprintf(`{"digest": %q}`, digest))
		assert.Equal(t, auth.CodeSessionRequired, codeOf(rec))
	}
	for _, b := range []*signintest.Browser{bank, viewer} {
		assert.Equal(t, auth.CodeForbidden, codeOf(decide(b, id, "approve", digest)))
	}
	assert.Equal(t, auth.CodeChangeDiffers, codeOf(decide(a.approver, id, "approve", "another")))
	assert.Empty(t, a.agent.Messages())
	require.Equal(t, http.StatusOK, decide(a.approver, id, "approve", digest).Code)
	a.eventually("the agent didn't get it", func() bool { return len(a.agent.Messages()) == 1 })
	a.agent.Go(t, "shop", "Deployment/web", autoscalingv1alpha1.AppliedFirst)
	a.agent.Go(t, "shop", "Deployment/web", autoscalingv1alpha1.AppliedBatches)
	a.eventually("the server doesn't know", func() bool {
		c := a.read(viewer, id)
		return c.Phase == "applying" && c.Applied != nil && value(c.Applied.Phase) == "Batches"
	})

	// An undo needs the role operator or approver for the namespace. It needs no approval.
	const slow = "<script>alert(1)</script>\n{\"action\": \"approval.approve\"}"
	body := fmt.Sprintf(`{"message": %q}`, slow)
	for _, b := range []*signintest.Browser{bank, viewer} {
		assert.Equal(t, auth.CodeForbidden, codeOf(send(b, id, "undo", body)))
	}
	rec = a.approver.Send(http.MethodPost, "/api/v2/changes/"+id+"/undo", body,
		"Origin", "https://evil.example.com", "Sec-Fetch-Site", "cross-site")
	assert.Equal(t, http.StatusForbidden, rec.Code, "another page")
	require.Len(t, a.agent.Messages(), 1)
	require.Equal(t, http.StatusOK, send(a.approver, id, "undo", body).Code)
	a.eventually("the agent didn't undo it", func() bool { return len(a.agent.Messages()) == 2 })
	undo := a.agent.Messages()[1].(*agentv1.UndoChange)
	assert.Equal(t, id, undo.GetChange())
	assert.Equal(t, slow, undo.GetMessage())
	a.agent.Go(t, "shop", "Deployment/web", autoscalingv1alpha1.AppliedUndone)
	a.eventually("it isn't undone", func() bool { return a.happened(audit.ChangeUndone) })
	a.eventually("the page doesn't say so", func() bool { return a.read(viewer, id).Phase == "undone" })
	c = a.read(viewer, id)
	assert.Equal(t, "shop", c.Events[len(c.Events)-1].Actor.Name)

	// The audit log says who approved it, and texts don't become events of their own.
	require.Len(t, a.events(audit.Query{Action: string(audit.ChangeApplying)}), 1)
	for _, e := range a.events(audit.Query{Action: "change.*"}) {
		switch e.Action {
		case audit.ChangeApplying:
			by, _ := e.Details["approvedBy"].(map[string]any)
			assert.Equal(t, "shop", by["name"], e.Action)
		case audit.ChangeUndo:
			assert.Equal(t, "shop", e.Actor.Name)
			assert.Equal(t, slow, e.Details["message"])
		}
	}
	rec = a.alice.Send(http.MethodGet, "/api/v2/audit-events:export", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get("Content-Type"), "json")
	for line := range strings.Lines(rec.Body.String()) {
		assert.True(t, json.Valid([]byte(line)), line)
	}
	assert.Len(t, a.events(audit.Query{Action: "approval.approve"}), 1)
}

// TestApplying_Automatic has a policy that needs nobody to approve, and what the API shows of it.
func TestApplying_Automatic(t *testing.T) {
	a := newApplying(t)
	require.Equal(t, http.StatusNoContent, a.alice.Send(http.MethodDelete, "/api/v2/policies/ask", "").Code) // It requires an approval.
	const automatic = `{"priority": 9, "settings": {"applyWith": "agent", "applyAutomatically": true}}`
	rec := a.alice.Send(http.MethodPut, "/api/v2/policies/agent", automatic)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	get := func(path string, to any) {
		t.Helper()
		rec := a.alice.Send(http.MethodGet, "/api/v2/clusters/east"+path, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), to))
	}
	a.exec("UPDATE agents SET capabilities = capabilities || '{cluster.resize/v1}'")
	var got apiv2.EffectiveSettings
	get("/namespaces/shop/workloads/Deployment/web/effective-settings", &got)
	assert.Empty(t, got.Writes.BlockedBy)
	assert.Equal(t, apiv2.ApplyWithAgent, got.Writes.ApplyWith)
	assert.True(t, value(got.Writes.Automatic))
	var c apiv2.Cluster
	get("", &c)
	assert.Equal(t, apiv2.ResizeRunningPods, value(c.Agent.InPlaceResize))

	a.start()
	a.eventually("the agent didn't get it", func() bool { return len(a.agent.Messages()) == 1 })
	id := a.agent.Messages()[0].(*agentv1.ApplyChange).GetChange()
	assert.Empty(t, a.asked())
	a.agent.Go(t, "shop", "Deployment/web", autoscalingv1alpha1.AppliedFirst)
	a.agent.Go(t, "shop", "Deployment/web", autoscalingv1alpha1.AppliedBatches)
	a.eventually("there is no pull request", func() bool {
		c := a.read(a.alice, id)
		return c.Applied != nil && c.Applied.InGit != nil
	})
	change := a.read(a.alice, id)
	assert.True(t, value(change.Applied.Automatic))
	require.NotNil(t, change.Approval)
	assert.True(t, value(change.Approval.Automatic))
	assert.Equal(t, apiv2.ApprovalUsed, change.Approval.State)
	assert.Equal(t, "Opened", change.Applied.InGit.State)
	rec = a.alice.Send(http.MethodGet, "/api/v2/changes/"+value(change.Applied.InGit.Change), "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"applyWith":"pullRequest"`)
	assert.Equal(t, 1, a.git.Commits())
}

// TestApplying_AutomaticInGit has a cluster that can't change running pods.
func TestApplying_AutomaticInGit(t *testing.T) {
	a := newApplying(t)
	a.exec("UPDATE agents SET capabilities = capabilities || '{cluster.no-resize/v1}'")
	require.Equal(t, http.StatusNoContent, a.alice.Send(http.MethodDelete, "/api/v2/policies/ask", "").Code) // It requires an approval.
	rec := a.alice.Send(http.MethodPut, "/api/v2/policies/agent", `{"priority": 9, "settings": {"applyWith": "agent", "applyAutomatically": true}}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	a.start()
	a.eventually("there is no pull request", func() bool { return a.git.Commits() == 1 })
	rec = a.alice.Send(http.MethodGet, "/api/v2/clusters/east/namespaces/shop/workloads/Deployment/web/effective-settings", "")
	var got apiv2.EffectiveSettings
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, apiv2.ApplyWithPullRequest, got.Writes.ApplyWith)
	assert.Nil(t, got.Writes.Automatic)
	assert.Empty(t, got.Writes.BlockedBy)
	assert.Empty(t, a.agent.Messages())
}

// TestApplying_PullRequest has people who want the values that the agent has applied in Git.
func TestApplying_PullRequest(t *testing.T) {
	a := newApplying(t)
	require.Equal(t, http.StatusCreated, a.alice.Send(http.MethodPut, "/api/v2/policies/agent", withAgent).Code)
	bank, operator := a.member("bankers", "operator", "bank"), a.member("operators", "operator", "shop")
	a.allow("readers", "viewer", "shop", "bankers")
	a.start()
	a.eventually("nobody was asked", func() bool { return len(a.asked()) == 1 })
	c := a.asked()[0]
	open := func(b *signintest.Browser) *httptest.ResponseRecorder { return send(b, c.ID, "pull-request", "") }
	assert.Equal(t, auth.CodePullRequestRefused, codeOf(open(operator)), "nobody has approved it")
	require.Equal(t, http.StatusOK, decide(a.approver, c.ID, "approve", a.read(a.approver, c.ID).Approval.Digest).Code)
	a.eventually("the agent didn't get it", func() bool { return len(a.agent.Messages()) == 1 })
	a.agent.Go(t, "shop", "Deployment/web", autoscalingv1alpha1.AppliedFirst)
	a.agent.Go(t, "shop", "Deployment/web", autoscalingv1alpha1.AppliedBatches)
	a.eventually("the server doesn't know", func() bool { return a.read(operator, c.ID).Phase == "applying" })

	for _, b := range []*signintest.Browser{bank, a.approver} {
		assert.Equal(t, auth.CodeForbidden, codeOf(open(b)))
	}
	assert.Zero(t, a.git.Commits())
	rec := open(operator)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got apiv2.Change
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.NotEqual(t, c.ID, got.ID)
	assert.Equal(t, apiv2.ApplyWithPullRequest, got.ApplyWith)
	assert.Zero(t, a.git.Commits(), "a policy requires an approval for every change here")
	require.NotNil(t, got.Approval)
	assert.Equal(t, "operators", got.Approval.Requesters[0].Name)
	require.Equal(t, http.StatusOK, decide(a.approver, got.ID, "approve", got.Approval.Digest).Code)
	a.eventually("there is no pull request", func() bool { return a.happened(audit.ChangeOpened) })
	assert.Equal(t, 1, a.git.Commits())
	opened := a.events(audit.Query{Action: string(audit.ChangeOpened)})
	require.Len(t, opened, 1)
	assert.Equal(t, "operators", opened[0].Actor.Name)
	rec = open(operator)
	assert.Equal(t, auth.CodePullRequestRefused, codeOf(rec))
	assert.Contains(t, rec.Body.String(), "open already")
	assert.Equal(t, http.StatusOK, send(operator, c.ID, "undo", `{}`).Code)
}

// TestApplying_Blocks has everything that keeps the agent from changing a workload, as its page shows it.
func TestApplying_Blocks(t *testing.T) {
	a := newApplying(t)
	require.Equal(t, http.StatusCreated, a.alice.Send(http.MethodPut, "/api/v2/policies/agent", withAgent).Code)
	const workload, all = "/api/v2/clusters/east/namespaces/shop/workloads/Deployment/web/", "/api/v2/clusters/east/brake"
	key := bearer(a.key(apikey.Key{Role: access.Admin}))
	blocked := func(want ...string) (messages string) {
		t.Helper()
		rec := do(a, http.MethodGet, workload+"effective-settings", key, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var got apiv2.EffectiveSettings
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		codes := make([]string, 0, len(got.Writes.BlockedBy))
		for _, b := range got.Writes.BlockedBy {
			codes = append(codes, b.Code)
			messages += b.Message + "\n"
		}
		assert.ElementsMatch(t, want, codes, messages)
		return messages
	}
	blocked()
	require.Equal(t, http.StatusOK, a.alice.Send(http.MethodPut, all, `{"level": "pause", "reason": "a test"}`).Code)
	assert.Contains(t, blocked(policies.BlockChangesPaused), "paused: a test")
	require.Equal(t, http.StatusOK, a.alice.Send(http.MethodPut, all, `{"level": "stop"}`).Code)
	blocked(policies.BlockChangesStopped)
	require.Equal(t, http.StatusOK, endBrake(t, a.alice, "").Code)
	blocked()

	a.agent.Change(t, "shop", func(r *autoscalingv1alpha1.AppliedResources) {
		r.Paused, r.PausedBy, r.AgentPaused = true, autoscalingv1alpha1.PausedByAgent, true
	})
	a.agent.Report(t)
	blocked(policies.BlockChangesPaused)
	a.agent.Change(t, "shop", func(r *autoscalingv1alpha1.AppliedResources) { r.Stopped = true })
	a.agent.Report(t)
	blocked(policies.BlockChangesStopped)
	a.agent.Change(t, "shop", func(r *autoscalingv1alpha1.AppliedResources) {
		r.Stopped, r.Paused, r.PausedBy = false, false, ""
	})
	a.agent.Report(t)

	const percent = `{"settings": {"minChangePercent": 5}}`
	rec := do(a, http.MethodPut, workload+"override", key, percent)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Contains(t, blocked(policies.BlockRequesterUnknown), "changed the override of the workload (saved on ")
	require.Equal(t, http.StatusOK, a.alice.Send(http.MethodPut, workload+"override", percent).Code)
	blocked()
	require.Equal(t, http.StatusNoContent, do(a, http.MethodDelete, workload+"override", key, "").Code)
	assert.Contains(t, blocked(policies.BlockRequesterUnknown), "changed the override of the workload (removed on ")
	require.Equal(t, http.StatusCreated, a.alice.Send(http.MethodPut, workload+"override", `{"settings": {"minChangePercent": 5}}`).Code)
	blocked()
	require.Equal(t, http.StatusNoContent, a.alice.Send(http.MethodDelete, workload+"override", "").Code)
	blocked()

	const sizes, rails = "/api/v2/policies/sizes", "/api/v2/policies/rails"
	const on, off = `{"priority": 7, "settings": {"minChangePercent": 6}}`, `{"priority": 7, "enabled": false, "settings": {"minChangePercent": 6}}`
	put := func(headers map[string]string, path, body, etag string) string {
		t.Helper()
		headers = maps.Clone(headers)
		if etag != "" {
			headers["If-Match"] = etag
		}
		rec := do(a, http.MethodPut, path, headers, body)
		require.Contains(t, []int{http.StatusOK, http.StatusCreated}, rec.Code, rec.Body.String())
		return rec.Header().Get("ETag")
	}
	first := put(key, sizes, on, "")
	put(key, rails, `{"priority": 8, "guardrails": {"maxChangePercent": 90}}`, "")
	message := blocked(policies.BlockRequesterUnknown)
	assert.Contains(t, message, "the policy rails (saved on ")
	assert.Contains(t, message, "the policy sizes (saved on ")
	require.Equal(t, http.StatusNoContent, a.alice.Send(http.MethodDelete, rails, "").Code)
	saved := a.alice.Send(http.MethodPut, sizes, on)
	require.Equal(t, http.StatusOK, saved.Code, saved.Body.String())
	etag := saved.Header().Get("ETag")
	assert.NotEqual(t, first, etag)
	var policy apiv2.Policy
	require.NoError(t, json.Unmarshal(saved.Body.Bytes(), &policy))
	assert.Equal(t, "Alice", policy.UpdatedBy.Name)
	blocked()
	assert.Equal(t, etag, put(key, sizes, on, ""), "a key doesn't take that back")
	blocked()
	events := a.events(audit.Query{Action: string(audit.PolicyUpdate)})
	require.Len(t, events, 1)
	assert.Equal(t, "Alice", events[0].Actor.Name)
	assert.Empty(t, events[0].Changes)

	put(key, sizes, off, etag)
	assert.Contains(t, blocked(policies.BlockRequesterUnknown), "the policy sizes (saved on ")
	require.Equal(t, http.StatusOK, a.alice.Send(http.MethodPut, sizes, off).Code)
	blocked()

	// A pipeline with a personal token counts as its person.
	pipeline := bearer(a.token(a.alice, "write").Token)
	require.Equal(t, http.StatusNoContent, do(a, http.MethodDelete, sizes, key, "").Code)
	blocked()
	put(key, sizes, on, "")
	blocked(policies.BlockRequesterUnknown)
	put(pipeline, sizes, on, "")
	blocked()

	a.exec("DELETE FROM users")
	blocked(policies.BlockNoApprover)
}

// What new pods really get, and where there is something to see, also when the agent can't apply
// changes any more.
func TestApplying_Shown(t *testing.T) {
	a := newApplying(t)
	require.Equal(t, http.StatusCreated, a.alice.Send(http.MethodPut, "/api/v2/policies/agent", withAgent).Code)
	bank := a.member("bankers", "viewer", "bank")
	a.start()
	a.eventually("nobody was asked", func() bool { return len(a.asked()) == 1 })
	shown := func(b *signintest.Browser) (all []string) {
		var list apiv2.ClusterList
		require.NoError(t, json.Unmarshal(b.Send(http.MethodGet, "/api/v2/clusters", "").Body.Bytes(), &list))
		for _, c := range list.Items {
			if c.ChangesWithoutGit {
				all = append(all, c.Name)
			}
		}
		return all
	}
	now := func() (now apiv2.Applying) {
		rec := a.alice.Send(http.MethodGet, "/api/v2/clusters/east/applying", "")
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &now), rec.Body.String())
		return now
	}
	assert.Equal(t, []string{"east"}, shown(a.alice))
	lose := func() {
		a.exec(`UPDATE agents SET capabilities = array_remove(capabilities, 'apply/v1'),
			collectors = (SELECT jsonb_agg(c) FROM jsonb_array_elements(collectors) c WHERE c->>'kind' <> 'AppliedResources')`)
	}
	lose()
	assert.Empty(t, shown(a.alice), "it never changed anything")
	a.exec(`UPDATE agents SET capabilities = array_append(capabilities, 'apply/v1'),
		collectors = collectors || '[{"group": "autoscaling.sartorproj.io", "kind": "AppliedResources", "version": "v1alpha1", "state": "active"}]'`)

	c := a.read(a.approver, a.asked()[0].ID)
	require.Equal(t, http.StatusOK, decide(a.approver, c.ID, "approve", c.Approval.Digest).Code)
	a.eventually("the agent didn't get it", func() bool { return len(a.agent.Messages()) == 1 })
	a.agent.Go(t, "shop", "Deployment/web", autoscalingv1alpha1.AppliedFirst)
	assert.Nil(t, now().Namespaces[0].Changes[0].NewPods)
	a.agent.Go(t, "shop", "Deployment/web", autoscalingv1alpha1.AppliedBatches)
	a.agent.Change(t, "shop", func(r *autoscalingv1alpha1.AppliedResources) {
		e := r.Workloads["Deployment/web"]
		app := e.Containers["app"]
		app.NewPods.MemoryRequest = new(resource.MustParse("1Gi"))
		e.Phase, e.OnlyMore, e.Containers["app"] = autoscalingv1alpha1.AppliedUndone, true, app
		r.Workloads["Deployment/web"] = e
	})
	a.agent.Report(t)
	lose()
	got := now()
	assert.False(t, got.CanApply)
	change := got.Namespaces[0].Changes[0]
	assert.Equal(t, "Undone", change.Phase)
	assert.True(t, change.Active)
	assert.Equal(t, "1Gi", (*change.NewPods)["app"].Requests.Memory.String())
	assert.Equal(t, []string{"east"}, shown(a.alice))
	assert.Empty(t, shown(bank), "it is in another namespace")

	require.Equal(t, http.StatusOK, a.alice.Send(http.MethodPut, "/api/v2/clusters/east/brake", `{"level": "pause"}`).Code)
	assert.Equal(t, []string{"east"}, shown(bank))
	a.eventually("the rest can't be undone", func() bool { return send(a.approver, c.ID, "undo", `{}`).Code == http.StatusOK })
}

func value[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}

// endBrake ends the pause or stop of cluster east, or of a namespace in it.
func endBrake(t *testing.T, b *signintest.Browser, namespace string) *httptest.ResponseRecorder {
	t.Helper()
	var now apiv2.Applying
	require.NoError(t, json.Unmarshal(b.Send(http.MethodGet, "/api/v2/clusters/east/applying", "").Body.Bytes(), &now))
	q := url.Values{"id": {incluster.ByAgent}}
	if namespace != "" {
		q.Set("namespace", namespace)
	}
	for _, brake := range now.Brakes {
		if brake.Namespace == nil && namespace == "" || brake.Namespace != nil && *brake.Namespace == namespace {
			q.Set("id", brake.ID)
		}
	}
	return b.Send(http.MethodDelete, "/api/v2/clusters/east/brake?"+q.Encode(), "")
}

// TestAttack_BrakeElsewhere has people who hold up changes, or let them go on, where they may not.
func TestAttack_BrakeElsewhere(t *testing.T) {
	a := newApplying(t)
	bank, operator := a.member("bankers", "approver", "bank"), a.member("operators", "operator", "shop")
	const shop, all = "/api/v2/clusters/east/brake?namespace=shop", "/api/v2/clusters/east/brake"
	stop := `{"level": "stop"}`
	send := func(b *signintest.Browser, method, path, body string) *httptest.ResponseRecorder {
		return b.Send(method, path, body)
	}
	for _, b := range []*signintest.Browser{a.approver, operator, bank} {
		assert.Equal(t, auth.CodeForbidden, codeOf(send(b, http.MethodPut, all, stop)), "the whole cluster")
	}
	assert.Equal(t, auth.CodeForbidden, codeOf(send(bank, http.MethodPut, shop, stop)))
	assert.Empty(t, a.events(audit.Query{Action: "changes.*"}))
	require.Equal(t, http.StatusOK, send(operator, http.MethodPut, shop, `{"level": "pause"}`).Code)
	require.Equal(t, http.StatusOK, send(a.approver, http.MethodPut, shop, stop).Code)
	for _, b := range []*signintest.Browser{a.approver, operator, bank} {
		assert.Equal(t, auth.CodeForbidden, codeOf(endBrake(t, b, "shop")))
	}
	assert.Equal(t, auth.CodeChangesStopped, codeOf(send(operator, http.MethodPut, shop, `{"level": "pause"}`)))
	require.Equal(t, http.StatusOK, endBrake(t, a.alice, "shop").Code)
	assert.Len(t, a.events(audit.Query{Action: "changes.*"}), 3)
}

// TestAttack_TurnOn lets agents apply changes where nobody can approve them.
func TestAttack_TurnOn(t *testing.T) {
	s := newSignedIn(t)
	key := bearer(s.key(apikey.Key{Role: access.Admin}))
	put := func(h http.Handler, name, body string) *httptest.ResponseRecorder {
		return do(h, http.MethodPut, "/api/v2/policies/"+name, key, body)
	}
	in := func(scope, more string) string {
		return fmt.Sprintf(`{"priority": 5, "scope": {"include": [%s]}, "settings": {"applyWith": "agent"}%s}`, scope, more)
	}
	const everywhere, shop, both = `{}`, `{"namespaces": ["shop"]}`, `{"namespaces": ["shop"]}, {"namespaces": ["bank"]}`

	refused := func(h http.Handler, body, why string) {
		t.Helper()
		rec := put(h, "agent", body)
		assert.Equal(t, http.StatusConflict, rec.Code, rec.Body)
		assert.Equal(t, auth.CodeNoApprovals, codeOf(rec))
		assert.Contains(t, rec.Body.String(), why)
	}
	refused(newGuardedOn(t, s.db, nil, testKeys), in(everywhere, ""), "nobody can sign in")
	refused(s, in(everywhere, ""), "nobody who has signed in")

	alice := s.as(admins)
	rule := `{"role": "approver", "namespaces": ["shop"], "subject": {"type": "group", "provider": "main", "id": "shop"}}`
	s.rule(alice, "shop", rule)
	s.exec("DELETE FROM users") // Nobody has signed in before, and the rule is there.
	refused(s, in(shop, ""), "nobody who has signed in")
	s.as(map[string]any{"sub": "shop", "name": "shop", "groups": []string{"shop"}})
	refused(s, in(both, ""), "nobody who has signed in")
	refused(s, in(`{"clusters": ["east"], "namespaces": ["other*"]}`, ""), "nobody who has signed in")

	rec := put(s, "agent", in(shop, `, "guardrails": {"approval": {"required": false}}`))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "always needs an approval")
	// An override doesn't turn it on either, and a policy that is off changes nothing.
	const bank = `{"priority": 6, "enabled": %t, "scope": {"include": [{"namespaces": ["bank"]}]},
		"settings": {"applyWith": "agent"}}`
	rec = put(s, "off", fmt.Sprintf(bank, false))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body)
	on := map[string]string{"If-Match": rec.Header().Get("ETag"), "Authorization": key["Authorization"]}
	rec = do(s, http.MethodPut, "/api/v2/policies/off", on, fmt.Sprintf(bank, true))
	assert.Equal(t, auth.CodeNoApprovals, codeOf(rec))
	rec = put(s, "agent", in(shop, ""))
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body)
}

func (g *guarded) exec(sql string) {
	g.Helper()
	_, err := g.db.Exec(g.Context(), sql)
	require.NoError(g, err)
}
