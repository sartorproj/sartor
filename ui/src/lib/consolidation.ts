import { formatDistance } from 'date-fns';
import { formatCount, isFiniteNumber, pluralCount, type Tone } from './format';
import { formatMoney } from './pricing';
import type { Schemas } from './v2/client';

export type Blocker = Schemas['ConsolidationBlocker'];
export type BlockedNode = Schemas['ConsolidationNode'];
export type ClusterNodes = Schemas['ClusterConsolidation'];
type Report = Schemas['ConsolidationReport'];
type Saving = Schemas['ConsolidationSaving'];
export type BlockerRef = Schemas['ConsolidationBlockerRef'];
export type ObjectRef = Schemas['ConsolidationObject'];

const known = <T>(names: Record<string, T>, key: string): T | undefined => (Object.hasOwn(names, key) ? names[key] : undefined);

const CODES: Record<Schemas['ConsolidationBlockerCode'], string> = {
  pdbNeverAllows: 'Disruption budget allows no move',
  pdbNotNow: 'Disruption budget allows no move now',
  pdbSyncFailed: 'Disruption budget is broken',
  severalPDBs: 'Several disruption budgets',
  doNotDisrupt: 'Marked “do not disrupt”',
  notSafeToEvict: 'Marked “not safe to evict”',
  localStorage: 'Local storage',
  podWithoutController: 'Pod without a controller',
  customController: 'Pods of an operator',
  systemPod: 'System pod without a disruption budget',
  nodeAnnotation: 'Node is excluded',
  consolidationOff: 'Removing nodes is off',
  onlyEmptyNodes: 'Only empty nodes are removed',
  budgetZero: 'Pool allows no disruption',
  staticPool: 'Pool has a fixed size',
  pinnedToNode: 'Pinned to the node',
  volumeOnNode: 'Volume is bound to the node',
  outdatedAnnotation: 'Annotation without effect',
};

/** What also keeps Sartor from emptying a node, besides what holds it for its autoscaler. */
const DRAIN_CODES: Record<string, string> = {
  notReadable: 'Something can’t be read',
  notManaged: 'No autoscaler would remove it',
  nodeState: 'Node isn’t in use as usual',
  otherNode: 'Another node is cordoned or not ready',
  poolMinimum: 'Pool can’t get smaller',
  tooBusy: 'Too busy for the autoscaler',
  nothingToMove: 'Nothing to move',
  job: 'Pod of a job',
  localVolume: 'Data on the disk of the node',
  gpu: 'Pod uses a GPU',
  podNotReady: 'Pod isn’t ready',
  podLeaving: 'Pod is being deleted',
  toleratesCordon: 'Pod comes back to cordoned nodes',
  agent: 'The agent runs here',
  noRoom: 'No room on other nodes',
  notSure: 'Can’t be judged',
};

export const blockerTitle = (code: string) => known(CODES, code) ?? known(DRAIN_CODES, code) ?? code;

const AUTOSCALERS: Record<Schemas['ConsolidationAutoscaler'], string> = { karpenter: 'Karpenter', clusterAutoscaler: 'Cluster Autoscaler' };

export const autoscalerName = (name: string) => known(AUTOSCALERS, name) ?? name;

const EFFECTS: Record<Schemas['ConsolidationEffect'], { label: string; tone: Tone; hint: string }> = {
  blocks: { label: 'Blocks', tone: 'bad', hint: 'Until somebody changes something' },
  temporary: { label: 'Temporary', tone: 'info', hint: 'Goes by itself' },
  mayBlock: { label: 'May block', tone: 'warn', hint: 'Depends on a setting that can’t be read' },
  none: { label: 'No effect', tone: 'neutral', hint: 'Doesn’t hold the node, although it looks like it should' },
};

export const effectOf = (effect: string) => known(EFFECTS, effect) ?? { label: effect, tone: 'neutral' as const, hint: '' };

const REASONS: Record<Schemas['ConsolidationReason'], string> = {
  recent: 'No amount yet: not a day old',
  otherBlockers: 'Nothing alone: other blockers hold the same nodes',
  noRoom: 'Nothing now: the pods fit nowhere else',
  tooBusy: 'Nothing now: the nodes are too busy for the Cluster Autoscaler',
  poolMinimum: 'Nothing: the pool can’t get smaller',
  temporary: 'No amount: it goes by itself',
  job: 'No amount: the nodes become free when a job is done',
  notSure: 'Not sure: something about the nodes can’t be judged',
  noPrice: 'No price for the nodes',
  noEffect: 'Nothing: it doesn’t block',
};

export const reasonText = (reason: string | undefined) => (reason ? (known(REASONS, reason) ?? `No amount: ${reason}`) : 'No amount');

const OUTCOMES: Record<Schemas['ConsolidationOutcome'], { label: string; tone: Tone }> = {
  removable: { label: 'Could go without its blockers', tone: 'good' },
  goesAnyway: { label: 'Goes by itself', tone: 'info' },
  noRoom: { label: 'Needed: no room elsewhere', tone: 'neutral' },
  tooBusy: { label: 'Too busy', tone: 'neutral' },
  poolMinimum: { label: 'Pool at its minimum', tone: 'neutral' },
  temporary: { label: 'Held for now', tone: 'info' },
  recent: { label: 'Not a day old', tone: 'neutral' },
  job: { label: 'Waits for a job', tone: 'info' },
  notSure: { label: 'Not sure', tone: 'warn' },
  notManaged: { label: 'No autoscaler', tone: 'neutral' },
};

export const outcomeOf = (outcome: string) => known(OUTCOMES, outcome) ?? { label: outcome, tone: 'neutral' as const };

export const EFFECT_FILTERS = [{ value: '', label: 'Any effect' }, ...Object.entries(EFFECTS).map(([value, { label }]) => ({ value, label }))];
export const OUTCOME_FILTERS = [{ value: '', label: 'All nodes' }, ...Object.entries(OUTCOMES).map(([value, { label }]) => ({ value, label }))];
export const AUTOSCALER_FILTERS = [{ value: '', label: 'Any autoscaler' }, ...Object.entries(AUTOSCALERS).map(([value, label]) => ({ value, label }))];

/** The value of a filter as the API takes it; undefined for one that isn't an option. */
export const picked = <T extends string>(options: readonly { value: string }[], value: string | null): T[] | undefined =>
  value && options.some((o) => o.value === value) ? [value as T] : undefined;

/** The nodes that a blocker holds. */
export const blockerNodesPath = ({ cluster, id }: { cluster: string; id: string }) => `/node-blockers/nodes?${new URLSearchParams({ cluster, blocker: id })}`;

/** "PodDisruptionBudget shop/cart" */
export const objectText = ({ kind, namespace, name }: ObjectRef) => `${kind} ${namespace ? `${namespace}/` : ''}${name}`;

/** "a, b and 12 more" */
export function shortList(names: string[], total: number, max = 3): string {
  const shown = names.slice(0, max);
  const more = Math.max(total, names.length) - shown.length;
  return more > 0 ? `${shown.join(', ')} and ${formatCount(more)} more` : shown.join(', ');
}

/** The workloads whose pods can't move, unless the blocker is about just that object. */
export function workloadsText({ object, workloads = [], workloadCount }: Blocker): string | undefined {
  if (workloads.length === 0) return undefined;
  if (workloadCount <= 1 && objectText(workloads[0]) === objectText(object)) return undefined;
  return shortList(workloads.map(objectText), workloadCount);
}

/** What the searched text matched, when none of the names shown has it. */
export function hiddenMatch(b: Blocker, search: string): boolean {
  const wanted = search.trim().toLowerCase();
  return !!wanted && b.workloadCount > (b.workloads?.length ?? 0) && ![b.object, ...(b.related ?? []), ...(b.workloads ?? [])].some((o) => o.name.toLowerCase().includes(wanted));
}

export interface AmountText {
  /** "$294 a month"; undefined when none of the nodes has a price. */
  amount?: string;
  /** "3 nodes, 1 without a price" */
  nodes: string;
}

/** Undefined when no node could go. */
export function savingText({ nodes, withoutPrice, perMonth }: Saving, currency?: string): AmountText | undefined {
  if (!(nodes > 0)) return undefined;
  const count = pluralCount(nodes, 'node');
  if (withoutPrice >= nodes) return { nodes: `${count} without a price` };
  return { amount: `${formatMoney(perMonth, currency)} a month`, nodes: withoutPrice > 0 ? `${count}, ${formatCount(withoutPrice)} without a price` : count };
}

/** What all blockers of these nodes cost, when that is more than this one alone. It overlaps between blockers. */
export function togetherText({ alone, together, currency }: Blocker): string | undefined {
  if (!(together.nodes > alone.nodes)) return undefined;
  const text = savingText(together, currency);
  return text && `With the other blockers of its nodes: ${[text.amount, text.nodes].filter(Boolean).join(', ')}`;
}

/** "3 of 12 nodes blocked", from the same totals that the page of the blockers shows. */
export function blockedText({ totals: { blocked, nodes } }: Report): string {
  if (nodes === 0) return 'No nodes';
  return blocked === 0 ? `None of ${pluralCount(nodes, 'node')} blocked` : `${formatCount(blocked)} of ${pluralCount(nodes, 'node')} blocked`;
}

export const notSureNodes = ({ totals }: Report): number => totals.outcomes.notSure ?? 0;

export interface CurrencyTotal extends Saving {
  key: string;
  currency?: string;
  clusters: string[];
  /** Nodes that nobody can say it for. */
  notSure: number;
}

/**
 * What could go in all clusters. Amounts in different currencies aren't added. Prices without a currency are the own ones
 * of the server's Atelier, which are the same for every cluster.
 */
export function totalsByCurrency(items: ClusterNodes[]): CurrencyTotal[] {
  const totals = new Map<string, CurrencyTotal>();
  for (const { cluster, report } of items) {
    if (!report?.autoscalers.length) continue;
    const { currency } = report.pricing;
    const { removable: r } = report.totals;
    const key = currency ?? '';
    const before = totals.get(key) ?? { key, currency, clusters: [], notSure: 0, nodes: 0, withoutPrice: 0, perMonth: 0 };
    totals.set(key, { ...before, clusters: [...before.clusters, cluster], notSure: before.notSure + notSureNodes(report), nodes: before.nodes + r.nodes, withoutPrice: before.withoutPrice + r.withoutPrice, perMonth: before.perMonth + r.perMonth });
  }
  return [...totals.values()].sort((a, b) => b.clusters.length - a.clusters.length || a.key.localeCompare(b.key));
}

const STATES: Record<Schemas['ConsolidationState'], { label: string; tone: Tone; text: string }> = {
  ready: { label: 'Up to date', tone: 'good', text: '' },
  pending: { label: 'First check is running', tone: 'info', text: 'The report comes by itself.' },
  off: { label: 'Off', tone: 'neutral', text: 'The agent doesn’t collect the nodes. Turn that on for it, or update it.' },
  noPermission: { label: 'Permission missing', tone: 'warn', text: 'The agent may not list the nodes or pods.' },
  failed: { label: 'Failed', tone: 'bad', text: 'The last check failed.' },
  disconnected: { label: 'Agent disconnected', tone: 'bad', text: 'Nothing new comes until the agent is back.' },
  noAgent: { label: 'No agent', tone: 'neutral', text: 'Only an agent can collect the nodes and what holds them.' },
};

export interface ClusterNote {
  /** All clusters that the same is true for. */
  clusters: string[];
  label: string;
  tone: Tone;
  texts: string[];
  /** The age of the report that is shown although the state isn't ready. */
  reportAge?: string;
}

const PRICES: Record<Report['pricing']['source'], string> = { own: 'Prices of the Atelier', openCost: 'Prices from OpenCost', list: 'List prices without discounts' };

/** "List prices without discounts of Dec 24, 2026" */
export function pricesText({ source, asOf, note }: Report['pricing']): string {
  const day = new Date(asOf ?? '');
  const date = Number.isNaN(day.getTime()) ? asOf : day.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric', timeZone: 'UTC' });
  return [`${known(PRICES, source) ?? 'Prices from the Sartor server'}${date ? ` of ${date}` : ''}`, note].filter(Boolean).join('. ');
}

export function age(at: string | undefined, now: number): string | undefined {
  const time = Date.parse(at ?? '');
  return isFiniteNumber(time) ? formatDistance(time, now, { addSuffix: true }) : undefined;
}

/** What to know about each cluster before believing its numbers; nothing for one where all is well. */
export function clusterNotes(items: ClusterNodes[], now: number): ClusterNote[] {
  const notes = new Map<string, ClusterNote>();
  for (const note of items.flatMap((item) => clusterNote(item, now))) {
    const key = JSON.stringify([note.label, note.texts, note.reportAge]);
    notes.set(key, { ...note, clusters: [...(notes.get(key)?.clusters ?? []), ...note.clusters] });
  }
  const rank = (n: ClusterNote) => (n.reportAge ? 0 : ['bad', 'warn', 'info', 'neutral'].indexOf(n.tone) + 1);
  return [...notes.values()].sort((a, b) => rank(a) - rank(b));
}

function clusterNote({ cluster, state, message, report }: ClusterNodes, now: number): ClusterNote[] {
  const shown = known(STATES, state) ?? { label: state, tone: 'neutral' as const, text: '' };
  const incomplete = report && (report.partial || !!report.missing?.length);
  const texts = [
    state !== 'ready' && (message || shown.text),
    report?.autoscalers.length === 0 && 'Neither Karpenter nor the Cluster Autoscaler runs here, so nothing removes nodes, and there are no amounts.',
    report?.missing?.length && !report.notes?.some((n) => report.missing!.every((kind) => n.includes(kind))) && `The agent couldn’t read: ${report.missing.join(', ')}.`,
    incomplete && !report.missing?.length && !report.notes?.length && 'The report isn’t complete.',
    ...(report?.notes ?? []),
  ].filter((t): t is string => !!t);
  if (state === 'ready') {
    if (texts.length === 0) return [];
    return [{ clusters: [cluster], label: incomplete ? 'Not complete' : report?.autoscalers.length === 0 ? 'No autoscaler' : 'Note', tone: incomplete ? 'warn' : 'neutral', texts }];
  }
  return [{ clusters: [cluster], label: shown.label, tone: shown.tone, texts, reportAge: age(report?.collectedAt, now) }];
}

export interface Emptiness {
  kind: 'empty' | 'partial' | 'off' | 'notRecorded';
  title: string;
  text: string;
}

/** What it means that there are no blockers, which is only good news where something was checked. */
export function whyNoBlockers(items: ClusterNodes[]): Emptiness {
  if (items.length === 0) return { kind: 'empty', title: 'No clusters yet', text: 'Node blockers are shown for clusters with an agent.' };
  const checked = items.filter((i) => i.report);
  if (checked.length === 0) {
    if (items.some((i) => i.state === 'pending')) return { kind: 'empty', title: 'The first check is running', text: 'This page shows the report as soon as it is there.' };
    return items.every((i) => i.state === 'off' || i.state === 'noAgent')
      ? { kind: 'off', title: 'The nodes aren’t checked', text: 'So nothing is known about what holds them. The notes above say what is needed.' }
      : { kind: 'notRecorded', title: 'There is no report yet', text: 'So nothing is known about what holds the nodes. The notes above say why.' };
  }
  const managed = checked.filter((i) => i.report!.autoscalers.length > 0);
  if (managed.length === 0) return { kind: 'off', title: 'Nothing removes nodes here', text: 'Blockers only matter where Karpenter or the Cluster Autoscaler runs.' };
  const sure = managed.filter((i) => i.state === 'ready' && !i.report!.partial && !i.report!.missing?.length);
  if (sure.length === items.length) return { kind: 'empty', title: 'Nothing holds the nodes', text: 'The autoscalers can remove every node whose pods fit elsewhere.' };
  return {
    kind: 'partial',
    title: 'No blockers found',
    text: sure.length > 0 ? `That is only certain for ${sure.map((i) => i.cluster).join(', ')}. The notes above say what is missing for the others.` : 'That isn’t certain. The notes above say what is missing.',
  };
}

export const percentText = (share: number) => (isFiniteNumber(share) ? `${Math.round(share * 100)}%` : '?');

const NO_PRICE: Record<string, string> = { spot: 'Spot, no fixed price', unknown: 'Unknown', perPod: 'Billed per pod' };

export const noPriceText = (reason: string | undefined) => known(NO_PRICE, reason ?? 'unknown') ?? NO_PRICE.unknown;
