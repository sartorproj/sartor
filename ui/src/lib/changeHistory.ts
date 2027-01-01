import { asList, asRecord, type Tailoring } from './api';
import { changeRequestLabel } from './fleet';
import { isFiniteNumber, type Tone } from './format';
import { oomValue, parseSignals, throttlingValue } from './provisioning';
import { formatResource, formatResourceChange, memoryUnitFor, parseResource, signedTotal, type Resource } from './resourceUnits';
import { averagePods, formatRunningTime } from './runningTime';
import { FIELDS, RESOURCE_LABELS, windowText, type ResourceField } from './tailoringDetail';
import { targetView, type TargetView } from './scalingTargets';
import type { Schemas } from './v2/client';
import { phaseLabel } from './verification';

export interface ChangedValue {
  field: ResourceField;
  label: string;
  before: string;
  written: string;
  change: string;
  tone: Tone;
}

/** What happened to the workload after the merge. */
export interface ChangeVerificationView {
  label: string;
  tone: Tone;
  message?: string;
  /** OOM kills and throttling before the merge and since the rollout; empty until both periods were read. */
  evidence: Array<{ container: string; signals: Array<{ label: string; before: string; after: string }> }>;
  /** "7 days"; undefined when the server does not say. */
  baselinePeriod?: string;
}

/** The scaling targets that a change converts. */
export interface ChangedTargets {
  path?: string;
  targets: TargetView[];
  liveAt?: Date;
}

/** What a change does to the forecast trigger of a ScaledObject. */
export interface ChangedTrigger {
  scaledObject: string;
  action: Schemas['ChangeTrigger']['action'];
  url?: string;
  fallbackReplicas?: number;
  result?: Schemas['ChangeTrigger']['result'];
  appliedAt?: Date;
}

export interface ChangeView {
  key: string;
  /** For the page of the change; undefined when the server has none. */
  id?: string;
  /** "PR #12", or "MR !12" on GitLab; says so when there is none yet. */
  title: string;
  /** Only of a change that the agent applies without Git, which has no pull request with a `state`. */
  phase?: string;
  url?: string;
  /** "Deployment apps/example-api" when it changed another workload than the Tailoring targets now. */
  otherTarget?: string;
  /** open, merged or closed; other values as sent. */
  state: string;
  createdAt?: Date;
  mergedAt?: Date;
  /** When an analysis first saw the written values live. */
  rolledOutAt?: Date;
  commit?: string;
  containers: Array<{ name: string; values: ChangedValue[] }>;
  scaling?: ChangedTargets;
  trigger?: ChangedTrigger;
  /** "−1.5 cores CPU · −0.75 GiB memory requested at 3 pods"; undefined when nothing can be compared. */
  total?: string;
  /** Undefined before the merge and on servers that do not check. */
  verification?: ChangeVerificationView;
}

function text(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim() ? value.trim() : undefined;
}

function date(value: unknown): Date | undefined {
  const ms = Date.parse(text(value) ?? '');
  return Number.isNaN(ms) ? undefined : new Date(ms);
}

/** Only web links become links; the value comes from a custom resource. */
export function webUrl(value: unknown): string | undefined {
  const url = text(value);
  return url && /^https?:\/\//i.test(url) ? url : undefined;
}

type Quantities = Partial<Record<ResourceField, number>>;

function quantities(raw: unknown): Quantities {
  const r = asRecord(raw);
  const out: Quantities = {};
  for (const field of Object.keys(FIELDS) as ResourceField[]) {
    const { resource, kind } = FIELDS[field];
    const value = asRecord(r[kind === 'request' ? 'requests' : 'limits'])[resource];
    const parsed = typeof value === 'string' || typeof value === 'number' ? parseResource(String(value)) : undefined;
    if (parsed !== undefined) out[field] = parsed;
  }
  return out;
}

function byContainer(raw: unknown): Map<string, Quantities> {
  return new Map(asList(raw).map((c) => [text(asRecord(c).name) ?? '', quantities(c)]));
}

function changedValue(field: ResourceField, before: number | undefined, written: number): ChangedValue {
  const { resource, label } = FIELDS[field];
  const unit = resource === 'memory' ? memoryUnitFor(before, written) : undefined;
  const value = { field, label, before: before === undefined ? 'none set' : formatResource(resource, before, unit), written: formatResource(resource, written, unit) };
  if (before === undefined) return { ...value, change: 'new', tone: 'warn' };
  const delta = written - before;
  if (Math.abs(delta) < (resource === 'cpu' ? 0.0005 : 1)) return { ...value, change: 'no change', tone: 'neutral' };
  return { ...value, change: formatResourceChange(resource, delta, unit), tone: delta < 0 ? 'good' : 'warn' };
}

function totalText(before: Map<string, Quantities>, written: Map<string, Quantities>, replicas: number | undefined, podSecondsPerDay: number | undefined): string | undefined {
  const parts: string[] = [];
  for (const [resource, field] of [['cpu', 'cpuRequest'], ['memory', 'memoryRequest']] as [Resource, ResourceField][]) {
    let perPod = 0;
    for (const [name, values] of written) {
      const from = before.get(name)?.[field];
      const to = values[field];
      if (from !== undefined && to !== undefined) perPod += to - from;
    }
    const delta = perPod * (podSecondsPerDay === undefined ? (replicas ?? 1) : averagePods(podSecondsPerDay));
    if (Math.abs(podSecondsPerDay ? perPod : delta) < (resource === 'cpu' ? 0.0005 : 1)) continue;
    parts.push(`${RESOURCE_LABELS[resource]} ${signedTotal(resource, delta)}`);
  }
  if (parts.length === 0) return undefined;
  if (podSecondsPerDay !== undefined) return `${parts.join(' · ')} requested on average, running ${formatRunningTime(podSecondsPerDay)} a day`;
  return `${parts.join(' · ')} requested ${replicas === undefined ? 'per pod' : `at ${replicas} ${replicas === 1 ? 'pod' : 'pods'}`}`;
}

function byName(raw: unknown): Map<string, unknown> {
  return new Map(asList(raw).map((s) => [text(asRecord(s).name) ?? '', s]));
}

function verificationView(change: Record<string, unknown>, written: Iterable<string>): ChangeVerificationView | undefined {
  const v = asRecord(change.verification);
  const phase = text(v.phase);
  if (!phase) return undefined;
  const before = byName(change.baseline);
  const after = byName(v.after);
  return {
    ...phaseLabel(phase),
    message: text(v.message),
    evidence:
      after.size === 0
        ? []
        : [...new Set([...written, ...before.keys(), ...after.keys()])].map((container) => {
            const b = parseSignals(container, before.get(container));
            const a = parseSignals(container, after.get(container));
            return {
              container,
              signals: [
                { label: 'OOM kills', before: oomValue(b).text, after: oomValue(a).text },
                { label: 'CPU throttling', before: throttlingValue(b).text, after: throttlingValue(a).text },
              ],
            };
          }),
    baselinePeriod: windowText(text(change.baselineWindow))?.replace(/^last /, ''),
  };
}

function changedTargets(raw: unknown): ChangedTargets | undefined {
  const a = asRecord(raw);
  const targets = asList(a.targets).filter((t) => {
    const { autoscaler, before, resource } = asRecord(t);
    return text(asRecord(autoscaler).kind) && before && typeof before === 'object' && (resource === 'cpu' || resource === 'memory');
  }) as Schemas['AutoscalingTarget'][];
  return targets.length === 0 ? undefined : { path: text(a.path), targets: targets.map(targetView), liveAt: date(a.liveAt) };
}

const TRIGGER_ACTIONS = new Set<string>(['added', 'updated', 'removed']);
const TRIGGER_RESULTS = new Set<string>(['notApplied', 'applied', 'read', 'notRead']);

function changedTrigger(raw: unknown): ChangedTrigger | undefined {
  const t = asRecord(raw);
  const scaledObject = text(t.scaledObject);
  const action = text(t.action);
  if (!scaledObject || !action || !TRIGGER_ACTIONS.has(action)) return undefined;
  const result = text(t.result);
  return {
    scaledObject,
    action: action as ChangedTrigger['action'],
    url: text(t.url),
    fallbackReplicas: isFiniteNumber(t.fallbackReplicas) ? t.fallbackReplicas : undefined,
    result: result && TRIGGER_RESULTS.has(result) ? (result as ChangedTrigger['result']) : undefined,
    appliedAt: date(t.appliedAt),
  };
}

/** What the change does, whether or not it was merged. */
export function triggerSummary(t: ChangedTrigger): string {
  if (t.action === 'added') return `Add the forecast trigger to ${t.scaledObject}`;
  if (t.action === 'removed') return `Take the forecast trigger out of ${t.scaledObject}`;
  return `Update the forecast trigger in ${t.scaledObject}`;
}

export function triggerResultView(t: ChangedTrigger): { label: string; tone: Tone } | undefined {
  switch (t.result) {
    case 'notApplied':
      return { label: 'Merged, not applied in the cluster yet', tone: 'info' };
    case 'applied':
      return { label: t.action === 'removed' ? 'Removed from the cluster' : 'In the cluster', tone: t.action === 'removed' ? 'good' : 'info' };
    case 'read':
      return { label: 'Read by KEDA', tone: 'good' };
    case 'notRead':
      return { label: 'Not read by KEDA', tone: 'warn' };
    default:
      return undefined;
  }
}

/** The phases of a change speak of new values for the pods, which one with only the trigger doesn't have. */
export function triggerPhaseHint(t: ChangedTrigger, phase: string): string | undefined {
  if (phase !== 'merged' && phase !== 'rolledOut') return undefined;
  return triggerResultView(t)?.label ?? (phase === 'merged' ? "The ScaledObject in the cluster doesn't have the change yet" : 'The ScaledObject has the change');
}

type HistoryOf = Pick<Tailoring, 'status'> & Partial<Pick<Tailoring, 'metadata' | 'spec'>>;

/** Undefined for the current target, and for records that don't say what they changed. */
function otherTarget(raw: unknown, tailoring: HistoryOf): string | undefined {
  const [then, now] = [asRecord(raw), asRecord(tailoring.spec?.target)];
  const [kind, name, cluster] = [text(then.kind), text(then.name), text(then.cluster)];
  if (!kind || !name) return undefined;
  const namespace = text(then.namespace);
  const same =
    kind === text(now.kind) &&
    name === text(now.name) &&
    cluster === text(now.cluster) &&
    namespace === (text(now.namespace) ?? tailoring.metadata?.namespace);
  return same ? undefined : `${kind} ${namespace ? `${namespace}/` : ''}${name}${cluster ? ` in ${cluster}` : ''}`;
}

/** status.changes, newest first; empty on servers that keep no records. */
export function changeHistory(tailoring: HistoryOf): ChangeView[] {
  return asList(asRecord(tailoring.status).changes)
    .filter((c) => c && typeof c === 'object' && !Array.isArray(c))
    .map((raw, i) => {
      const r = asRecord(raw);
      const before = byContainer(r.before);
      const written = byContainer(r.written);
      const number = isFiniteNumber(r.prNumber) ? r.prNumber : undefined;
      const replicas = isFiniteNumber(r.replicas) && r.replicas > 0 ? r.replicas : undefined;
      const podSecondsPerDay = isFiniteNumber(r.podSecondsPerDay) && r.podSecondsPerDay >= 0 ? r.podSecondsPerDay : undefined;
      return {
        key: `${number ?? ''}-${i}`,
        id: text(r.id),
        title: r.applyWith === 'agent' ? 'Without Git' : number === undefined && text(r.phase) ? 'No pull request' : changeRequestLabel({ provider: text(r.provider) ?? '', number: number ?? 0 }),
        phase: r.applyWith === 'agent' ? text(r.phase) : undefined,
        url: webUrl(r.prUrl),
        otherTarget: otherTarget(r.target, tailoring),
        state: text(r.state) ?? 'unknown',
        createdAt: date(r.createdAt),
        mergedAt: date(r.mergedAt),
        rolledOutAt: date(r.rolledOutAt),
        commit: text(r.mergeCommitSHA)?.slice(0, 7),
        containers: [...written].map(([name, values]) => ({
          name,
          values: (Object.keys(FIELDS) as ResourceField[]).flatMap((field) => (values[field] === undefined ? [] : [changedValue(field, before.get(name)?.[field], values[field])])),
        })),
        scaling: changedTargets(r.autoscaling),
        trigger: changedTrigger(r.trigger),
        total: totalText(before, written, replicas, podSecondsPerDay),
        verification: verificationView(r, written.keys()),
      };
    });
}
