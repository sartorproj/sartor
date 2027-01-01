import { isPerson } from './access';
import { actorText } from './changePhase';
import { isInCluster } from './applying';
import { when, type Tone } from './format';
import { isMissing, isProblem, type Schemas } from './v2/client';
import { sentence } from './words';

export type Approval = Schemas['ChangeApproval'];

/** What to do when nobody else can approve. */
export const APPROVAL_DOCS = 'https://github.com/sartorproj/sartor/blob/main/docs/policies.md#approvals';

type Change = Schemas['Change'];
type Info = Schemas['ServerInfo'] | undefined;

const STATES: Record<Schemas['ApprovalState'], { label: string; tone: Tone; hint: string }> = {
  pending: { label: 'Waits for an approval', tone: 'warn', hint: 'Sartor changes nothing until somebody approves it' },
  approved: { label: 'Approved', tone: 'good', hint: 'Sartor applies it as soon as it can' },
  used: { label: 'Approved and used', tone: 'good', hint: 'Sartor began to apply it' },
  rejected: { label: 'Rejected', tone: 'bad', hint: 'The same values are not proposed again for some time' },
  expired: { label: 'Expired', tone: 'neutral', hint: 'Nobody decided in time, or the approval was not used in time' },
  ended: { label: 'Ended', tone: 'neutral', hint: 'Something else was in the way' },
};

/** States of a newer server keep their name. */
export const approvalState = (state: string): { label: string; tone: Tone; hint?: string } =>
  Object.hasOwn(STATES, state) ? STATES[state as Approval['state']] : { label: state, tone: 'neutral' };

/** How the values get to the workload. Only a way that this UI knows is called a pull request. */
export const isPullRequest = ({ applyWith }: Pick<Approval, 'applyWith'>): boolean => applyWith === 'pullRequest';

/** How the values get to the workload, in words; undefined for a way that this UI doesn't know. */
export const wayText = (a: Pick<Approval, 'applyWith'>): string | undefined => (isPullRequest(a) ? 'A pull request' : isInCluster(a) ? 'The agent, without Git' : undefined);

/** Whether nobody can approve it, because whoever does could have asked for it. */
export const isTooUnknown = (a: Approval): boolean => isInCluster(a) && a.requesterUnknown && !a.allowSelf;

/** Whether policies can require approvals. They need people who can sign in. */
export const keepsApprovals = (info: Info, signIn: Schemas['SignIn'] | undefined): boolean => !!info && !!signIn && info.database !== 'none' && !info.missing.some((m) => m.feature === 'approvals');

/** Somebody who can approve somewhere. A session decides, never a token or a key. */
export const isApprover = (info: Info): boolean => isPerson(info) && info?.caller.credential === 'session' && info.caller.grants.some((g) => g.role === 'approver' || g.role === 'admin');

/**
 * Whether what the server has now is something else than what somebody may be about to approve. Then the
 * page keeps what it shows until they ask for the new values.
 */
export function isOther(shown: Change | undefined, latest: Change): boolean {
  if (shown?.approval?.state !== 'pending') return false;
  if (latest.approval?.digest !== shown.approval.digest) return true;
  // Once decided, the same values can be a part of a pull request that was open already, which has another id.
  if (latest.approval.state !== 'pending') return false;
  // Who asked isn't a part of the digest.
  return latest.id !== shown.id || whoAsked(latest.approval) !== whoAsked(shown.approval);
}

const whoAsked = ({ requesterUnknown, requesters, allowSelf, ruleChanges }: Approval): string =>
  JSON.stringify([requesterUnknown, allowSelf, requesters.map((r) => [r.kind, r.id, r.name]), ruleChanges.map((r) => [r.policy, !!r.deleted, r.at, r.by.kind, r.by.id, r.by.name])]);

/** The target of an autoscaler as it is applied. */
export const exactTarget = (value: Schemas['AutoscalingTargetValue'] | undefined): string =>
  value?.averageUtilization !== undefined ? `${value.averageUtilization}% of the request` : value?.averageValue !== undefined ? `${value.averageValue} per pod` : 'unknown';

/** Why nothing was decided. */
export function decisionProblem(error: unknown, doing: 'approve' | 'reject'): string {
  const nothing = `Nothing was ${doing === 'approve' ? 'approved' : 'rejected'}`;
  const message = error instanceof Error ? error.message : String(error);
  if (isProblem(error, 'change_differs')) return `${nothing}: the change is another one by now. Look at what is different first.`;
  if (isProblem(error, 'already_decided')) return `${nothing}: somebody else has decided already.`;
  if (isProblem(error, 'approval_ended')) return `${nothing}: the change doesn't wait for a decision any more.`;
  if (isProblem(error, 'approvals_unavailable')) return `${nothing}: this server has no approvals at the moment, because nobody can sign in.`;
  if (isProblem(error, 'own_request')) return `${nothing}: you count as somebody who asked for this change, so somebody else has to approve it.`;
  if (isProblem(error, 'requester_unknown')) return `${nothing}. ${sentence(message)}`;
  if (isProblem(error, 'session_required')) return `${nothing}: only somebody who signed in with a browser can decide.`;
  if (isMissing(error)) return `${nothing}: the change isn't there any more, or you may not see it.`;
  return `Could not ${doing} the change: ${message}`;
}

const isSame = (a: Schemas['AuditActor'], b: Schemas['AuditActor']): boolean => a.kind === b.kind && (a.id || b.id ? a.id === b.id : a.name === b.name);

const did = ({ policy, deleted }: Schemas['RuleChange']): string => `${deleted ? 'deleted' : 'changed'} ${policy === undefined ? 'the override' : `the policy ${policy}`}`;

const joined = (parts: string[]): string => (parts.length > 1 ? `${parts.slice(0, -1).join(', ')} and ${parts.at(-1)}` : parts.join());

const by = (r: Schemas['RuleChange']): string => `${r.deleted ? 'deleted' : 'changed'} by ${actorText(r.by)}`;

/** One entry for each rule: its newest change, and the earlier ones, because the server also sends those that were replaced since. */
export function rulesThatChanged(changes: Schemas['RuleChange'][]): Array<{ /** Absent for the override. */ policy?: string; deleted: boolean; newest: string; earlier: string }> {
  const rules = new Map<string | undefined, Schemas['RuleChange'][]>();
  for (const r of [...changes].sort((a, b) => Date.parse(b.at) - Date.parse(a.at))) rules.set(r.policy, [...(rules.get(r.policy) ?? []), r]);
  return [...rules].map(([policy, [newest, ...rest]]) => {
    const earlier = new Map<string, string[]>();
    for (const r of rest) earlier.set(by(r), [...(earlier.get(by(r)) ?? []), when(r.at)]);
    return {
      policy,
      deleted: !!newest.deleted,
      newest: `${by(newest)} on ${when(newest.at)}`,
      earlier: [...earlier].map(([who, times]) => `${who} on ${joined(times)}`).join('; '),
    };
  });
}

/** The people who can't approve the change because of what they did, and what that was if it wasn't asking for it. */
export function requestersText({ approval, requestedBy }: Pick<Change, 'approval' | 'requestedBy'>): string | undefined {
  if (!approval) return undefined;
  const { requesters, requesterUnknown, ruleChanges } = approval;
  const names = requesters.map((actor) => {
    const rules = requestedBy && isSame(requestedBy, actor) ? [] : ruleChanges.filter((r) => isSame(r.by, actor));
    return `${actorText(actor)}${rules.length > 0 ? `, who ${joined([...new Set(rules.map(did))])}` : ''}`;
  });
  if (requesterUnknown) names.push(names.length > 0 ? "an API key whose person isn't known" : "An API key whose person isn't known");
  return names.join(names.some((n) => n.includes(', ')) ? '; ' : ', ') || undefined;
}

/** Who asked for the change: the people from the approval, or an unknown API key, before Sartor itself. */
export const requestedByText = (change: Pick<Change, 'approval' | 'requestedBy'>): string | undefined => requestersText(change) ?? (change.requestedBy && actorText(change.requestedBy));

/** Why somebody can't approve it who has the role for that. */
export function ownReason({ approval, requestedBy }: Pick<Change, 'approval' | 'requestedBy'>, me: string | undefined): string {
  const isMe = (actor: Schemas['AuditActor'] | undefined) => !!me && actor?.kind === 'person' && actor.id === me;
  const ruleChanges = approval?.ruleChanges ?? [];
  const rules = [...new Set(ruleChanges.filter((r) => isMe(r.by)).map(did))];
  const so = 'so somebody else has to approve it.';
  if (rules.length > 0) return `You ${isMe(requestedBy) ? 'asked for this change and ' : ''}${joined(rules)}${isMe(requestedBy) ? ',' : ', which can be the reason for this change,'} ${so}`;
  if (ruleChanges.some((r) => r.by.kind === 'apiKey')) return `You, or an API key that you created, asked for this change or changed a rule behind it, ${so}`;
  return `You asked for this change, ${so}`;
}

/** Shown to somebody whose decision came too late, when the page has the other one already. */
export function lateDecision(approval: Approval, error: unknown, doing: 'approve' | 'reject', me: string | undefined): string | undefined {
  const { decision, state } = approval;
  // An answer can get lost although the decision counted.
  if (decision && me && decision.by.id === me) return undefined;
  if (!decision || !isProblem(error, 'already_decided')) return decisionProblem(error, doing);
  return `Your ${doing === 'approve' ? 'approval' : 'rejection'} didn't count: ${actorText(decision.by)} ${state === 'rejected' ? 'rejected' : 'approved'} the change before you.`;
}
