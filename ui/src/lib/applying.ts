import { exactValues } from './exactValues';
import { formatCount, when, type Tone } from './format';
import { parseQuantity } from './quantity';
import type { ServerState } from './server';
import type { Schemas } from './v2/client';
import { sentence } from './words';

type Change = Pick<Schemas['Change'], 'applyWith' | 'applied' | 'phase'>;
type Applying = Schemas['Applying'];
type Namespace = Schemas['ApplyingNamespace'];
type Brake = Schemas['Brake'];
type Entry = Namespace['changes'][number];

const CAPABILITY = 'apply/v1';

const RESIZE: Record<string, string> = { none: 'Not supported', runningPods: 'Supported', allPods: 'Supported, also for new pods' };

/** Whether the cluster can change running pods, as its agent found out, and whether the agent may. Undefined when it hasn't said so. */
export function resizeText(agent: Schemas['Agent']): { value: string; note?: string } | undefined {
  const { inPlaceResize: can } = agent;
  if (!can) return undefined;
  const value = Object.hasOwn(RESIZE, can) ? RESIZE[can] : can;
  if (can === 'none') return { value, note: 'changes go through Git' };
  return { value, note: canApply({ agent }) ? 'the agent may apply changes' : 'not turned on in the agent' };
}

/** Whether the agent of the cluster is allowed to change pods, which is off by default. */
export const canApply = (cluster: Pick<Schemas['Cluster'], 'agent'>): boolean => !!cluster.agent?.capabilities?.includes(CAPABILITY);

export const someCanApply = ({ clusters }: ServerState): boolean => clusters.some(canApply);

/** Whether there is something to see: an agent that isn't allowed to apply changes any more can have left some. */
export const hasApplying = (cluster: Pick<Schemas['Cluster'], 'agent' | 'changesWithoutGit'>): boolean => cluster.changesWithoutGit || canApply(cluster);

export const someHaveApplying = ({ clusters }: ServerState): boolean => clusters.some(hasApplying);

export const isInCluster = (change: Pick<Partial<Schemas['Change']>, 'applyWith'>): boolean => change.applyWith === 'agent';

interface Stage {
  label: string;
  tone: Tone;
  hint: string;
}

const STAGES: Record<string, Stage> = {
  Checking: { label: 'Checking', tone: 'info', hint: 'The agent checks whether it can make the change. No pod was changed yet.' },
  First: { label: 'Trying one pod', tone: 'info', hint: 'One running pod has the new values. The others follow when it does well for 10 minutes.' },
  Batches: { label: 'Changing the others', tone: 'info', hint: 'The first pod did well. The others get the values a few at a time, and new pods get them too.' },
  Waiting: { label: 'Waiting for new pods', tone: 'info', hint: 'New pods get the values. The rest get them when they are replaced, for example with the next deployment.' },
  Watching: { label: 'Watching', tone: 'info', hint: 'The pods have the values, and the agent watches how they do.' },
  Done: { label: 'Applied', tone: 'good', hint: 'The pods got the values, and new ones get them too.' },
  Undoing: { label: 'Being undone', tone: 'warn', hint: 'New pods start with the values of the workload again. Running ones get them as far as that works without a restart.' },
  Undone: { label: 'Undone', tone: 'neutral', hint: 'New pods start with the values of the workload again.' },
  Failed: { label: 'Failed', tone: 'bad', hint: "The agent doesn't go on with the change. Pods that have the values keep them." },
  Superseded: { label: 'Superseded', tone: 'neutral', hint: 'The workload got other values, and those count.' },
};

/** What Sartor undoes by itself only gives CPU and memory back, and keeps what there is more of. */
const PARTLY: Stage = { label: 'Partly undone', tone: 'warn', hint: 'Running pods got back what they had more of before. What the change raised is still there, also for new pods. Undo it to take that back too.' };

/** `active` as in the state of the cluster: whether new pods still get other values. */
export const isPartlyUndone = (entry: Pick<Entry, 'phase' | 'active'> | undefined): boolean => entry?.phase === 'Undone' && entry.active;

/** How far the agent is. A newer one can have stages that this UI doesn't know. */
export function stageOf(phase: string | undefined, active = false): Stage {
  if (phase === 'Undone' && active) return PARTLY;
  if (!phase) return { label: 'Sent to the agent', tone: 'info', hint: "The agent hasn't reported the change yet." };
  return Object.hasOwn(STAGES, phase) ? STAGES[phase] : { label: phase, tone: 'neutral', hint: '' };
}

/** In the others, 0 can also mean that the agent hasn't counted. */
const COUNTED: ReadonlySet<string | undefined> = new Set(['Batches', 'Waiting', 'Watching', 'Done']);

/**
 * Whether the number is still the one from before the phase, because the agent counts only when it goes on.
 * An undo that has reached all pods isn't `Undoing` any more.
 */
function isOldCount({ phase, since, undo, live = 0, wanted = 0 }: Schemas['ChangeApplied'], place?: Pick<Place, 'undoWaits' | 'entry'>): boolean {
  const asked = !!undo && (!undo.sentAt || !!undo.error);
  if (phase === 'Undoing') return asked || !place || !!place.undoWaits || live >= wanted;
  return phase === 'Checking' || phase === 'Failed' || (LOOKED.has(phase) && !since) || (phase === 'Undone' && (asked || (isPartlyUndone(place?.entry) && !!undo && !undo.onlyMore)));
}

/** The agent doesn't look at the pods any more, so what it said is from when this began. */
const LOOKED: ReadonlySet<string | undefined> = new Set(['Done', 'Undone']);

/** When the agent last counted the pods, if that is over. */
export const lastLook = ({ phase, since }: Schemas['ChangeApplied']): string | undefined => (since && LOOKED.has(phase) ? when(since) : undefined);

/** "7 of 10 pods have the values", or the former ones in an undo; undefined when it isn't known. Without `place` that is so for each undo that goes on. */
export function liveText(applied: Schemas['ChangeApplied'] | undefined, place?: Pick<Place, 'undoWaits' | 'entry'>): string | undefined {
  const { live, wanted, phase, undo } = applied ?? {};
  if (!applied || live === undefined || wanted === undefined || isOldCount(applied, place)) return undefined;
  const at = lastLook(applied);
  if (wanted === 0) return COUNTED.has(phase) ? (at ? `No pod ran on ${at}` : 'No pod runs now') : undefined;
  const [pods, they, have] = wanted === 1 ? ['pod', 'it', 'has'] : ['pods', 'they', 'have'];
  const values = phase !== 'Undoing' && phase !== 'Undone' ? 'the values' : undo?.onlyMore ? `at least what ${they} had before` : 'the old values again';
  return `${formatCount(live)} of ${formatCount(wanted)} ${pods} ${at ? 'had' : have} ${values}${at ? ` on ${at}` : ''}`;
}

/** An annotation keeps the agent from going on, but takes nothing back. */
export const isHeldUp = ({ over, reason }: Schemas['ChangeApplied']): boolean => !over && reason === 'OptedOut';

const NOTICES: Record<string, string> = {
  MemoryWithNextPod: 'Less memory only with new pods',
  NeedsRestart: 'Only with a restart',
  NoRoom: 'No room on the node',
  Infeasible: 'Never fits on the node',
  ResizeError: 'The node failed to change the pod',
  NodesNotReadable: "The agent can't see how full the nodes are",
  ChangedByOthers: 'Somebody else changed these pods',
  Refused: 'Refused by the cluster',
  NotRunning: 'Not running yet',
  NoAnswer: 'No answer from the node',
  NodeCannotResize: "The node can't change running pods",
  NodeDrained: 'A node is being emptied',
  NodeGone: "The node doesn't exist any more",
  ResizeAskFailed: "The agent couldn't change the pod",
  UndoNeedsRestart: 'Undone only with a restart',
};

/** What a notice is about in a few words; its message has the details. */
export const noticeLabel = ({ reason }: Pick<Schemas['AppliedNotice'], 'reason'>): string | undefined => (Object.hasOwn(NOTICES, reason) ? NOTICES[reason] : undefined);

/** "web-1, web-2 and 5 more pods"; undefined when the agent names none. */
export function noticePods({ pods = [], count = pods.length }: Schemas['AppliedNotice']): string | undefined {
  if (pods.length === 0) return count > 0 ? `${formatCount(count)} ${count === 1 ? 'pod' : 'pods'}` : undefined;
  const more = count - pods.length;
  return more > 0 ? `${pods.join(', ')} and ${formatCount(more)} more` : pods.join(', ');
}

const UNDOING: ReadonlySet<string | undefined> = new Set(['Undoing', 'Undone', 'Superseded']);
/** Nothing was applied, or it doesn't count any more. */
const NOTHING: ReadonlySet<string> = new Set(['proposed', 'withdrawn', 'rejected', 'superseded', 'undone'] satisfies Schemas['ChangePhase'][]);

/** Whether Sartor still asks the agent, although that answered with an error. It stops after a day. */
export const isUndoRepeated = (undo: Schemas['ChangeUndo']): boolean => !!undo.error && !undo.sentAt;

/** Whether somebody already asked to undo it. While Sartor repeats that, asking again changes nothing. */
const undoAsked = ({ undo }: Schemas['ChangeApplied'], partly: boolean): boolean =>
  !!undo && (undo.onlyMore ? !undo.error && !partly : !undo.error || isUndoRepeated(undo));

/** Whether there is something to undo, also what Sartor's own undo has left. The server decides in the end. */
export const isUndoable = ({ applyWith, applied, phase }: Change, entry?: Entry): boolean =>
  applyWith === 'agent' && !!applied && !applied.over && (isPartlyUndone(entry) || (!NOTHING.has(phase) && !UNDOING.has(applied.phase))) && !undoAsked(applied, isPartlyUndone(entry));

/** The stage of a change on its own page, with what the state of the cluster knows about it. */
export function stageOfChange(applied: Schemas['ChangeApplied'], entry?: Entry): Stage {
  const partly = isPartlyUndone(entry);
  return partly && undoAsked(applied, partly) ? stageOf('Undoing') : stageOf(applied.phase, partly);
}

const FOR_NEW_PODS: ReadonlySet<string | undefined> = new Set(['Batches', 'Waiting', 'Watching', 'Done']);

/** Whether new pods get values of this change, so that Git and the cluster differ and a pull request helps. While changes are stopped they don't. */
export function differsFromGit(change: Change, { entry, stopped }: Pick<Place, 'entry' | 'stopped'> = { stopped: false }): boolean {
  if (stopped) return false;
  return entry ? entry.active && (FOR_NEW_PODS.has(entry.phase) || isPartlyUndone(entry)) : isUndoable(change) && FOR_NEW_PODS.has(change.applied?.phase);
}

/** Whether new pods get values, but those of a change before this one. */
export const hasEarlierValues = ({ entry, stopped }: Pick<Place, 'entry' | 'stopped'>): boolean => !stopped && !!entry?.active && ['Checking', 'First', 'Failed'].includes(entry.phase);

/** "app: CPU request 200m, Memory request 512Mi", one for each container. */
export const newPodsTexts = ({ newPods = {} }: Entry): string[] =>
  exactValues({ before: [], written: Object.entries(newPods).map(([name, values]) => ({ name, ...values })) }).map(({ container, values }) => `${container}: ${values.map((v) => `${v.what} ${v.after}`).join(', ')}`);

/** Whether pods get less memory, which no running pod is tried with, and whether nothing else changes. */
export function lessMemory(change: Pick<Schemas['Change'], 'before' | 'written'>): { some: boolean; only: boolean } {
  const values = exactValues(change).flatMap((c) => c.values).filter((v) => v.after !== undefined && v.after !== v.before);
  const less = values.filter((v) => v.what.startsWith('Memory') && parseQuantity(v.after)! < (parseQuantity(v.before) ?? (v.what === 'Memory limit' ? Infinity : 0)));
  return { some: less.length > 0, only: less.length > 0 && less.length === values.length };
}

export const LESS_MEMORY = "Less memory isn't tried first. Each pod gets it when it is replaced.";

/* Pauses and stops */

/** The one that counts for a namespace: a stop is more than a pause. */
export function brakeFor(brakes: Brake[], namespace?: string): Brake | undefined {
  const found = brakes.filter((b) => !b.namespace || b.namespace === namespace);
  return found.find((b) => b.level === 'stop') ?? found[0];
}

export interface BrakeState {
  label: string;
  tone: Tone;
  text: string;
  /** Who has to end it. */
  ends?: 'namespace' | 'cluster' | 'kubectl';
}

/** The one of the namespace itself, and the one for the whole cluster. */
export const brakesOf = (brakes: Brake[], namespace: string): { own?: Brake; whole?: Brake } => ({ own: brakes.find((b) => b.namespace === namespace), whole: brakes.find((b) => !b.namespace) });

/** Whether the agent goes on in a namespace, from what it reported and what it was asked for. */
export function namespaceState(n: Namespace, brakes: Brake[]): BrakeState {
  const brake = brakeFor(brakes, n.name);
  const { own, whole } = brakesOf(brakes, n.name);
  // Ending the one of the namespace changes nothing while the cluster has one that is as strong.
  const ends = whole && !(own?.level === 'stop' && whole.level === 'pause') ? 'cluster' : 'namespace';
  if (n.stoppedInCluster) return { label: 'Stopped in the cluster', tone: 'bad', text: 'Somebody stopped the changes with kubectl. Only that can end it.', ends: 'kubectl' };
  if (brake?.level === 'stop' && !n.stopped) return { label: 'Stops soon', tone: 'bad', text: "The agent hasn't said yet that it stopped.", ends };
  if (n.stopped) return brake?.level === 'stop' ? { label: 'Stopped', tone: 'bad', text: 'New pods start with the values of their workload. Running pods keep what they have.', ends } : { label: 'Goes on soon', tone: 'info', text: "The agent hasn't said yet that it goes on." };
  if (n.pausedByAgent) return { label: 'Paused by the agent', tone: 'warn', text: 'It had to undo several changes. Look at them before you let it go on.', ends };
  if (brake && !n.paused) return { label: 'Pauses soon', tone: 'warn', text: "The agent hasn't said yet that it paused.", ends };
  if (n.paused) return brake ? { label: 'Paused', tone: 'warn', text: 'No more pods get new values. Undoing a change still works, and new pods still get the values of earlier changes.', ends } : { label: 'Goes on soon', tone: 'info', text: "The agent hasn't said yet that it goes on." };
  return { label: 'On', tone: 'good', text: '' };
}

/** Whether the agent hasn't said yet that it did what it was asked for, which only takes seconds while it is connected. */
export const agentIsAsked = ({ canApply, brakes, namespaces }: Applying): boolean =>
  canApply && (brakes.some((b) => !b.sentAt && !b.error) || namespaces.some((n) => namespaceState(n, brakes).label.endsWith('soon')));

/** What the state of a cluster says about a namespace, and about one of its changes. */
export interface Place {
  entry?: Entry;
  /** As the agent reported it: new pods get the values of their workload. */
  stopped: boolean;
  canApply: boolean;
  /** Why an undo doesn't begin now. */
  undoWaits?: 'stopped' | 'cannotApply';
  state: BrakeState;
  brake?: Brake;
}

export function placeOf({ canApply: can, brakes, namespaces }: Applying, namespace: string, change?: string): Place {
  const found = namespaces.find((n) => n.name === namespace);
  const n = found ?? { name: namespace, stopped: false, stoppedInCluster: false, paused: false, pausedByAgent: false, notices: [], changes: [] };
  const brake = brakeFor(brakes, namespace);
  return {
    entry: n.changes.find((c) => c.id === change),
    stopped: n.stopped,
    canApply: can,
    undoWaits: n.stopped || brake?.level === 'stop' ? 'stopped' : can ? undefined : 'cannotApply',
    state: namespaceState(n, brakes),
    brake: n.stoppedInCluster ? undefined : brake,
  };
}

export const UNDO_WAITS: Record<NonNullable<Place['undoWaits']>, string> = {
  stopped: 'The changes are stopped here, so the undo only begins when they go on.',
  cannotApply: "The agent can't apply changes now, so the undo only begins when it can again.",
};

/** What the agent of a cluster knows about its pauses and stops. */
export const brakeNote = ({ sentAt, error }: Brake): string | undefined =>
  error ? `The agent didn't do it: ${sentence(error)}` : sentAt ? undefined : "The agent wasn't told yet. That takes some seconds while it is connected.";

/** Some changes that need a look: the agent gave up on them. */
export const failedIn = ({ namespaces }: Applying): Namespace['changes'] => namespaces.flatMap((n) => n.changes.filter((c) => c.phase === 'Failed'));

/** The command that ends a stop that was made in the cluster. */
export const endStopCommand = (namespace: string): string => `kubectl patch appliedresources applied -n ${namespace} --type merge -p '{"stopped":false}'`;
