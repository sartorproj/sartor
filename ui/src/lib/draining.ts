import { mayResumeChanges, mayStopChanges } from './access';
import { shellWord } from './agent';
import { pluralCount, type Tone } from './format';
import { isMissing, isProblem, type Schemas } from './v2/client';
import { sentence } from './words';

export type Draining = Schemas['ClusterDraining'];
export type Drain = Schemas['NodeDrain'];
export type Plan = Schemas['DrainPlan'];
type Settings = Schemas['DrainingSettings'];
type Info = Schemas['ServerInfo'] | undefined;
interface Look {
  label: string;
  tone: Tone;
}

const known = <T>(names: Record<string, T>, key: string): T | undefined => (Object.hasOwn(names, key) ? names[key] : undefined);
const named = (names: Record<string, Look>, key: string): Look => known(names, key) ?? { label: key, tone: 'neutral' };

/** Why the server can't empty nodes. It is there also for one that doesn't say that it could. */
export const drainingMissing = (info: Info): string | undefined =>
  info?.missing.find((m) => m.feature === 'draining')?.reason ?? (info && !info.features?.includes('draining') ? 'It needs a newer version of Sartor.' : undefined);

export const mayChangeDraining = (info: Info, cluster: string): boolean => mayResumeChanges(info, { cluster });
export const mayStopDrain = (info: Info, cluster: string): boolean => mayStopChanges(info, { cluster });

export const MODES: Record<Settings['mode'], Look & { text: string }> = {
  off: { label: 'Off', tone: 'neutral', text: 'Sartor makes no plans and changes nothing.' },
  dryRun: { label: 'Dry run', tone: 'info', text: 'Sartor shows the exact plan, and never executes it.' },
  on: { label: 'On', tone: 'good', text: 'Sartor executes a plan after somebody has approved it.' },
};
export const modeOf = (mode: string) => known(MODES, mode) ?? { label: mode, tone: 'neutral' as const, text: '' };

const PHASES: Record<string, Look> = {
  checking: { label: 'Checks the plan again', tone: 'info' },
  cordoning: { label: 'Cordons the node', tone: 'info' },
  evicting: { label: 'Evicts pods', tone: 'info' },
  waiting: { label: 'Waits for the autoscaler', tone: 'info' },
  rollingBack: { label: 'Rolls back', tone: 'warn' },
  ended: { label: 'Ended', tone: 'neutral' },
};

const RESULTS: Record<string, Look> = {
  removed: { label: 'Node removed', tone: 'good' },
  notStarted: { label: 'Not begun', tone: 'neutral' },
  rolledBack: { label: 'Rolled back', tone: 'warn' },
  left: { label: 'Left to somebody else', tone: 'warn' },
  withdrawn: { label: 'Withdrawn', tone: 'neutral' },
  rejected: { label: 'Rejected', tone: 'neutral' },
  blocked: { label: 'Can’t go', tone: 'neutral' },
  refused: { label: 'Agent refused', tone: 'bad' },
  unknown: { label: 'End not known', tone: 'bad' },
};

/** What a plan waits for, or what the agent does, or how it ended. */
export function drainState({ state, dryRun, approval, progress, stop, result, reason }: Drain): Look {
  if (state === 'ended' && result === 'removed' && reason === 'notReady') return { label: 'Node removed, pods not ready', tone: 'bad' };
  if (state === 'ended') return named(RESULTS, result ?? 'unknown');
  if (state === 'planned') return dryRun ? { label: 'Only shown', tone: 'info' } : approval?.state === 'pending' ? { label: 'Waits for an approval', tone: 'warn' } : approval?.state === 'approved' ? { label: 'Approved, begins soon', tone: 'good' } : { label: 'Is planned again', tone: 'neutral' };
  if (stop && progress?.phase !== 'rollingBack') return { label: 'Is asked to stop', tone: 'warn' };
  return progress ? named(PHASES, progress.phase) : { label: 'Asks the agent to begin', tone: 'info' };
}

const PODS: Record<string, Look> = {
  waiting: { label: 'Waits', tone: 'neutral' },
  evicting: { label: 'Is evicted', tone: 'info' },
  gone: { label: 'Gone, replacement not ready', tone: 'info' },
  ready: { label: 'Replaced', tone: 'good' },
};
export const podState = (state: string): Look => named(PODS, state);

/** Something happens by itself in a moment, so the page looks again soon. */
export const isMoving = ({ current, search }: Draining): boolean => !!search.wanted || (!!current && (current.state !== 'planned' || current.approval?.state === 'approved'));

/** The agent is asked to do it or does it, but nobody hears from it. The node can be cordoned. */
export const isStranded = ({ current, connected, canDrain }: Draining): boolean => !!current && ['starting', 'running'].includes(current.state) && (!connected || !canDrain);

export const uncordonCommand = (node: string): string => `kubectl uncordon ${shellWord(node)}`;

/** What is approved is exactly the plan on the page. When the server has another one, the old one stays until somebody asks for the new one. */
export function isOtherPlan(shown: Drain | undefined, latest: Drain | undefined): boolean {
  if (shown?.state !== 'planned' || shown.approval?.state !== 'pending') return false;
  return latest?.id !== shown.id || latest.approval?.digest !== shown.approval.digest;
}

export function minutes(seconds: number): string {
  const [n, unit] = seconds % 3600 === 0 ? [seconds / 3600, 'hour'] : [Math.round(seconds / 60), 'minute'];
  return pluralCount(n, unit as string);
}

export interface Form {
  mode: Settings['mode'];
  nodes: string;
  ready: string;
  removal: string;
  self: boolean;
}

export const formOf = (s: Settings): Form => ({ mode: s.mode, nodes: String(s.maxNodesPerDay), ready: String(s.readyTimeoutSeconds / 60), removal: String(s.removalTimeoutSeconds / 60), self: s.allowSelfApproval });

const between = (text: string, min: number, max: number) => {
  const n = Number(text.trim());
  return /^\d+$/.test(text.trim()) && n >= min && n <= max ? undefined : `A whole number from ${min} to ${max}`;
};

/** The limits are those of the server and the agent, which refuse everything else. */
export const formErrors = ({ nodes, ready, removal }: Form) => ({ nodes: between(nodes, 1, 20), ready: between(ready, 1, 60), removal: between(removal, 5, 120) });

export const settingsOf = (f: Form): Settings => ({
  mode: f.mode,
  maxNodesPerDay: Number(f.nodes),
  readyTimeoutSeconds: Number(f.ready) * 60,
  removalTimeoutSeconds: Number(f.removal) * 60,
  allowSelfApproval: f.self,
});

/** Why nothing was decided or done. */
export function drainProblem(error: unknown, nothing: string): string {
  if (isProblem(error, 'change_differs')) return `${nothing}: the plan is another one by now. Look at it again.`;
  if (isProblem(error, 'session_required')) return `${nothing}: only somebody who signed in with a browser can decide.`;
  if (isMissing(error)) return `${nothing}: the plan isn’t there any more.`;
  return `${nothing}: ${sentence(error instanceof Error ? error.message : String(error))}`;
}

/** What a pull request would change. */
export function gitFixText({ annotation, value, oneAtATime }: NonNullable<Schemas['ConsolidationFix']['git']>): string {
  if (oneAtATime) return 'The PodDisruptionBudget gets maxUnavailable: 1 in place of what it has.';
  if (!annotation) return 'The manifest is changed as described.';
  return value === undefined ? `The annotation ${annotation} is removed from the pods.` : `The pods get the annotation ${annotation}: "${value}".`;
}
