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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/approval"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/fleet/fleettest"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/policies"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

// asking is a server with changes that wait for an approval.
type asking struct {
	*signedIn
	alice, approver *signintest.Browser
}

func newAsking(t *testing.T) *asking {
	a := newAskingWith(t)
	fleettest.NewCluster(t, a.db, "east")
	return a
}

func newAskingWith(t *testing.T, more ...func(*handlerOptions)) *asking {
	return askingOn(newMCPSignIn(t, more...))
}

func askingOn(s *signedIn) *asking {
	a := &asking{signedIn: s, alice: s.as(admins)}
	a.approver = a.member("shop", "approver", "shop")
	require.Equal(s, http.StatusCreated, a.alice.Send(http.MethodPut, "/api/v2/policies/ask",
		`{"priority": 5, "guardrails": {"approval": {"required": true}}}`).Code)
	return a
}

// allow makes a rule for a group.
func (a *asking) allow(rule, role, namespace, group string) {
	a.Helper()
	a.rule(a.alice, rule, fmt.Sprintf(
		`{"role": %q, "namespaces": [%q], "subject": {"type": "group", "provider": "main", "id": %q}}`,
		role, namespace, group))
}

// member returns the browser of somebody who has this role in a namespace.
func (a *asking) member(name, role, namespace string) *signintest.Browser {
	a.Helper()
	a.allow(name, role, namespace, name)
	return a.as(map[string]any{"sub": name, "name": name, "groups": []string{name}})
}

// change proposes one for a workload in this namespace, as an analysis does, and returns its id.
func (a *asking) change(namespace string, by actor.Actor) (id string) {
	a.Helper()
	ctx := actor.Into(a.Context(), by)
	require.NoError(a, a.db.InTx(ctx, func(tx pgx.Tx) error {
		key := "1/" + namespace + "/web"
		_, err := tx.Exec(ctx, `INSERT INTO jobs (kind, key, cluster_id)
			SELECT 'analyze', $1, id FROM clusters WHERE name = 'east'`, key)
		if err != nil {
			return err
		}
		c := history.Change{
			Held:      true,
			Workload:  history.Workload{Cluster: "east", Namespace: namespace, Group: "apps", Kind: "Deployment", Name: "web"},
			Record:    autoscalingv1alpha1.ChangeRecord{Written: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app"}}},
			Tailoring: types.NamespacedName{Namespace: namespace, Name: "web"}, TailoringCluster: "east",
		}
		c.ID, _, err = history.Propose(ctx, tx, history.JobRef{Kind: "analyze", Key: key}, c, "acme/apps", "sartor/web")
		if err != nil {
			return err
		}
		id = c.ID
		matching, override, err := policies.Locked(ctx, tx, policies.Workload(c.Workload))
		if err != nil {
			return err
		}
		cpu := resource.MustParse("120m")
		content, err := approval.ContentOf(c.Workload, &writeback.Request{
			Repository: "acme/apps", BaseBranch: "main", Path: "web.yaml",
			Updates: []writer.ResourceUpdate{{ContainerName: "app", Requests: &writer.ResourceValues{CPU: &cpu}}},
		}, policies.RulesOf(matching, override), true)
		if err != nil {
			return err
		}
		asked, err := approval.RequestersOf(ctx, tx, by, nil)
		if err != nil {
			return err
		}
		_, err = approval.Ask(ctx, tx, &c, content, asked, *policies.ApprovalFor(matching, nil, false))
		return err
	}))
	return id
}

func (a *asking) read(b *signintest.Browser, id string) (c apiv2.ChangeDetail) {
	a.Helper()
	rec := b.Send(http.MethodGet, "/api/v2/changes/"+id, "")
	require.Equal(a, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(a, json.Unmarshal(rec.Body.Bytes(), &c))
	require.NotNil(a, c.Approval)
	return c
}

func send(b *signintest.Browser, id, how, body string) *httptest.ResponseRecorder {
	return b.Send(http.MethodPost, "/api/v2/changes/"+id+"/"+how, body)
}

func decide(b *signintest.Browser, id, how, digest string) *httptest.ResponseRecorder {
	return send(b, id, how, fmt.Sprintf(`{"digest": %q, "comment": "because"}`, digest))
}

var nobodyAsked = actor.Actor{Kind: actor.System, Name: "sartor"}

func TestApprovals(t *testing.T) {
	a := newAsking(t)
	first, second := a.change("shop", nobodyAsked), a.change("bank", nobodyAsked)

	c := a.read(a.approver, first)
	assert.Equal(t, apiv2.ApprovalPending, c.Approval.State)
	assert.Equal(t, apiv2.ApplyWithPullRequest, c.Approval.ApplyWith)
	assert.Equal(t, "acme/apps", *c.Approval.Repository)
	assert.Equal(t, "main", *c.Approval.Branch)
	assert.Equal(t, "web.yaml", *c.Approval.Path)
	assert.Equal(t, []apiv2.AuditActor{}, c.Approval.Requesters)
	assert.False(t, c.Approval.RequesterUnknown)
	require.Len(t, c.Approval.Policies, 1)
	assert.Equal(t, "Alice", c.Approval.Policies[0].UpdatedBy.Name)
	assert.NotNil(t, c.Approval.ExpiresAt)
	assert.Equal(t, &apiv2.MayDecide{Approve: true, Reject: true}, c.Approval.MayDecide)

	pages := func(b *signintest.Browser, query string) (ids []string) {
		var list apiv2.ChangeList
		rec := b.Send(http.MethodGet, "/api/v2/changes?"+query, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
		for _, c := range list.Items {
			ids = append(ids, c.ID)
			assert.NotNil(t, c.Approval)
		}
		return ids
	}
	assert.Equal(t, []string{first}, pages(a.approver, "approval=pending"))
	assert.ElementsMatch(t, []string{first, second}, pages(a.alice, "approval=pending"))
	assert.Empty(t, pages(a.alice, "approval=approved"))

	for _, body := range []string{"", "{}", `{"digest": "x", "comment": "` + strings.Repeat("ä", 1001) + `"}`} {
		assert.Equal(t, http.StatusBadRequest, send(a.approver, first, "approve", body).Code, body)
	}
	for _, body := range []string{`{"digest": "x"}`, `{"digest": "x", "comment": "  "}`} {
		assert.Equal(t, http.StatusBadRequest, send(a.approver, first, "reject", body).Code, body)
	}

	rec := decide(a.approver, first, "approve", c.Approval.Digest)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	c = a.read(a.approver, first)
	assert.Equal(t, apiv2.ApprovalApproved, c.Approval.State)
	assert.Equal(t, "shop", c.Approval.Decision.By.Name)
	assert.Equal(t, "because", *c.Approval.Decision.Comment)
	assert.Nil(t, c.Approval.MayDecide)
	assert.Equal(t, []string{first}, pages(a.alice, "approval=approved"))
	assert.Equal(t, auth.CodeAlreadyDecided, codeOf(decide(a.alice, first, "reject", c.Approval.Digest)))

	c = a.read(a.alice, second)
	require.Equal(t, http.StatusOK, decide(a.alice, second, "reject", c.Approval.Digest).Code)
	c = a.read(a.alice, second)
	assert.Equal(t, apiv2.ChangePhase("rejected"), c.Phase)
	assert.NotNil(t, c.Approval.EndedAt)
	last := c.Events[len(c.Events)-1]
	assert.Equal(t, apiv2.ChangePhase("rejected"), last.Phase)
	assert.Equal(t, "Alice", last.Actor.Name)
	assert.Equal(t, "because", *last.Message)
	assert.Len(t, a.events(audit.Query{Action: "approval.*"}), 4)
}

// TestAttack_ApproveWith has everything but the session of a person.
func TestAttack_ApproveWith(t *testing.T) {
	a := newAsking(t)
	id := a.change("shop", nobodyAsked)
	digest := a.read(a.alice, id).Approval.Digest
	key := a.key(apikey.Key{Role: access.Admin})
	recovery := signintest.NewBrowser(a)
	a.settings.Write(t, "recovery-key", signintest.RandomKey("recovery"))
	rec := recovery.Send(http.MethodPost, "/api/v2/auth/recovery", fmt.Sprintf(`{"key": %q}`, signintest.RandomKey("recovery")))
	require.Less(t, rec.Code, 300, rec.Body.String())
	for _, how := range []string{"approve", "reject"} {
		path, body := "/api/v2/changes/"+id+"/"+how, fmt.Sprintf(`{"digest": %q, "comment": "x"}`, digest)
		for name, rec := range map[string]*httptest.ResponseRecorder{
			"API key":        do(a, http.MethodPost, path, bearer(key), body),
			"Secret key":     do(a, http.MethodPost, path, bearer(testAPIKey), body),
			"personal token": do(a, http.MethodPost, path, bearer(a.token(a.alice, "write").Token), body),
			"token of the identity provider": do(a, http.MethodPost, path, bearer(a.main.AccessToken(
				map[string]any{"sub": "alice", "groups": []string{signintest.AdminGroup}})), body),
			"recovery key": recovery.Send(http.MethodPost, path, body),
			"nobody":       do(a, http.MethodPost, path, nil, body),
		} {
			assert.Contains(t, []int{http.StatusForbidden, http.StatusUnauthorized}, rec.Code, "%s: %s", name, rec.Body)
			if name != "Secret key" && name != "nobody" {
				assert.Equal(t, auth.CodeSessionRequired, codeOf(rec), name)
			}
		}
		rec := a.alice.Send(http.MethodPost, path, body, "Origin", "https://evil.example.com", "Sec-Fetch-Site", "cross-site")
		assert.Equal(t, http.StatusForbidden, rec.Code, "another page")
	}
	c := a.read(recovery, id)
	assert.Equal(t, auth.CodeSessionRequired, *c.Approval.MayDecide.Code)
	assert.Equal(t, apiv2.ApprovalPending, c.Approval.State)
	for tool := range access.Tools {
		assert.NotContains(t, tool, "approv", "MCP never approves")
		assert.NotEqual(t, access.Approve, access.Tools[tool].Action, tool)
	}
	assert.Empty(t, a.events(audit.Query{Action: "approval.approve"}))
}

// TestAttack_ApproveElsewhere has people with rights for other places, and digests of other changes.
func TestAttack_ApproveElsewhere(t *testing.T) {
	a := newAsking(t)
	shop, bank := a.change("shop", nobodyAsked), a.change("bank", nobodyAsked)
	ofShop, ofBank := a.read(a.alice, shop).Approval.Digest, a.read(a.alice, bank).Approval.Digest
	require.NotEqual(t, ofShop, ofBank)

	for _, how := range []string{"approve", "reject"} {
		hidden, missing := decide(a.approver, bank, how, ofBank), decide(a.approver, "chg_none", how, ofBank)
		assert.Equal(t, http.StatusNotFound, hidden.Code)
		assert.Equal(t, missing.Code, hidden.Code)
		assert.Equal(t, codeOf(missing), codeOf(hidden))
		assert.Equal(t, auth.CodeChangeDiffers, codeOf(decide(a.alice, bank, how, ofShop)))
	}
	// Somebody who can read there, and approve in another namespace only.
	a.allow("reader", "viewer", "bank", "shop")
	rec := decide(a.approver, bank, "approve", ofBank)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, auth.CodeForbidden, codeOf(rec))
	may := a.read(a.approver, bank).Approval.MayDecide
	assert.False(t, may.Approve || may.Reject)
	assert.Equal(t, auth.CodeForbidden, *may.Code)
	operator := a.member("operators", "operator", "shop")
	assert.Equal(t, auth.CodeForbidden, codeOf(decide(operator, shop, "approve", ofShop)))
	assert.Equal(t, http.StatusOK, decide(a.approver, shop, "approve", ofShop).Code)
}

// into ends an approved change as a write does that updated the open pull request of this number,
// and returns the id of the change of that.
func (a *asking) into(namespace, id string, number int) (opened string) {
	a.Helper()
	at := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	url := fmt.Sprintf("https://github.com/acme/apps/pull/%d", number)
	pr := &autoscalingv1alpha1.Tailoring{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "web"}}
	pr.Spec.Target = autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"}
	pr.Status.Changes = []autoscalingv1alpha1.ChangeRecord{{
		PRNumber: number, PRUrl: url, State: "open", CreatedAt: at,
		Written: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app"}},
	}}
	opened = history.ChangesOf(pr, "east")[0].ID
	require.NoError(a, a.db.InTx(a.Context(), func(tx pgx.Tx) error {
		if err := history.RecordTailoring(a.Context(), tx, pr, "east", nil); err != nil {
			return err
		}
		if _, err := tx.Exec(a.Context(), "UPDATE approvals SET state = 'used', ended_at = now() WHERE change_id = $1", id); err != nil {
			return err
		}
		if err := approval.Moved(a.Context(), tx, id, opened); err != nil {
			return err
		}
		return history.Finish(a.Context(), tx, history.JobRef{Kind: "analyze", Key: "1/" + namespace + "/web"}, opened)
	}))
	return opened
}

// TestChange_FormerID asks for changes that went into an open pull request with the ids they had
// when somebody approved them.
func TestChange_FormerID(t *testing.T) {
	a := newAsking(t)
	shop, bank := a.change("shop", nobodyAsked), a.change("bank", nobodyAsked)
	digest := a.read(a.approver, shop).Approval.Digest
	for _, id := range []string{shop, bank} {
		require.Equal(t, http.StatusOK, decide(a.alice, id, "approve", a.read(a.alice, id).Approval.Digest).Code)
	}
	opened, ofBank := a.into("shop", shop, 1), a.into("bank", bank, 2)

	c := a.read(a.approver, shop)
	assert.Equal(t, opened, c.ID)
	assert.Equal(t, 1, *c.Number)
	assert.Equal(t, apiv2.ApprovalUsed, c.Approval.State)
	assert.Equal(t, a.read(a.approver, opened), c)
	assert.Equal(t, ofBank, a.read(a.alice, bank).ID)
	for _, how := range []string{"approve", "reject"} {
		rec := decide(a.approver, shop, how, digest)
		assert.Equal(t, http.StatusConflict, rec.Code)
		assert.Equal(t, codeOf(decide(a.approver, opened, how, digest)), codeOf(rec))
	}

	// It's the same answer as for an id that never was one.
	missing := a.approver.Send(http.MethodGet, "/api/v2/changes/chg_none", "")
	for _, id := range []string{bank, ofBank} {
		hidden := a.approver.Send(http.MethodGet, "/api/v2/changes/"+id, "")
		assert.Equal(t, http.StatusNotFound, hidden.Code)
		assert.Equal(t, strings.ReplaceAll(missing.Body.String(), "chg_none", id), hidden.Body.String())
		assert.Equal(t, http.StatusNotFound, decide(a.approver, id, "approve", digest).Code)
	}

	var list apiv2.ChangeList
	require.NoError(t, json.Unmarshal(a.alice.Send(http.MethodGet, "/api/v2/changes", "").Body.Bytes(), &list))
	ids := make([]string, 0, len(list.Items))
	for _, c := range list.Items {
		ids = append(ids, c.ID)
	}
	assert.ElementsMatch(t, []string{opened, ofBank}, ids)
	events := a.events(audit.Query{Action: "approval.approve"})
	require.Len(t, events, 2)
	for _, e := range events {
		assert.Contains(t, []string{opened, ofBank}, a.read(a.alice, e.OperationID).ID, "links in the audit log")
	}
}

// TestAttack_ApproveOwnRequest shows to people whether they asked for a change.
func TestAttack_ApproveOwnRequest(t *testing.T) {
	a := newAsking(t)
	who := func(b *signintest.Browser) actor.Actor {
		return actor.Actor{Kind: actor.Person, ID: *a.session(b).Caller.Subject.ID, Name: "somebody"}
	}
	id := a.change("shop", who(a.approver))
	c := a.read(a.approver, id)
	assert.Equal(t, auth.CodeOwnRequest, *c.Approval.MayDecide.Code)
	assert.False(t, c.Approval.MayDecide.Approve)
	assert.True(t, c.Approval.MayDecide.Reject)
	rec := decide(a.approver, id, "approve", c.Approval.Digest)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, auth.CodeOwnRequest, codeOf(rec))
	assert.Equal(t, http.StatusOK, decide(a.alice, id, "approve", c.Approval.Digest).Code)

	// Nobody knows who has the key. Everybody sees that before the decision.
	_, _, err := a.keys.Create(t.Context(), apikey.Key{
		Name: "ci", Role: access.Operator, CreatedBy: actor.Actor{Kind: actor.System, Name: "server keys", Origin: "command"},
	}, time.Hour)
	require.NoError(t, err)
	var keyID string
	require.NoError(t, a.db.Query(t.Context(), scanInto(&keyID), "SELECT id FROM api_keys WHERE name = 'ci'"))
	id = a.change("bank", actor.Actor{Kind: actor.APIKey, ID: keyID, Name: "ci"})
	c = a.read(a.alice, id)
	assert.True(t, c.Approval.RequesterUnknown)
	assert.Equal(t, "ci", c.Approval.Requesters[0].Name)
	assert.True(t, c.Approval.MayDecide.Approve)
	require.Equal(t, http.StatusOK, decide(a.alice, id, "approve", c.Approval.Digest).Code)
	for _, e := range a.events(audit.Query{Action: "approval.approve"}) {
		assert.Equal(t, e.OperationID == id, e.Details["requesterUnknown"])
	}
}

// TestApprovals_NoEvent has a database that can't store events.
func TestApprovals_NoEvent(t *testing.T) {
	a := newAsking(t)
	id := a.change("shop", nobodyAsked)
	digest := a.read(a.alice, id).Approval.Digest
	_, err := a.db.Exec(t.Context(), `CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN RAISE EXCEPTION 'refused'; END $$;
		CREATE TRIGGER refuse BEFORE INSERT ON audit_events FOR EACH STATEMENT EXECUTE FUNCTION refuse()`)
	require.NoError(t, err)
	for _, how := range []string{"approve", "reject"} {
		assert.Equal(t, http.StatusInternalServerError, decide(a.alice, id, how, digest).Code)
		assert.Equal(t, apiv2.ApprovalPending, a.read(a.alice, id).Approval.State)
	}
}

// TestApprovals_DatabaseLost loses the database at every message of a decision. It is kept with its
// event or not at all, and never counted twice.
func TestApprovals_DatabaseLost(t *testing.T) {
	for how, state := range map[string]apiv2.ApprovalState{"approve": apiv2.ApprovalApproved, "reject": apiv2.ApprovalRejected} {
		t.Run(how, func(t *testing.T) {
			u := newUnsteady(t)
			a := askingOn(u.signedIn)
			fleettest.NewCluster(t, a.db, "east")
			id := a.change("shop", nobodyAsked)
			digest := a.read(a.alice, id).Approval.Digest
			for n := 1; ; n++ {
				require.Less(t, n, 200)
				_, err := u.db.Exec(t.Context(), "SELECT 1") // so that there is a connection
				require.NoError(t, err)
				u.proxy.CutAt(n)
				rec := decide(a.approver, id, how, digest)
				u.proxy.Restore()
				var kept string
				require.NoError(t, u.steady.db.Query(t.Context(), scanInto(&kept), "SELECT state FROM approvals"))
				var events int
				require.NoError(t, u.steady.db.Query(t.Context(), scanInto(&events), "SELECT count(*) FROM audit_events WHERE action = $1", "approval."+how))
				if kept == string(apiv2.ApprovalPending) {
					require.Zero(t, events)
					require.Equal(t, http.StatusServiceUnavailable, rec.Code, "message %d: %s", n, rec.Body)
					continue
				}
				require.Equal(t, string(state), kept)
				require.Equal(t, 1, events)
				if rec.Code == http.StatusConflict { // Only the answer was lost before.
					require.Equal(t, auth.CodeAlreadyDecided, codeOf(rec))
					break
				}
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			}
		})
	}
}

// TestAttack_ApprovalsWithoutSignIn has a server that nobody can sign in to, after one where people could.
func TestAttack_ApprovalsWithoutSignIn(t *testing.T) {
	a := newAsking(t)
	id := a.change("shop", nobodyAsked)
	digest := a.read(a.alice, id).Approval.Digest
	off := newGuardedOn(t, a.db, nil, testKeys)
	key := bearer(a.key(apikey.Key{Role: access.Admin}))
	const rule = `{"priority": %d, "enabled": %t, "guardrails": {"approval": {"required": %t}}}`
	put := func(name string, priority int, enabled, required bool) *httptest.ResponseRecorder {
		return do(off, http.MethodPut, "/api/v2/policies/"+name, key, fmt.Sprintf(rule, priority, enabled, required))
	}
	rec := put("new", 9, true, true)
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, auth.CodeNoApprovals, codeOf(rec))
	assert.Equal(t, http.StatusCreated, put("off", 8, false, true).Code)
	assert.Equal(t, http.StatusCreated, put("none", 7, true, false).Code)
	rec = do(off, http.MethodPost, "/api/v2/changes/"+id+"/approve", key, fmt.Sprintf(`{"digest": %q}`, digest))
	assert.Equal(t, auth.CodeSessionRequired, codeOf(rec))
	const missing = `{"feature":"approvals"`
	assert.Contains(t, do(off, http.MethodGet, "/api/v2/server-info", key, "").Body.String(), missing)
	assert.NotContains(t, a.alice.Send(http.MethodGet, "/api/v2/server-info", "").Body.String(), missing)
}

// TestAttack_ApprovalShown reads a change while Sartor asks for other values. What is shown has
// to be what the digest stands for.
func TestAttack_ApprovalShown(t *testing.T) {
	a := newAsking(t)
	id := a.change("shop", nobodyAsked)
	const set = `UPDATE change_proposals SET record = jsonb_set(record, '{written}', $1::jsonb) WHERE id = $2`
	_, err := a.db.Exec(t.Context(), set, `[{"name":"app","requests":{"cpu":"120m"}}]`, id)
	require.NoError(t, err)

	answer := make(chan *httptest.ResponseRecorder)
	require.NoError(t, a.db.InTx(t.Context(), func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "LOCK TABLE approvals IN ACCESS EXCLUSIVE MODE"); err != nil {
			return err
		}
		go func() { answer <- a.approver.Send(http.MethodGet, "/api/v2/changes/"+id, "") }()
		require.Eventually(t, func() bool {
			var waiting bool
			err := tx.QueryRow(t.Context(), "SELECT EXISTS (SELECT FROM pg_locks WHERE relation = 'approvals'::regclass AND NOT granted)").Scan(&waiting)
			return err == nil && waiting
		}, 10*time.Second, 10*time.Millisecond, "nobody reads the approvals")
		for _, sql := range []string{
			`UPDATE change_proposals SET record = jsonb_set(record, '{written}', '[{"name":"app","requests":{"cpu":"900m"}}]')`,
			"UPDATE approvals SET state = 'ended', ended_at = now()",
			`INSERT INTO approvals (change_id, workload_id, digest, content, requesters, requester_unknown, allow_self, valid_for, expires_at)
				SELECT change_id, workload_id, 'sha256:new', jsonb_set(content, '{written}', '[{"ContainerName":"app","Requests":{"CPU":"900m"}}]'), requesters, false, false, valid_for, expires_at FROM approvals`,
		} {
			if _, err := tx.Exec(t.Context(), sql); err != nil {
				return err
			}
		}
		return nil
	}))

	rec := <-answer
	var c apiv2.ChangeDetail
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &c), rec.Body.String())
	assert.Equal(t, "sha256:new", c.Approval.Digest)
	assert.Equal(t, "900m", c.Written[0].Requests.CPU.String())
}

// TestApprovals_Everything has a change that also writes to autoscalers. All of it is shown.
func TestApprovals_Everything(t *testing.T) {
	a := newAsking(t)
	id := a.change("shop", nobodyAsked)
	_, err := a.db.Exec(t.Context(), `UPDATE approvals SET content = content || '{
		"provider": "gitlab", "branch": "sartor/web", "type": "helm", "helmValuePath": "web.resources", "containerPaths": {"app": "app.resources"},
		"flux": {"name": "web"}, "autoscalerFile": {"path": "hpa.yaml"}, "alignedResources": ["memory"],
		"vpaBounds": {"web": {"app": {"MinAllowed": {"CPU": "100m"}, "MaxAllowed": {"CPU": "2"}}, "proxy": {"MinAllowed": {"Memory": "1Gi"}}}}, "pullRequest": {"number": 7, "url": "https://example.com/pull/7"},
		"autoscaler": {"Kind": "HorizontalPodAutoscaler", "Name": "web", "Edits": [
			{"From": [{"Resource": "cpu", "Utilization": 80}], "To": {"Resource": "cpu", "Value": "700m"}}]},
		"fileChanges": [{"path": "hpa.yaml", "object": {"kind": "HorizontalPodAutoscaler", "name": "web"}, "field": "spec.x", "from": "80", "to": "700m"},
			{"path": "web.yaml", "document": 2, "field": "web.resources.limits.cpu", "from": "1", "openPullRequest": true}],
		"edits": [{"policy": "small", "deleted": true, "at": "2026-01-02T03:04:05Z", "by": {"kind": "person", "id": "usr_1", "name": "Ann"}}]
	}'`)
	require.NoError(t, err)
	rec := a.approver.Send(http.MethodGet, "/api/v2/changes/"+id, "")
	var c struct{ Approval map[string]any }
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &c), rec.Body.String())
	shown := map[string]any{}
	for _, field := range []string{
		"provider", "headBranch", "writeBackType", "helmValuePath", "containerPaths", "flux", "autoscalerFile", "alignedResources",
		"verticalPodAutoscalers", "scalingTargets", "ruleChanges", "fileChanges", "pullRequest",
	} {
		shown[field] = c.Approval[field]
	}
	got, err := json.Marshal(shown)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"provider": "gitlab", "headBranch": "sartor/web", "writeBackType": "helm", "helmValuePath": "web.resources", "containerPaths": {"app": "app.resources"},
		"flux": {"name": "web"}, "autoscalerFile": {"path": "hpa.yaml"}, "alignedResources": ["memory"],
		"verticalPodAutoscalers": [{"name": "web", "container": "app", "minAllowed": {"cpu": "100m"}, "maxAllowed": {"cpu": "2"}}, {"name": "web", "container": "proxy", "minAllowed": {"memory": "1Gi"}}],
		"pullRequest": {"number": 7, "url": "https://example.com/pull/7"},
		"scalingTargets": [{"kind": "HorizontalPodAutoscaler", "name": "web", "resource": "cpu", "from": [{"averageUtilization": 80}], "to": {"averageValue": "700m"}}],
		"fileChanges": [{"path": "hpa.yaml", "object": {"kind": "HorizontalPodAutoscaler", "name": "web"}, "field": "spec.x", "from": "80", "to": "700m"},
			{"path": "web.yaml", "document": 2, "field": "web.resources.limits.cpu", "from": "1", "openPullRequest": true}],
		"ruleChanges": [{"policy": "small", "deleted": true, "at": "2026-01-02T03:04:05Z", "by": {"kind": "person", "id": "usr_1", "name": "Ann"}}]
	}`, string(got))

	// It is over as soon as its time is, and the event says as much as the change.
	_, err = a.db.Exec(t.Context(), "UPDATE approvals SET expires_at = now()")
	require.NoError(t, err)
	over := a.read(a.approver, id).Approval
	assert.Equal(t, apiv2.ApprovalExpired, over.State)
	assert.NotNil(t, over.EndedAt)
	assert.Nil(t, over.ExpiresAt)
	assert.Nil(t, over.MayDecide)
	require.NoError(t, approval.Sweep(t.Context(), a.db))
	assert.Equal(t, apiv2.ApprovalExpired, a.read(a.approver, id).Approval.State)
	var details map[string]any
	require.NoError(t, a.db.Query(t.Context(), scanInto(&details), "SELECT details FROM audit_events WHERE action = 'approval.ended'"))
	for _, field := range []string{"helmValuePath", "containerPaths", "verticalPodAutoscalers", "scalingTargets", "ruleChanges", "fileChanges"} {
		assert.Equal(t, shown[field], details[field], field)
	}
}

// TestAttack_ApproveBesideHidden has a change that also changes a workload in a namespace that the
// approver can't see.
func TestAttack_ApproveBesideHidden(t *testing.T) {
	a := newAsking(t)
	id := a.change("shop", nobodyAsked)
	const own = `{"path": "web.yaml", "object": {"kind": "Deployment", "name": "web"}, "field": "own", "to": "120m"}`
	changes := `[` + own + `, {"path": "web.yaml", "object": {"kind": "Deployment", "name": "hidden", "namespace": "billing"}, "field": "x", "to": "120m",
		"otherObject": {"kind": "Deployment", "name": "hidden", "namespace": "billing"}}]`
	_, err := a.db.Exec(t.Context(), "UPDATE approvals SET content = content || jsonb_build_object('fileChanges', $1::jsonb)", changes)
	require.NoError(t, err)
	_, err = a.db.Exec(t.Context(), "UPDATE audit_events SET details = details || jsonb_build_object('fileChanges', $1::jsonb) WHERE action = 'approval.requested'", changes)
	require.NoError(t, err)

	hidden := func(name string, rec *httptest.ResponseRecorder, want bool) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", name, rec.Body)
		body := rec.Body.String()
		assert.Contains(t, body, `"own"`, name)
		for _, text := range []string{"billing", `"hidden"`} {
			assert.Equal(t, !want, strings.Contains(body, text), "%s: %s", name, text)
		}
		assert.Equal(t, want, strings.Contains(body, `"hiddenFileChanges":true`), name)
	}
	for _, path := range []string{"/api/v2/changes/" + id, "/api/v2/changes?approval=pending"} {
		hidden(path, a.approver.Send(http.MethodGet, path, ""), true)
		hidden(path, a.alice.Send(http.MethodGet, path, ""), false)
	}
	key := a.key(apikey.Key{Role: access.Viewer, Namespaces: []string{"shop"}})
	hidden("a key for the namespace", do(a, http.MethodGet, "/api/v2/changes/"+id, bearer(key), ""), true)
	for _, path := range []string{"/api/v2/audit-events?action=approval.*", "/api/v2/audit-events:export?action=approval.*"} {
		hidden(path, a.alice.Send(http.MethodGet, path, ""), false)
		hidden(path, a.alice.Send(http.MethodGet, path+"&namespace=shop", ""), false)
	}

	c := a.read(a.approver, id).Approval
	assert.False(t, c.MayDecide.Approve)
	assert.True(t, c.MayDecide.Reject)
	assert.Equal(t, auth.CodeForbidden, *c.MayDecide.Code)
	assert.True(t, a.read(a.alice, id).Approval.MayDecide.Approve)
	rec := decide(a.approver, id, "approve", c.Digest)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, auth.CodeForbidden, codeOf(rec))
	assert.NotContains(t, rec.Body.String(), "billing")

	a.allow("more", "approver", "billing", "shop")
	hidden("with the role there", a.approver.Send(http.MethodGet, "/api/v2/changes/"+id, ""), false)
	require.Equal(t, http.StatusOK, decide(a.approver, id, "approve", c.Digest).Code)
}

// TestApprovals_MayApprove lists only what somebody can approve, however much else waits.
func TestApprovals_MayApprove(t *testing.T) {
	a := newAsking(t)
	who := func(b *signintest.Browser) actor.Actor {
		return actor.Actor{Kind: actor.Person, ID: *a.session(b).Caller.Subject.ID, Name: "somebody"}
	}
	a.allow("more", "approver", "shop-*", "shop")
	a.allow("reader", "viewer", "bank", "shop")
	var others []string // the newest first
	for _, namespace := range []string{"shop", "shop-1", "shop-2"} {
		others = append([]string{a.change(namespace, nobodyAsked)}, others...)
	}
	bank := a.change("bank", nobodyAsked)
	beside := a.change("shop-3", nobodyAsked)
	_, err := a.db.Exec(t.Context(), `UPDATE approvals SET content = content || '{"fileChanges": [
		{"path": "web.yaml", "field": "own", "to": "120m"},
		{"path": "web.yaml", "field": "x", "to": "120m", "otherObject": {"kind": "Deployment", "name": "a", "namespace": "shop"}},
		{"path": "web.yaml", "field": "y", "to": "120m", "otherObject": {"kind": "Deployment", "name": "b", "namespace": "bank"}}]}' WHERE change_id = $1`, beside)
	require.NoError(t, err)
	over := a.change("shop-4", nobodyAsked)
	_, err = a.db.Exec(t.Context(), "UPDATE approvals SET expires_at = now() WHERE change_id = $1", over)
	require.NoError(t, err)
	own := []string{a.change("shop-5", who(a.approver)), a.change("shop-6", who(a.approver)), a.change("shop-7", who(a.approver))}

	list := func(b *signintest.Browser, query string) (ids []string, total int) {
		t.Helper()
		for next := ""; ; {
			var page apiv2.ChangeList
			rec := b.Send(http.MethodGet, "/api/v2/changes?"+query+next, "")
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
			for _, c := range page.Items {
				ids = append(ids, c.ID)
				if strings.Contains(query, "mayApprove=true") {
					assert.True(t, c.Approval.MayDecide.Approve)
				}
			}
			if next != "" {
				assert.Equal(t, total, page.Total)
			}
			if total = page.Total; page.NextPageToken == nil {
				return ids, total
			}
			next = "&pageToken=" + *page.NextPageToken
		}
	}
	for _, query := range []string{"mayApprove=true", "approval=pending&mayApprove=true", "approval=pending&mayApprove=true&pageSize=1", "mayApprove=true&pageSize=2"} {
		ids, total := list(a.approver, query)
		assert.Equal(t, others, ids, query)
		assert.Equal(t, 3, total, query)
		ids, total = list(a.alice, query)
		assert.Equal(t, 8, total, query)
		assert.Subset(t, ids, append([]string{bank, beside}, own...), query)
	}
	_, total := list(a.approver, "approval=pending&mayApprove=false")
	assert.Equal(t, 8, total)
	for query, want := range map[string]int{
		"&namespace=shop-1": 1, "&namespace=bank": 0, "&cluster=west": 0, "&cluster=east": 3, "&phase=proposed": 3, "&phase=opened": 0,
		"&state=open": 0, "&approval=approved": 0,
	} {
		ids, total := list(a.approver, "mayApprove=true"+query)
		assert.Len(t, ids, want, query)
		assert.Equal(t, want, total, query)
	}

	// The list and the decision agree.
	for _, id := range append([]string{bank, beside, over}, append(own, others...)...) {
		rec := decide(a.approver, id, "approve", a.read(a.alice, id).Approval.Digest)
		assert.Equal(t, slices.Contains(others, id), rec.Code == http.StatusOK, "%s: %s", id, rec.Body)
	}
	_, total = list(a.approver, "mayApprove=true")
	assert.Zero(t, total)

	_, err = a.db.Exec(t.Context(), "UPDATE approvals SET allow_self = true WHERE change_id = $1", own[0])
	require.NoError(t, err)
	ids, _ := list(a.approver, "mayApprove=true")
	assert.Equal(t, own[:1], ids, "their own request, which the policy allows")

	key := bearer(a.key(apikey.Key{Role: access.Admin}))
	assert.Contains(t, do(a, http.MethodGet, "/api/v2/changes?mayApprove=true", key, "").Body.String(), `"total":0`)
	const all = "/api/v2/changes?mayApprove=true"
	require.Equal(t, http.StatusNoContent, a.alice.Send(http.MethodDelete, "/api/v2/users/"+who(a.approver).ID+"/sessions", "").Code)
	assert.Equal(t, http.StatusUnauthorized, a.approver.Send(http.MethodGet, all, "").Code)
	_, err = a.db.Exec(t.Context(), "UPDATE sessions SET expires_at = now()")
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, a.alice.Send(http.MethodGet, all, "").Code)
}
