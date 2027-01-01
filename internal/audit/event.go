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

// Package audit records who did what. An event is also what webhooks send.
//
// To record something new, add an Action to Actions and call one of these:
//
//   - Record, in the transaction that makes a change in the database, so that
//     there is never one without the other.
//   - Log.Begin before and Operation.End after a change somewhere else, such as
//     in Git. Nothing is changed when the first can't be saved.
//   - Log.After, for what must go on when the database is away.
//
// Webhooks and the API then have the event too.
package audit

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/redact"
)

// Action is what was done. Clients act on it, so its name never changes. The part
// before the dot is its group.
type Action string

// What people and programs do has a verb. What Sartor saw happen to a pull
// request has a participle.
const (
	AccessRefused       Action = "access.refused"
	LogExport           Action = "audit_log.export"
	LogPrune            Action = "audit_log.prune"
	SettingsUpdate      Action = "settings.update"
	APIKeyCreate        Action = "api_key.create"
	APIKeyRevoke        Action = "api_key.revoke"
	AccessRuleCreate    Action = "access_rule.create"
	AccessRuleUpdate    Action = "access_rule.update"
	AccessRuleDelete    Action = "access_rule.delete"
	SessionCreate       Action = "session.create"
	SessionRecover      Action = "session.recover"
	SessionRefused      Action = "session.refused"
	SessionEnd          Action = "session.end"
	SessionEndAll       Action = "session.end_all"
	PersonalTokenCreate Action = "personal_token.create"
	PersonalTokenRevoke Action = "personal_token.revoke"
	UserEndSessions     Action = "user.end_sessions"
	UserCreate          Action = "user.create"
	UserUpdate          Action = "user.update"
	UserDisable         Action = "user.disable"
	UserEnable          Action = "user.enable"
	UserDelete          Action = "user.delete"
	GroupCreate         Action = "group.create"
	GroupUpdate         Action = "group.update"
	GroupDelete         Action = "group.delete"
	SCIMRemoveMembers   Action = "scim.remove_members"
	ClusterCreate       Action = "cluster.create"
	ClusterUpdate       Action = "cluster.update"
	ClusterRevoke       Action = "cluster.revoke"
	ClusterRemove       Action = "cluster.remove"
	ClusterRegister     Action = "cluster.register"
	ClusterTokenCreate  Action = "cluster_token.create"
	ArgoCDSync          Action = "argocd.sync"
	ArgoCDRefresh       Action = "argocd.refresh"
	RecommendationApply Action = "recommendation.apply"
	WebhookCreate       Action = "webhook.create"
	WebhookUpdate       Action = "webhook.update"
	WebhookDelete       Action = "webhook.delete"
	PolicyCreate        Action = "policy.create"
	PolicyUpdate        Action = "policy.update"
	PolicyDelete        Action = "policy.delete"
	OverrideCreate      Action = "override.create"
	OverrideUpdate      Action = "override.update"
	OverrideDelete      Action = "override.delete"
	// WebhookTest is only sent to the webhook that is tested.
	WebhookTest Action = "webhook.test"

	// ApprovalRequested and ApprovalEnded are what Sartor does.
	ApprovalRequested Action = "approval.requested"
	ApprovalApprove   Action = "approval.approve"
	ApprovalReject    Action = "approval.reject"
	ApprovalEnded     Action = "approval.ended"

	// ChangeOpening comes before Git is asked for anything. Webhooks don't get it.
	ChangeOpening      Action = "change.opening"
	ChangeOpened       Action = "change.opened"
	ChangeReopened     Action = "change.reopened"
	ChangeMerged       Action = "change.merged"
	ChangeClosed       Action = "change.closed"
	ChangeVerified     Action = "change.verified"
	ChangeRegressed    Action = "change.regressed"
	ChangeInconclusive Action = "change.inconclusive"

	IntegrationTest  Action = "integration.test"
	AlertRouteCreate Action = "alert_route.create"
	AlertRouteUpdate Action = "alert_route.update"
	AlertRouteDelete Action = "alert_route.delete"
	FixPropose       Action = "fix.propose"

	// Those of alerts are only sent to webhooks that name them, see onlyWhenNamed.
	AlertFired    Action = "alert.fired"
	AlertResolved Action = "alert.resolved"
	AlertLogsRead Action = "alert.logs_read"

	// ChangeApplying comes before the agent of a cluster is asked for anything. Webhooks don't get it.
	ChangeApplying Action = "change.applying"
	// ChangeAccepted means that the agent has the change, ChangeApplied that new pods get its values,
	// and ChangeRolledOut that all pods have them.
	ChangeAccepted   Action = "change.accepted"
	ChangeApplied    Action = "change.applied"
	ChangeRolledOut  Action = "change.rolled_out"
	ChangeFailed     Action = "change.failed"
	ChangeUndone     Action = "change.undone"
	ChangeSuperseded Action = "change.superseded"
	// ChangeUndo is when somebody wants to have a change undone, or Sartor itself.
	ChangeUndo Action = "change.undo"

	// ChangesPause, ChangesStop and ChangesResume are for all changes in a cluster or namespace.
	ChangesPause  Action = "changes.pause"
	ChangesStop   Action = "changes.stop"
	ChangesResume Action = "changes.resume"

	DrainSettings Action = "drain.settings"
	DrainRequest  Action = "drain.request"
	// DrainStarting comes before the agent is asked to empty a node. Webhooks don't get it.
	DrainStarting Action = "drain.starting"
	// DrainStarted means that the node is cordoned.
	DrainStarted Action = "drain.started"
	DrainStop    Action = "drain.stop"
	DrainEnded   Action = "drain.ended"
)

// Actions has every action. The OpenAPI document describes them.
var Actions = []Action{
	AccessRefused, LogExport, LogPrune, SettingsUpdate,
	APIKeyCreate, APIKeyRevoke, AccessRuleCreate, AccessRuleUpdate, AccessRuleDelete,
	SessionCreate, SessionRecover, SessionRefused, SessionEnd, SessionEndAll, PersonalTokenCreate, PersonalTokenRevoke, UserEndSessions,
	UserCreate, UserUpdate, UserDisable, UserEnable, UserDelete, GroupCreate, GroupUpdate, GroupDelete, SCIMRemoveMembers,
	ClusterCreate, ClusterUpdate, ClusterRevoke, ClusterRemove, ClusterRegister, ClusterTokenCreate,
	ArgoCDSync, ArgoCDRefresh, RecommendationApply,
	WebhookCreate, WebhookUpdate, WebhookDelete, WebhookTest,
	PolicyCreate, PolicyUpdate, PolicyDelete, OverrideCreate, OverrideUpdate, OverrideDelete,
	ApprovalRequested, ApprovalApprove, ApprovalReject, ApprovalEnded,
	ChangeOpening, ChangeOpened, ChangeReopened, ChangeMerged, ChangeClosed, ChangeVerified, ChangeRegressed, ChangeInconclusive,
	IntegrationTest, AlertRouteCreate, AlertRouteUpdate, AlertRouteDelete, FixPropose,
	AlertFired, AlertResolved, AlertLogsRead,
	ChangeApplying, ChangeAccepted, ChangeApplied, ChangeRolledOut, ChangeFailed, ChangeUndone, ChangeSuperseded, ChangeUndo,
	ChangesPause, ChangesStop, ChangesResume,
	DrainSettings, DrainRequest, DrainStarting, DrainStarted, DrainStop, DrainEnded,
}

// onlyWhenNamed are the groups that a webhook doesn't get when it asks for all
// actions. There can be very many of them, and they came later than such webhooks.
var onlyWhenNamed = []string{"alert"}

// anyInGroup follows the name of a group in a pattern.
const anyInGroup = ".*"

// ValidPattern tells whether pattern is an action, or a group such as "change.*".
func ValidPattern(pattern string) bool {
	return slices.ContainsFunc(Actions, func(a Action) bool {
		group, _, _ := strings.Cut(string(a), ".")
		return pattern == string(a) || pattern == group+anyInGroup
	})
}

// Result is how it went.
type Result string

const (
	// Started is the result of an event before the change. The one after it has
	// the same operation id. If there is none, nobody knows how it went.
	Started   Result = "started"
	Succeeded Result = "succeeded"
	Failed    Result = "failed"
)

// The types of objects.
const (
	TypeAccessRule        = "accessRule"
	TypeAlert             = "alert"
	TypeAlertRoute        = "alertRoute"
	TypeAPIKey            = "apiKey"
	TypeArgoCDApplication = "argocdApplication"
	TypeAuditLog          = "auditLog"
	TypeChange            = "change"
	TypeCluster           = "cluster"
	TypeGroup             = "group"
	TypeIntegration       = "integration"
	TypeNode              = "node"
	TypeOperation         = "operation"
	TypePersonalToken     = "personalToken"
	TypePolicy            = "policy"
	TypeSCIMProvider      = "scimProvider"
	TypeSession           = "session"
	TypeSettings          = "settings"
	TypeUser              = "user"
	TypeWebhook           = "webhook"
	TypeWorkload          = "workload"
)

// Object is what something was done with, as it was called at that time. The
// fields that don't apply are empty.
type Object struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	// Cluster is empty for what isn't in a single one. Callers that are limited
	// to some clusters don't see such events.
	Cluster   string `json:"cluster,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Group     string `json:"group,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Name      string `json:"name,omitempty"`
	Component string `json:"component,omitempty"`
}

// Event is something that was done.
type Event struct {
	// ID and Time are set when they are missing.
	ID   string    `json:"id"`
	Time time.Time `json:"time"`
	// Actor is that of the context when it is missing.
	Actor  actor.Actor `json:"actor"`
	Action Action      `json:"action"`
	Object Object      `json:"object"`
	Result Result      `json:"result"`
	// Reason is why it failed. Credentials are removed from it, as far as they
	// can be recognized.
	Reason string `json:"reason,omitempty"`
	// OperationID is the same for the events before and after one change.
	OperationID string `json:"operationId,omitempty"`
	// RequestID is the same for the events of one request, and Address is where it came from.
	// They are those of the context when they are missing.
	RequestID string `json:"requestId,omitempty"`
	Address   string `json:"address,omitempty"`
	// Changes are the fields that got another value. Never put a secret in here.
	Changes []Change `json:"changes,omitempty"`
	// Details are more about it, depending on the action. Never put a secret
	// in here.
	Details map[string]any `json:"details,omitempty"`
}

// Change is a field that got another value. From is nil when it had none before, and To
// when it has none any more.
type Change struct {
	Field string `json:"field"`
	From  any    `json:"from,omitempty"`
	To    any    `json:"to,omitempty"`
}

// Compare returns the fields that differ, by name.
func Compare(before, after map[string]any) (changes []Change) {
	names := slices.AppendSeq(slices.Collect(maps.Keys(before)), maps.Keys(after))
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		from, _ := json.Marshal(before[name])
		to, _ := json.Marshal(after[name])
		if !bytes.Equal(from, to) {
			changes = append(changes, Change{Field: name, From: before[name], To: after[name]})
		}
	}
	return changes
}

// Fields returns the fields of v, which is an object in JSON, as Compare takes them. Those
// of an object in it have the name of that and a dot before their own.
func Fields(v any) map[string]any {
	encoded, err := json.Marshal(v)
	var in, out map[string]any
	if err != nil || json.Unmarshal(encoded, &in) != nil {
		return nil
	}
	out = map[string]any{}
	addFields(out, "", in)
	return out
}

func addFields(out map[string]any, prefix string, in map[string]any) {
	for name, value := range in {
		if inner, ok := value.(map[string]any); ok && len(inner) > 0 {
			addFields(out, prefix+name+".", inner)
		} else {
			out[prefix+name] = value
		}
	}
}

const (
	maxName    = 512
	maxText    = 2000
	maxDetails = 64 << 10
	maxChanges = 100
	// omitted is the name of the detail that says what is missing.
	omitted = "omitted"
)

func newID(prefix string) string { return prefix + strings.ToLower(rand.Text()) }

// ownSecretRE matches API keys, sessions, personal tokens and webhook secrets of Sartor.
var ownSecretRE = regexp.MustCompile(`\bsartor_(?:pat_|session_)?[a-z2-7]{12}_[a-z2-7]+|\bwhsec_[\w+/=-]+`)

func withoutSecrets(s string) string { return ownSecretRE.ReplaceAllString(redact.Text(s), "REDACTED") }

// text returns s as PostgreSQL can store it, and not longer than limit.
func text(s string, limit int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\uFFFD"), "\x00", "\uFFFD")
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "…"
}

// clean makes sure that the event can be stored, whatever is in it. An event that
// lacks something is better than none.
func (e *Event) clean() {
	for _, name := range []*string{
		&e.Actor.ID, &e.Actor.Name, &e.Actor.CredentialID, &e.Actor.Client, &e.Object.ID, &e.Object.Cluster, &e.Object.Namespace,
		&e.Object.Group, &e.Object.Kind, &e.Object.Name, &e.Object.Component,
	} {
		*name = text(*name, maxName)
	}
	e.Reason = text(withoutSecrets(e.Reason), maxText)
	for _, name := range []*string{&e.Address, &e.RequestID, &e.OperationID} {
		*name = text(*name, maxName)
	}
	if len(e.Details) == 0 {
		e.Details = nil
	} else {
		e.Details, _ = plain(e.Details).(map[string]any)
	}
	if len(e.Changes) == 0 {
		e.Changes = nil
		return
	}
	changes := make([]Change, 0, len(e.Changes))
	for _, c := range e.Changes {
		changes = append(changes, Change{Field: text(c.Field, maxName), From: plain(c.From), To: plain(c.To)})
	}
	if encoded, err := json.Marshal(changes); err != nil || len(encoded) > maxDetails {
		for i := range changes {
			changes[i].From, changes[i].To = nil, nil
		}
		if changes = changes[:min(len(changes), maxChanges)]; e.Details == nil {
			e.Details = map[string]any{}
		}
		e.Details[omitted] = "the values that changed are too large"
	}
	e.Changes = changes
}

// HideOthers removes the values in Details that are for something else than the object of e. What is
// left says that there were some.
func (e *Event) HideOthers() {
	changes, ok := e.Details["fileChanges"].([]any)
	if !ok {
		return
	}
	seen := slices.DeleteFunc(slices.Clone(changes), func(change any) bool {
		values, _ := change.(map[string]any)
		return values["otherObject"] != nil
	})
	if len(seen) < len(changes) {
		e.Details = maps.Clone(e.Details)
		e.Details["fileChanges"], e.Details["hiddenFileChanges"] = seen, true
	}
}

// plain turns v into what JSON can have, which turns every type into one of a few, without
// secrets and long texts.
func plain(v any) any {
	if v == nil {
		return nil
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return map[string]any{omitted: "they can't be encoded"}
	}
	if len(encoded) > maxDetails {
		return map[string]any{omitted: "they are too large"}
	}
	var out any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err := decoder.Decode(&out); err != nil {
		return map[string]any{omitted: "they can't be encoded"}
	}
	return cleanValue(out)
}

func cleanValue(v any) any {
	switch v := v.(type) {
	case string:
		return text(withoutSecrets(v), maxText)
	case []any:
		for i := range v {
			v[i] = cleanValue(v[i])
		}
	case map[string]any:
		cleaned := make(map[string]any, len(v))
		for name, value := range v {
			cleaned[text(name, maxName)] = cleanValue(value)
		}
		return cleaned
	}
	return v
}
