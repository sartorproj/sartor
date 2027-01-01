import { formatCount, type Tone } from './format';
import type { Schemas } from './v2/client';

type Phase = Schemas['ChangePhase'];

const PHASES: Record<Phase, { label: string; tone: Tone; hint: string }> = {
  proposed: { label: 'Waiting', tone: 'info', hint: 'Nothing is written or applied yet' },
  opened: { label: 'Open', tone: 'info', hint: 'The pull request is open' },
  merged: { label: 'Merged', tone: 'info', hint: "The new values aren't in the cluster yet" },
  applying: { label: 'Being applied', tone: 'info', hint: 'The agent gives the new values to the pods' },
  rolledOut: { label: 'Rolled out', tone: 'info', hint: 'The pods have the new values, and Sartor watches them' },
  verified: { label: 'Verified', tone: 'good', hint: 'The workload runs as well as before' },
  regressed: { label: 'Regressed', tone: 'bad', hint: 'The workload runs worse than before' },
  inconclusive: { label: 'Inconclusive', tone: 'warn', hint: "Sartor couldn't tell how the workload runs, or the values never arrived" },
  closed: { label: 'Closed', tone: 'neutral', hint: 'The pull request was closed without merging it' },
  ignored: { label: 'Ignored', tone: 'neutral', hint: 'The pull request was closed with the label sartor-ignore, so there is no other one' },
  withdrawn: { label: 'Withdrawn', tone: 'neutral', hint: 'The change was given up before anything was written or applied' },
  rejected: { label: 'Rejected', tone: 'neutral', hint: 'Somebody decided against it' },
  undone: { label: 'Undone', tone: 'neutral', hint: 'Somebody or Sartor itself took the values back' },
  superseded: { label: 'Superseded', tone: 'neutral', hint: 'The workload got other values, and those count' },
  failed: { label: 'Failed', tone: 'bad', hint: "The agent couldn't apply it" },
};

const FOR_NEW_PODS = { label: 'For new pods', tone: 'info', hint: 'New pods start with the new values' } as const;

/** Phases a newer server may add keep their name. What is merged in Git is given to new pods by an agent. */
export const changePhase = (phase: string, inCluster = false): { label: string; tone: Tone; hint?: string } =>
  inCluster && phase === 'merged' ? FOR_NEW_PODS : Object.hasOwn(PHASES, phase) ? PHASES[phase as Phase] : { label: phase, tone: 'neutral' };

const WAITS: Record<string, string> = {
  gitRateLimit: 'The Git provider limits the requests',
  gitUnavailable: "The Git provider doesn't answer",
  gitRefused: "Sartor couldn't write to Git",
  clusterUnavailable: 'The agent of the cluster is away',
  controllerPullRequest: 'A pull request of the controller is still open',
  approval: 'Somebody has to approve it',
  signInRequired: 'A policy requires an approval, but nobody can sign in',
  changesPaused: 'The changes there are paused',
  changesStopped: 'The changes there are stopped',
  earlierChange: "The agent isn't done with the change before",
};

/** What a change waits for in a few words; the message of the server has the details. */
export const waitLabel = (code: string): string | undefined => (Object.hasOwn(WAITS, code) ? WAITS[code] : undefined);

/** The label and the message of the server as sentences, which its messages often aren't. */
export function waitText({ code, message }: Schemas['ChangeWait']): string {
  const text = [waitLabel(code), message].filter(Boolean).join(': ');
  return /[.!?]$/.test(text) ? text : `${text}.`;
}

/** "2 open, 1 merged", in the order in which a change goes through them. */
export function phaseCounts(phases: Record<string, number>): string {
  const order = [...Object.keys(PHASES), ...Object.keys(phases).filter((p) => !Object.hasOwn(PHASES, p))];
  return order
    .filter((p) => phases[p] > 0)
    .map((p) => `${formatCount(phases[p])} ${Object.hasOwn(PHASES, p) ? changePhase(p).label.toLowerCase() : p}`)
    .join(', ');
}

/** Since when changes are shown; the start of a day, so that the same question is asked all day. */
export const CHANGE_AGES = [
  { value: '', label: 'Any time' },
  { value: '7', label: 'Last 7 days' },
  { value: '30', label: 'Last 30 days' },
  { value: '90', label: 'Last 90 days' },
] as const;

export function sinceDay(days: string, now = new Date()): string | undefined {
  if (!days) return undefined;
  return new Date(now.getFullYear(), now.getMonth(), now.getDate() - Number(days)).toISOString();
}

export interface ChangeFilter {
  value: string;
  label: string;
  /** None for everything that has a pull request. */
  phases?: Array<Phase | 'all'>;
  /** Instead of phases. */
  approval?: Array<'pending' | 'approved'>;
}

export const CHANGE_FILTERS: readonly ChangeFilter[] = [
  { value: '', label: 'All', phases: ['all'] },
  { value: 'pull-request', label: 'With a pull request' },
  { value: 'waiting', label: 'Waiting', phases: ['proposed'] },
  { value: 'approval', label: 'Waiting for an approval', approval: ['pending'] },
  { value: 'approved', label: 'Approved, not applied yet', approval: ['approved'] },
  { value: 'open', label: 'Open', phases: ['opened'] },
  { value: 'applying', label: 'Being applied without Git', phases: ['applying'] },
  { value: 'rollout', label: 'Merged or applied, being watched', phases: ['merged', 'rolledOut'] },
  { value: 'regressed', label: 'Regressed', phases: ['regressed'] },
  { value: 'verified', label: 'Verified', phases: ['verified'] },
  { value: 'inconclusive', label: 'Inconclusive', phases: ['inconclusive'] },
  { value: 'closed', label: 'Closed without a merge', phases: ['closed', 'ignored'] },
  { value: 'undone', label: 'Undone or superseded', phases: ['undone', 'superseded'] },
  { value: 'failed', label: 'Failed', phases: ['failed'] },
  { value: 'withdrawn', label: 'Withdrawn', phases: ['withdrawn'] },
  { value: 'rejected', label: 'Rejected', phases: ['rejected'] },
];

export function actorText({ kind, name }: Schemas['AuditActor']): string {
  if (kind === 'apiKey') return /^api key\b/i.test(name) ? name : `API key ${name}`;
  if (kind === 'agent') return `agent ${name}`;
  if (kind === 'recovery') return 'the recovery key';
  return name || kind;
}
