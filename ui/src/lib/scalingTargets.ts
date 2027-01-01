import { DASH, isFiniteNumber } from './format';
import { formatResource, GIB, parseResource, signedTotal, type Resource } from './resourceUnits';
import { FIELDS, type ContainerResources, type ResourceField } from './tailoringDetail';
import { formatMoney } from './pricing';
import type { Schemas } from './v2/client';

type Autoscaling = Schemas['Autoscaling'];
type Target = Schemas['AutoscalingTarget'];

export const isConvertible = (a: Autoscaling | undefined): boolean => a?.targets.some((t) => t.state === 'convertible') === true;

export const CONVERTIBLE_LABEL = 'Convertible target';

const STATES: Record<Target['state'], { label: string; tone: 'good' | 'info' | 'neutral' }> = {
  converted: { label: 'In the recommendation', tone: 'good' },
  convertible: { label: 'Can be converted', tone: 'good' },
  notConvertible: { label: 'Can’t be converted', tone: 'neutral' },
  waiting: { label: 'Not known yet', tone: 'info' },
  fixed: { label: 'Fixed value already', tone: 'neutral' },
};

/** For a reason without a message. The message is better, because it names what is in the way. */
const REASONS: Record<string, string> = {
  ContainerWithoutRequest: 'A container has no request, so the percentage has no clear meaning.',
  VPAActive: 'A VPA changes the requests of this workload.',
  SeveralAutoscalers: 'More than one autoscaler scales this workload.',
  OwnedByOtherTool: 'Another tool creates this autoscaler and would undo the change.',
  NotLowered: 'Converting wouldn’t lower the request.',
  LimitTooLow: 'A limit or guardrail leaves too little room for a fixed value.',
  FixedReplicas: 'The autoscaler can’t change the number of pods.',
  UnsupportedKind: 'An autoscaler can’t change the number of pods of this workload.',
  MetricsOnly: 'This needs an agent in the cluster. The metrics alone don’t say enough about the autoscaler.',
  AutoscalerNotInGit: 'Sartor doesn’t know where Git has this target. The settings of the file in Git can name the place.',
  PercentageOnly: 'The Helm chart only takes a percentage.',
  ListNotInFile: 'The file in Git doesn’t have the list of targets.',
  OldAPIVersion: 'The autoscaler has an API version in Git that knows no fixed values.',
  SharedFile: 'Other workloads get their target from the same place in Git.',
  NotEditable: 'Sartor can’t change the place in Git that has this target.',
  GitDiffersFromCluster: 'Git has another target than the cluster.',
  GitUnavailable: 'Git can’t be read right now.',
  RolloutInProgress: 'A rollout is in progress.',
  Paused: 'The autoscaler is paused.',
  NoRunningPods: 'There are no running pods.',
  RequestNotConfirmed: 'The numbers of the autoscaler don’t confirm yet which request the percentage refers to.',
};

export interface TargetView {
  key: string;
  resource: Resource;
  autoscaler: string;
  container?: string;
  before: string;
  /** What the percentage refers to. */
  base?: string;
  after?: string;
  state: { label: string; tone: 'good' | 'info' | 'neutral' };
  reason?: string;
}

export interface ConversionRow {
  key: string;
  container: string;
  label: string;
  current: string;
  recommended: string;
  converted: string;
}

export interface ConversionSaving {
  resource: Resource;
  /** Changes of the requests, so less is negative. */
  converted: string;
  lower: boolean;
  recommended?: string;
  /** How much more is requested than with the recommendation; undefined when it isn't more. */
  extra?: string;
}

export interface ScalingTargetsView {
  targets: TargetView[];
  values: ConversionRow[];
  savings: ConversionSaving[];
  /** Per month, for CPU and memory together. */
  cost?: { converted: string; recommended?: string; extra?: string };
  replicas?: number;
  /** What applies of the conversion, when there is something to say. */
  note?: string;
}

const KINDS: Record<string, string> = { HorizontalPodAutoscaler: 'HPA', ScaledObject: 'KEDA ScaledObject' };

function quantity(resource: Resource, text: string): string {
  return formatResource(resource, parseResource(text)) || text;
}

function targetValue({ averageUtilization, averageValue }: Schemas['AutoscalingTargetValue'], resource: Resource): string | undefined {
  if (averageUtilization !== undefined) return `${averageUtilization}%`;
  return averageValue && `${quantity(resource, averageValue)} per pod`;
}

/** The API also has the fixed value of targets that keep their percentage. */
const WITH_AFTER = new Set<string>(['convertible', 'converted'] satisfies Target['state'][]);

function stateOf(t: Target): TargetView['state'] {
  if (t.state === 'notConvertible' && t.reason === 'NotLowered') return { label: 'No need to convert', tone: 'neutral' };
  return Object.hasOwn(STATES, t.state) ? STATES[t.state] : { label: t.state, tone: 'neutral' };
}

export function targetView(t: Target, index: number): TargetView {
  const known = t.reason !== undefined && Object.hasOwn(REASONS, t.reason) ? REASONS[t.reason] : undefined;
  const value = (v: Schemas['AutoscalingTargetValue']) => {
    const text = targetValue(v, t.resource);
    return text && t.container ? text.replace(/ per pod$/, ' per container') : text;
  };
  return {
    key: String(index),
    resource: t.resource,
    autoscaler: `${Object.hasOwn(KINDS, t.autoscaler.kind) ? KINDS[t.autoscaler.kind] : t.autoscaler.kind} ${t.autoscaler.name}`,
    container: t.container,
    before: value(t.before) ?? 'Not known',
    base: t.before.averageUtilization !== undefined && t.requestBase ? `of ${quantity(t.resource, t.requestBase)}` : undefined,
    after: t.after && WITH_AFTER.has(t.state) ? value(t.after) : undefined,
    state: stateOf(t),
    reason: t.message ?? known ?? t.reason,
  };
}

function conversionRows(converted: Autoscaling['containers'], containers: ContainerResources[]): ConversionRow[] {
  return (converted ?? []).flatMap(({ name, recommended }) => {
    const now = containers.find((c) => c.name === name);
    return (Object.keys(FIELDS) as ResourceField[]).flatMap((field) => {
      const { resource, kind, label } = FIELDS[field];
      const text = recommended[kind === 'request' ? 'requests' : 'limits']?.[resource];
      if (!text) return [];
      const show = (v: number | undefined) => (now ? formatResource(resource, v) || 'Not set' : DASH);
      return [{ key: `${name}/${field}`, container: name, label, current: show(now?.current[field]), recommended: show(now?.recommended[field]), converted: quantity(resource, text) }];
    });
  });
}

/** Sums of many workloads can differ in the last digits. */
export const savesLess = (converted: number, recommended: number) => recommended - converted > 1e-6;

/** The API counts what is saved, the page shows how the requests change. */
function change(resource: Resource, saved: number): string {
  return saved === 0 ? 'no change' : signedTotal(resource, -saved * (resource === 'memory' ? GIB : 1));
}

function savingsOf(a: Autoscaling, normal: Schemas['WorkloadSavings'] | undefined): ConversionSaving[] {
  const out: ConversionSaving[] = [];
  const add = (resource: Resource, converted: number | undefined, recommended: number | undefined) => {
    if (!isFiniteNumber(converted)) return;
    const normally = normal?.included && isFiniteNumber(recommended) ? recommended : undefined;
    out.push({
      resource,
      converted: change(resource, converted),
      lower: converted > 0,
      recommended: normally === undefined ? undefined : change(resource, normally),
      extra: normally !== undefined && savesLess(converted, normally) ? change(resource, converted - normally) : undefined,
    });
  };
  add('cpu', a.savings?.cpuCores, normal?.cpu?.netCores);
  add('memory', a.savings?.memoryGiB, normal?.memory?.netGiB);
  return out;
}

function costOf(a: Autoscaling, normal: Schemas['WorkloadSavings'] | undefined, currency?: string): ScalingTargetsView['cost'] {
  const cost = a.savings?.cost;
  if (!cost) return undefined;
  const recommended = normal?.included ? normal.cost?.netPerMonth : undefined;
  return {
    converted: formatMoney(cost.netPerMonth, currency),
    recommended: recommended === undefined ? undefined : formatMoney(recommended, currency),
    extra: recommended !== undefined && savesLess(cost.netPerMonth, recommended) ? `+${formatMoney(recommended - cost.netPerMonth, currency)}` : undefined,
  };
}

function noteOf(a: Autoscaling): string | undefined {
  if (a.message) return a.message;
  if (a.targets.some((t) => t.state === 'converted')) return 'The recommendation and its savings include the converted targets. A pull request changes them together with the requests.';
  if (a.utilizationTargets === 'keep' && isConvertible(a)) return 'This is what converting would allow. Percentages stay as they are until a policy or an override turns converting on.';
  return undefined;
}

/** What the API says about converting percentage targets; undefined when nothing scales the workload on CPU or memory. */
export function scalingTargetsView(w: Pick<Schemas['WorkloadDetail'], 'autoscaling' | 'savings' | 'pricing'>, containers: ContainerResources[]): ScalingTargetsView | undefined {
  const a = w.autoscaling;
  if (!a || a.targets.length === 0) return undefined;
  return {
    targets: a.targets.map(targetView),
    values: conversionRows(a.containers, containers),
    savings: savingsOf(a, w.savings),
    cost: costOf(a, w.savings, w.pricing?.currency),
    replicas: a.savings?.replicas,
    note: noteOf(a),
  };
}
