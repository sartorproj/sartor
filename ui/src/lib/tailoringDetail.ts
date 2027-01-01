import { formatDistance } from 'date-fns';
import type {
  ContainerExplanation,
  ControllerRef,
  ExplanationBasis,
  ExplanationStep,
  ExplanationValue,
  FitProfile,
  RecommendationExplanation,
  ResourceFit,
  Tailoring,
  ValueDerivation,
} from './api';
import { asRecord } from './api';
import { isFiniteNumber, type Tone } from './format';
import {
  formatCpu,
  formatMemoryBytes,
  formatPercentChange,
  formatRatio,
  formatResource,
  formatResourceChange,
  formatTotal,
  memoryUnitFor,
  parseResource,
  signedTotal,
  MIB,
  type MemoryUnit,
  type Resource,
} from './resourceUnits';
import {
  conflictText,
  formatReplicaBounds,
  normalizeAutoscalers,
  normalizeConditions,
  normalizeScaling,
  parseAutoscalerRef,
  replicaSourceLabel,
  scalingConflicts,
  scalingPointShift,
  type ScalingPointShift,
  shortKind,
  type ResourceScalingView,
  type ScalingSummaryView,
} from './scaling';
import { averagePods, averagePodsText, formatRunningTime, type JobTime } from './runningTime';

export const RESOURCES: readonly Resource[] = ['cpu', 'memory'];
export const RESOURCE_LABELS: Record<Resource, string> = { cpu: 'CPU', memory: 'Memory' };

export const NEWER_SERVER_NOTE = 'This requires a newer Sartor server.';

export type ResourceField = 'cpuRequest' | 'cpuLimit' | 'memoryRequest' | 'memoryLimit';

export const FIELDS: Record<ResourceField, { resource: Resource; kind: 'request' | 'limit'; label: string }> = {
  cpuRequest: { resource: 'cpu', kind: 'request', label: 'CPU request' },
  cpuLimit: { resource: 'cpu', kind: 'limit', label: 'CPU limit' },
  memoryRequest: { resource: 'memory', kind: 'request', label: 'Memory request' },
  memoryLimit: { resource: 'memory', kind: 'limit', label: 'Memory limit' },
};
const FIELD_ORDER: ResourceField[] = ['cpuRequest', 'cpuLimit', 'memoryRequest', 'memoryLimit'];

type Values = Partial<Record<ResourceField, number>>;

/** One analysed container in base units (cores, bytes). */
export interface ContainerResources {
  name: string;
  current: Values;
  recommended: Values;
  p95: Partial<Record<Resource, number>>;
  p99: Partial<Record<Resource, number>>;
}

type AnalysisContainer = NonNullable<NonNullable<Tailoring['status']['lastAnalysis']>['containers']>[number];

function values(req: AnalysisContainer['current']): Values {
  const out: Values = {};
  const set = (field: ResourceField, raw: string | undefined) => {
    const v = parseResource(raw);
    if (v !== undefined) out[field] = v;
  };
  set('cpuRequest', req?.requests?.cpu);
  set('cpuLimit', req?.limits?.cpu);
  set('memoryRequest', req?.requests?.memory);
  set('memoryLimit', req?.limits?.memory);
  return out;
}

export function containerResources(tailoring: Pick<Tailoring, 'status'>): ContainerResources[] {
  const containers = tailoring.status.lastAnalysis?.containers ?? [];
  return containers.map((c) => {
    const p95: ContainerResources['p95'] = {};
    const p99: ContainerResources['p99'] = {};
    const cpu95 = parseResource(c.p95CPU);
    const cpu99 = parseResource(c.p99CPU);
    const mem95 = parseResource(c.p95Memory);
    const mem99 = parseResource(c.p99Memory);
    if (cpu95 !== undefined) p95.cpu = cpu95;
    if (cpu99 !== undefined) p99.cpu = cpu99;
    if (mem95 !== undefined) p95.memory = mem95;
    if (mem99 !== undefined) p99.memory = mem99;
    return { name: c.name, current: values(c.current), recommended: values(c.recommended), p95, p99 };
  });
}

/** The sum over containers, i.e. per pod, and how many containers had a value. */
export function podTotal(containers: ContainerResources[], field: ResourceField, side: 'current' | 'recommended') {
  let value: number | undefined;
  let set = 0;
  for (const c of containers) {
    const v = c[side][field];
    if (v !== undefined) {
      value = (value ?? 0) + v;
      set++;
    }
  }
  return { value, set, of: containers.length };
}

/* ------------------------------------------------------------------ */
/* Autoscalers                                                         */
/* ------------------------------------------------------------------ */

export interface HorizontalScaler {
  kind: 'HPA' | 'KEDA';
  name?: string;
  min?: number;
  max?: number;
  /** cpu / memory Utilization targets, percent when known. */
  targets: Array<{ resource: string; percent?: number }>;
  /** Other metrics or trigger types, e.g. "External", "prometheus". */
  other: string[];
}

export interface JobContext extends JobTime {
  /** "last 7 days". */
  window?: string;
  /** "2 days ago", when the runs suggest that the job is newer than the window. */
  recentStart?: string;
}

export interface AutoscalerContext {
  horizontal: HorizontalScaler[];
  vpa: Array<{ name?: string; updateMode?: string }>;
  replicas?: { min?: number; typical?: number; max?: number; source?: string };
  /** status.scaling was reported (it carries the replica counts and sizing). */
  scalingReported: boolean;
  /** The server reports autoscalers (status.autoscalers or status.scaling); older ones do not. */
  reported: boolean;
  scaling?: ScalingSummaryView;
  /** Set for a job, whose pods run to completion and are not counted in replicas. */
  job?: JobContext;
  conflicts: string[];
  shift?: ScalingPointShift;
}

/** With this many runs or more, there may be earlier ones that the server left out. */
const ALL_RUNS_KNOWN = 10;

function jobContext(raw: unknown): JobContext | undefined {
  const analysis = asRecord(raw);
  const seconds = analysis.podSecondsPerDay;
  const podSecondsPerDay = isFiniteNumber(seconds) && seconds >= 0 ? seconds : undefined;
  if (podSecondsPerDay === undefined && !analysis.runs) return undefined;
  const window = String(analysis.analysisWindow ?? '');
  const runs = asRecord(analysis.runs);
  const [end, from] = [analysis.timestamp, runs.from].map((t) => Date.parse(String(t ?? '')));
  const measured = end - from;
  const recent = measured >= 0 && isFiniteNumber(runs.considered) && runs.considered < ALL_RUNS_KNOWN && measured < (windowMinutes(window) * 60_000) / 2;
  return { podSecondsPerDay, window: windowText(window), recentStart: recent ? formatDistance(from, end, { addSuffix: true }) : undefined };
}

export function autoscalerContext(status: Partial<Tailoring['status']> | undefined): AutoscalerContext {
  const s = asRecord(status);
  const detected = normalizeAutoscalers(s.autoscalers).filter((a) => a.kind);
  const scaling = normalizeScaling(s.scaling);
  const conditions = normalizeConditions(s.conditions);
  const horizontal: HorizontalScaler[] = [];
  const vpa: AutoscalerContext['vpa'] = [];
  const kedaOwners = new Set(detected.filter((a) => a.kind === 'HorizontalPodAutoscaler' && a.managedBy).map((a) => a.managedBy));
  for (const a of detected) {
    if (a.kind === 'VerticalPodAutoscaler') {
      vpa.push({ name: a.name, updateMode: a.updateMode });
      continue;
    }
    if (a.kind !== 'HorizontalPodAutoscaler' && a.kind !== 'ScaledObject') continue;
    // The HPA a ScaledObject owns carries the targets; skip the ScaledObject itself then.
    if (a.kind === 'ScaledObject' && a.name && kedaOwners.has(a.name)) continue;
    const targets = a.utilizationTargets.length > 0
      ? a.utilizationTargets.map((t) => ({ resource: t.resource, percent: t.averageUtilization }))
      : a.utilizationResources.map((resource) => ({ resource }));
    horizontal.push({
      kind: a.kind === 'ScaledObject' || a.managedBy ? 'KEDA' : 'HPA',
      name: a.managedBy ?? a.name,
      min: a.minReplicas,
      max: a.maxReplicas,
      targets: targets.filter((t) => t.resource),
      other: a.otherMetrics,
    });
  }
  if (detected.length === 0 && scaling) {
    for (const ref of scaling.autoscalers) {
      const { kind, name } = parseAutoscalerRef(ref);
      const short = shortKind(kind);
      if (short === 'HPA' || short === 'KEDA') horizontal.push({ kind: short, name: name || undefined, targets: [], other: [] });
      if (short === 'VPA') vpa.push({ name: name || undefined });
    }
  }
  if (vpa.length === 0 && horizontal.length === 0 && s.vpaDetected === true) vpa.push({});
  // Older status.autoscalers entries have no targets; the sizing records the HPA's target.
  for (const h of horizontal) {
    if (h.targets.length > 0 || !scaling) continue;
    for (const resource of scaling.alignedResources) {
      const percent = scaling.containers.map((c) => c[resource as Resource]?.targetUtilization).find(isFiniteNumber);
      h.targets.push({ resource, percent });
    }
  }
  // Workloads without an autoscaler have no replica range, only the count at the analysis.
  const analysed = asRecord(s.lastAnalysis).replicas;
  return {
    horizontal,
    vpa,
    replicas: scaling?.replicas ?? (isFiniteNumber(analysed) && analysed >= 0 ? { typical: Math.round(analysed), source: 'Current' } : undefined),
    scalingReported: !!scaling,
    reported: Array.isArray(s.autoscalers) || !!scaling,
    scaling,
    job: jobContext(s.lastAnalysis),
    conflicts: scalingConflicts(scaling, conditions).map(conflictText),
    shift: scalingPointShift(conditions),
  };
}

export const hasHorizontalScaler = (ctx: AutoscalerContext) => ctx.horizontal.length > 0;

function targetText(t: { resource: string; percent?: number }) {
  return isFiniteNumber(t.percent) ? `${t.resource} ${t.percent}%` : t.resource;
}

/** Header chips: "HPA · cpu 60% · 20–40", "KEDA · cpu 70%, prometheus · 0–10", "VPA · Auto". */
export function autoscalerChips(ctx: AutoscalerContext): Array<{ kind: string; text: string }> {
  const chips: Array<{ kind: string; text: string }> = [];
  for (const h of ctx.horizontal) {
    const on = [...h.targets.map(targetText), ...h.other].join(', ');
    const range = formatReplicaBounds(h.min, h.max);
    chips.push({ kind: h.kind, text: [h.kind, on, range].filter(Boolean).join(' · ') });
  }
  for (const v of ctx.vpa) chips.push({ kind: 'VPA', text: ['VPA', v.updateMode].filter(Boolean).join(' · ') });
  return chips;
}

function horizontalFor(ctx: AutoscalerContext, resource: Resource) {
  return ctx.horizontal.find((h) => h.targets.some((t) => t.resource.toLowerCase() === resource));
}

const activeVpa = (ctx: AutoscalerContext) => ctx.vpa.find((v) => v.updateMode !== 'Off');

/** Who adjusts a resource today, from the detected autoscalers: HPA, KEDA, VPA, "HPA + VPA" or None. */
export function derivedController(ctx: AutoscalerContext, resource: Resource): string {
  const h = horizontalFor(ctx, resource);
  const v = activeVpa(ctx);
  if (h && v) return `${h.kind} + VPA`;
  if (h) return h.kind;
  if (v) return 'VPA';
  return 'None';
}

/* ------------------------------------------------------------------ */
/* Explanation steps                                                   */
/* ------------------------------------------------------------------ */

export const BASIS_LABELS: Record<ExplanationBasis, string> = {
  total: 'Total',
  averagePerPod: 'Average per pod',
  busiestPod: 'Busiest pod',
  rule: 'Sartor rule',
};

export const BASIS_KEY_TEXT: Record<ExplanationBasis, string> = {
  total: 'all pods summed',
  averagePerPod: 'total ÷ pods',
  busiestPod: 'the hottest pod at each moment',
  rule: 'a fixed Sartor rule',
};

const trimNumber = (n: number, digits = 3) => String(Number(n.toFixed(digits)));

/** An explanation value in the page's units: m for CPU, Mi/Gi for memory. */
export function formatExplanationValue(v: ExplanationValue | undefined): string {
  if (!v) return '';
  if (v.value === undefined) return 'not set';
  const n = v.value;
  switch (v.unit?.toLowerCase()) {
    case 'millicores':
      return formatCpu(n / 1000);
    case 'cores':
      return formatCpu(n);
    case 'bytes':
      return formatMemoryBytes(n);
    case 'mib':
      return formatMemoryBytes(n * MIB);
    case 'percent':
      return `${trimNumber(n, 1)}%`;
    case 'replicas':
      return `${trimNumber(n, 1)} ${n === 1 ? 'replica' : 'replicas'}`;
    case undefined:
      return trimNumber(n);
    default:
      return `${trimNumber(n)} ${v.unit}`;
  }
}

export interface StepView {
  n: number;
  key: string;
  label: string;
  /** undefined when the step has no tag to show. */
  basis?: ExplanationBasis;
  formula: string;
  result: string;
}

// Rule steps record the value before the rule and the bound it applied.
const RAISE_STEPS = new Set(['minCPU', 'minMemory', 'minimumValue', 'oomFloor', 'limitCoversRequest']);
const CAP_STEPS = new Set(['maxCPU', 'maxMemory', 'maxValue', 'resourceQuota']);
const DIVIDE_STEPS = new Set(['divideByReplicas', 'divideByTargetUtilization']);
const BUFFER_STEPS = new Set(['requestsBuffer', 'limitsBuffer', 'baselineBuffer']);

/** "typicalReplicas" -> "typical replicas". */
const inputName = (name: string) => name.replace(/([a-z0-9])([A-Z])/g, '$1 $2').toLowerCase();

function stepFormula(s: ExplanationStep): string {
  const v = s.inputs.map((input) => formatExplanationValue(input));
  if (s.inputs.length === 2) {
    if (DIVIDE_STEPS.has(s.key)) return `${v[0]} ÷ ${v[1]}`;
    if (BUFFER_STEPS.has(s.key) && s.inputs[1].unit === 'percent') return `${v[0]} + ${v[1]}`;
    if (RAISE_STEPS.has(s.key)) return `max(${v[0]}, ${inputName(s.inputs[1].name)} ${v[1]})`;
    if (CAP_STEPS.has(s.key)) return `min(${v[0]}, ${inputName(s.inputs[1].name)} ${v[1]})`;
  }
  return s.inputs.map((input, i) => `${inputName(input.name)} ${v[i]}`).join(' · ');
}

/**
 * The numbered rows of "How it was calculated". Without a horizontal
 * autoscaler the average-per-pod tag is dropped: nothing scales on the
 * average then, so it would suggest an HPA that is not there.
 */
export function stepViews(steps: ExplanationStep[], { hideAveragePerPod = false } = {}): StepView[] {
  return steps.map((s, i) => ({
    n: i + 1,
    key: `${s.key}-${i}`,
    label: s.label,
    basis: s.basis === 'averagePerPod' && hideAveragePerPod ? undefined : s.basis,
    formula: stepFormula(s),
    result: formatExplanationValue(s.output),
  }));
}

/** Bases that appear in the steps, in key order, for the legend. */
export function basesIn(views: StepView[]): ExplanationBasis[] {
  const seen = new Set(views.map((v) => v.basis).filter((b): b is ExplanationBasis => !!b));
  return (Object.keys(BASIS_LABELS) as ExplanationBasis[]).filter((b) => seen.has(b));
}

export function explanationFor(explanation: RecommendationExplanation | undefined, container: string): ContainerExplanation | undefined {
  return explanation?.containers.find((c) => c.name === container);
}

const RUNTIME_CAP_TEXT: Record<string, string> = {
  disabled: 'Memory caps of the runtime (Node.js, JVM, Go) are not taken into account: the recommendation policy turns this off.',
  unavailable: 'Memory caps of the runtime (Node.js, JVM, Go) are not taken into account: the server does not read the pod template.',
};

/** What the server checked or was told about a container's recommendation, without what its steps already say. */
export function otherChecks(explanation: RecommendationExplanation | undefined, container: string, resource: Resource): string[] {
  const entry = explanationFor(explanation, container);
  if (!entry) return [];
  const startsAtP95 = entry.memory.request.steps.some((s) => s.key === 'p95');
  const checks = entry.guards
    .filter((g) => g.resource === resource && !g.clamped && !(g.guard === 'PeakPodMemory' && startsAtP95 && g.message.includes('covers the P95')))
    .map((g) => g.message);
  const { source, runtimeMemoryCap } = explanation?.policy ?? {};
  if (resource === 'memory' && runtimeMemoryCap && Object.hasOwn(RUNTIME_CAP_TEXT, runtimeMemoryCap)) checks.push(RUNTIME_CAP_TEXT[runtimeMemoryCap]);
  if (source && source !== 'default') checks.push(`The recommendation policy is set in the ${source.replaceAll('+', ' and the ')}.`);
  return checks;
}

/** The derivation behind one recommended value. */
export function derivationFor(explanation: RecommendationExplanation | undefined, container: string, field: ResourceField): ValueDerivation | undefined {
  const { resource, kind } = FIELDS[field];
  return explanationFor(explanation, container)?.[resource][kind];
}

/* ------------------------------------------------------------------ */
/* Recommendation table                                                */
/* ------------------------------------------------------------------ */

export interface BasisText {
  basis?: ExplanationBasis;
  text: string;
}

export interface RecommendationRow {
  field: ResourceField;
  label: string;
  resource: Resource;
  current?: number;
  recommended?: number;
  currentText: string;
  recommendedText: string;
  changeText: string;
  changeTone: Tone;
  basedOn: BasisText;
}

export interface RecommendationGroup {
  container: string;
  rows: RecommendationRow[];
}

const SIZING_BASIS: Record<string, BasisText> = {
  HPAUtilization: { basis: 'averagePerPod', text: 'average per pod ÷ HPA target' },
  PerPod: { basis: 'busiestPod', text: 'busiest pod usage' },
  VPABaseline: { text: 'usage baseline, for the VPA' },
};

// The step that a usage-based value starts from, by step key.
const SOURCE_TEXT: Record<string, string> = {
  p95: 'busiest pod P95',
  p99: 'busiest pod P99',
  totalMedian: 'total median',
  busiestPodMedian: 'busiest pod median',
  baselineP50: 'busiest pod median',
  forecastUpperBound: 'forecast upper bound',
  dspPrediction: 'DSP prediction',
  dspPredictionMax: 'DSP prediction',
};

const lowerFirst = (text: string) => text.charAt(0).toLowerCase() + text.slice(1);

/** A short summary of a derivation: "total median ÷ 20 replicas ÷ 60% target, then a Sartor rule". */
export function derivationText(steps: ExplanationStep[]): string {
  let parts: string[] = [];
  let rule = false;
  for (const s of steps) {
    if (s.basis === 'rule') {
      rule = true;
      continue;
    }
    const last = formatExplanationValue(s.inputs[s.inputs.length - 1]);
    if (Object.hasOwn(SOURCE_TEXT, s.key)) {
      parts = [SOURCE_TEXT[s.key]];
      rule = false;
    } else if (s.key === 'divideByReplicas' && last) parts.push(`÷ ${last}`);
    else if (s.key === 'divideByTargetUtilization' && last) parts.push(`÷ ${last} target`);
    else if (BUFFER_STEPS.has(s.key) && last) parts.push(`+ ${last}`);
    else parts = [lowerFirst(s.label)];
  }
  const text = parts.join(' ');
  if (!text) return rule ? 'a Sartor rule' : '';
  return rule ? `${text}, then a Sartor rule` : text;
}

export function basedOn({
  container,
  field,
  explanation,
  sizing,
  fitProfile,
  fitProfileName,
  strategy: ofPolicies,
  hideAveragePerPod,
}: {
  container: string;
  field: ResourceField;
  explanation?: RecommendationExplanation;
  sizing?: ResourceScalingView;
  fitProfile?: FitProfile;
  fitProfileName?: string;
  /** What the policies choose; only without a Tailoring. */
  strategy?: string;
  hideAveragePerPod: boolean;
}): BasisText {
  const { kind } = FIELDS[field];
  const steps = derivationFor(explanation, container, field)?.steps ?? [];
  const main = [...steps].reverse().find((s) => s.basis !== 'rule') ?? steps[steps.length - 1];
  const hide = (b: BasisText): BasisText => (b.basis === 'averagePerPod' && hideAveragePerPod ? { text: b.text } : b);
  if (main) return hide({ basis: main.basis, text: derivationText(steps) });
  if (kind === 'request' && sizing?.sizing && Object.hasOwn(SIZING_BASIS, sizing.sizing)) return hide(SIZING_BASIS[sizing.sizing]);
  const strategy = fitProfile?.spec?.strategy?.trim();
  if (strategy) return { text: `${strategy} strategy of fit profile ${fitProfile?.metadata?.name ?? fitProfileName ?? ''}`.trim() };
  if (ofPolicies) return { text: `${ofPolicies} strategy` };
  return { text: fitProfileName ? `fit profile ${fitProfileName}` : 'the fit profile' };
}

function changeOf(resource: Resource, current: number | undefined, recommended: number | undefined, unit?: MemoryUnit): { text: string; tone: Tone } {
  if (current !== undefined && recommended !== undefined) {
    const delta = recommended - current;
    if (Math.abs(delta) < (resource === 'cpu' ? 0.0005 : 1)) return { text: 'no change', tone: 'neutral' };
    const pct = formatPercentChange(current, recommended);
    return { text: `${formatResourceChange(resource, delta, unit)}${pct ? ` (${pct})` : ''}`, tone: delta < 0 ? 'good' : 'warn' };
  }
  if (recommended !== undefined) return { text: 'new', tone: 'warn' };
  if (current !== undefined) return { text: 'n/a', tone: 'neutral' };
  return { text: '', tone: 'neutral' };
}

export function recommendationGroups({
  containers,
  explanation,
  ctx,
  fitProfile,
  fitProfileName,
  strategy: ofPolicies,
}: {
  containers: ContainerResources[];
  explanation?: RecommendationExplanation;
  ctx: AutoscalerContext;
  fitProfile?: FitProfile;
  fitProfileName?: string;
  /** What the policies choose; only without a Tailoring. */
  strategy?: string;
}): RecommendationGroup[] {
  const hideAveragePerPod = !hasHorizontalScaler(ctx);
  return containers.map((c) => {
    const sizing = ctx.scaling?.containers.find((s) => s.name === c.name);
    const rows: RecommendationRow[] = [];
    for (const field of FIELD_ORDER) {
      const { resource, label } = FIELDS[field];
      const current = c.current[field];
      const recommended = c.recommended[field];
      // A CPU limit row is always shown: "none set" is useful to know; memory limits only when there is one.
      if (current === undefined && recommended === undefined && field !== 'cpuLimit') continue;
      if (current === undefined && recommended === undefined && field === 'cpuLimit' && c.current.cpuRequest === undefined) continue;
      const unit = resource === 'memory' ? memoryUnitFor(current, recommended) : undefined;
      const change = changeOf(resource, current, recommended, unit);
      rows.push({
        field,
        label,
        resource,
        current,
        recommended,
        currentText: current === undefined ? 'none set' : formatResource(resource, current, unit),
        recommendedText: recommended === undefined ? (current === undefined ? 'none set' : 'not recommended') : formatResource(resource, recommended, unit),
        changeText: change.text || 'no limit either way',
        changeTone: change.tone,
        basedOn: basedOn({ container: c.name, field, explanation, sizing: sizing?.[resource], fitProfile, fitProfileName, strategy: ofPolicies, hideAveragePerPod }),
      });
    }
    return { container: c.name, rows };
  });
}

/** "CPU 20 cores → 2 cores · Memory 80 GiB → 57.2 GiB" of all pods; undefined when it is not known how many there are. */
export function workloadTotals(containers: ContainerResources[], pods: number | undefined): string | undefined {
  if (!isFiniteNumber(pods) || pods <= 0) return undefined;
  const parts: string[] = [];
  for (const [resource, field] of [['cpu', 'cpuRequest'], ['memory', 'memoryRequest']] as const) {
    const both = containers.filter((c) => c.current[field] !== undefined && c.recommended[field] !== undefined);
    if (both.length === 0) continue;
    const cur = both.reduce((sum, c) => sum + c.current[field]!, 0) * pods;
    const rec = both.reduce((sum, c) => sum + c.recommended[field]!, 0) * pods;
    parts.push(`${RESOURCE_LABELS[resource]} ${formatTotal(resource, cur)} → ${formatTotal(resource, rec)}`);
  }
  return parts.length > 0 ? parts.join(' · ') : undefined;
}

/* ------------------------------------------------------------------ */
/* Summary                                                             */
/* ------------------------------------------------------------------ */

export interface SummaryTile {
  key: string;
  label: string;
  current: string;
  recommended?: string;
  detail: string;
  tone: Tone;
}

export function typicalReplicas(ctx: AutoscalerContext): number | undefined {
  const r = ctx.replicas;
  const n = r?.typical ?? r?.min;
  return isFiniteNumber(n) && n > 0 ? n : undefined;
}

/** The number of pods that the savings count, and how to say it; undefined when unknown or zero. */
export function countedPods(ctx: AutoscalerContext): { pods: number; at: string } | undefined {
  if (ctx.job) return ctx.job.podSecondsPerDay ? { pods: averagePods(ctx.job.podSecondsPerDay), at: 'on average' } : undefined;
  const replicas = typicalReplicas(ctx);
  return replicas ? { pods: replicas, at: `at ${replicas} pods` } : undefined;
}

type FieldTotal = ReturnType<typeof podTotal>;

/** Which side of a per-pod total covers only some containers, so the comparison is not read as like for like. */
function partialNote(cur: FieldTotal, rec: FieldTotal) {
  const partial = (t: FieldTotal) => t.of > 1 && t.set > 0 && t.set < t.of;
  if (cur.value !== undefined && rec.value !== undefined) {
    if (partial(cur)) return ` · today set on ${cur.set} of ${cur.of} containers`;
    if (partial(rec)) return ` · recommended for ${rec.set} of ${rec.of} containers`;
    return '';
  }
  const only = rec.value !== undefined ? rec : cur;
  return partial(only) ? ` · set on ${only.set} of ${only.of} containers` : '';
}

function requestTile(containers: ContainerResources[], field: 'cpuRequest' | 'memoryRequest', counted: ReturnType<typeof countedPods>): SummaryTile {
  const { resource, label } = FIELDS[field];
  const cur = podTotal(containers, field, 'current');
  const rec = podTotal(containers, field, 'recommended');
  const unit = resource === 'memory' ? memoryUnitFor(cur.value, rec.value) : undefined;
  const change = changeOf(resource, cur.value, rec.value, unit);
  let detail: string;
  if (cur.value !== undefined && rec.value !== undefined) {
    const pct = formatPercentChange(cur.value, rec.value);
    const scaled = counted ? ` · ${formatTotal(resource, cur.value * counted.pods)} → ${formatTotal(resource, rec.value * counted.pods)} ${counted.at}` : '';
    detail = change.text === 'no change' ? `no change${scaled}` : `${pct ?? change.text}${scaled}`;
  } else if (rec.value !== undefined) {
    detail = 'new · none set today';
  } else if (cur.value !== undefined) {
    detail = 'no recommendation yet';
  } else {
    detail = 'none set today or recommended';
  }
  return {
    key: field,
    label: `${label} · per pod`,
    current: cur.value === undefined ? 'none' : formatResource(resource, cur.value, unit),
    recommended: rec.value === undefined ? undefined : formatResource(resource, rec.value, unit),
    detail: detail + partialNote(cur, rec),
    tone: change.tone,
  };
}

function limitTile(containers: ContainerResources[]): SummaryTile {
  const cur = podTotal(containers, 'cpuLimit', 'current');
  const rec = podTotal(containers, 'cpuLimit', 'recommended');
  const change = changeOf('cpu', cur.value, rec.value);
  const detail =
    cur.value === undefined && rec.value === undefined
      ? 'no limit today or recommended'
      : cur.value === undefined
        ? 'new · none set today'
        : rec.value === undefined
          ? 'no limit recommended'
          : change.text;
  return {
    key: 'cpuLimit',
    label: 'CPU limit · per pod',
    current: cur.value === undefined ? 'none' : formatCpu(cur.value),
    recommended: rec.value === undefined ? (cur.value === undefined ? undefined : 'none') : formatCpu(rec.value),
    detail: detail + partialNote(cur, rec),
    tone: cur.value === undefined && rec.value !== undefined ? 'warn' : change.tone,
  };
}

function runningTimeTile({ podSecondsPerDay: seconds, window, recentStart }: JobContext): SummaryTile {
  const tile = { key: 'runningTime', label: 'Running time · per day', tone: 'info' as const };
  if (seconds === undefined) return { ...tile, current: 'unknown', detail: 'the metrics do not say how long the pods run, so savings are not counted', tone: 'neutral' };
  const current = formatRunningTime(seconds);
  if (seconds === 0) return { ...tile, current, detail: 'suspended, or no other run is expected, so there is nothing to save', tone: 'neutral' };
  const detail = `${averagePodsText(seconds)}${window ? ` over the ${window}` : ''} · savings count only this time`;
  if (!recentStart) return { ...tile, current, detail };
  return { ...tile, current, detail: `${detail} · too low if the job is newer than that: the first known run was ${recentStart}`, tone: 'warn' };
}

function replicasTile(ctx: AutoscalerContext, projected?: { lo: number; hi: number }): SummaryTile {
  const h = ctx.horizontal[0];
  const range = h ? formatReplicaBounds(h.min, h.max) : undefined;
  const label = h ? `Replicas (${h.kind}${range ? ` ${range}` : ''})` : 'Replicas';
  const r = ctx.replicas;
  const typical = typicalReplicas(ctx);
  if (typical === undefined) {
    return {
      key: 'replicas',
      label,
      current: 'not reported',
      detail: ctx.scalingReported ? 'the last analysis has no replica count' : 'replica counts need a newer Sartor server',
      tone: 'neutral',
    };
  }
  const source = replicaSourceLabel(r?.source);
  if (projected && h) {
    const at = projected.lo === projected.hi ? `${projected.lo}` : `${projected.lo}–${projected.hi}`;
    return { key: 'replicas', label, current: String(typical), recommended: at, detail: `typical ${typical} today; ${at} projected at the recommended request`, tone: 'info' };
  }
  const observed = r && isFiniteNumber(r.min) && isFiniteNumber(r.max) && r.min !== r.max ? `observed ${r.min}–${r.max} · ` : '';
  return {
    key: 'replicas',
    label,
    current: String(typical),
    detail: `${observed}typical${source ? `, from ${source}` : ''} · Sartor does not change replicas`,
    tone: 'info',
  };
}

export function summaryTiles(containers: ContainerResources[], ctx: AutoscalerContext, projected?: { lo: number; hi: number }): SummaryTile[] {
  const counted = countedPods(ctx);
  return [requestTile(containers, 'cpuRequest', counted), requestTile(containers, 'memoryRequest', counted), limitTile(containers), ctx.job ? runningTimeTile(ctx.job) : replicasTile(ctx, projected)];
}

export interface SavingEstimate {
  lines: Array<{ resource: Resource; text: string; tone: Tone }>;
  basis: string;
}

/** The request change over the workload; undefined when there is nothing to estimate. No prices are assumed. */
export function savingEstimate(containers: ContainerResources[], ctx: AutoscalerContext): SavingEstimate | undefined {
  const counted = countedPods(ctx);
  const seconds = ctx.job?.podSecondsPerDay;
  const lines: SavingEstimate['lines'] = [];
  for (const [resource, field] of [['cpu', 'cpuRequest'], ['memory', 'memoryRequest']] as const) {
    const both = containers.filter((c) => c.current[field] !== undefined && c.recommended[field] !== undefined);
    if (both.length === 0) continue;
    const perPod = both.reduce((sum, c) => sum + c.recommended[field]! - c.current[field]!, 0);
    const delta = perPod * (seconds === 0 ? 0 : (counted?.pods ?? 1));
    // What a job saves is shown even when it runs so briefly that it is next to nothing.
    if (Math.abs(seconds ? perPod : delta) < (resource === 'cpu' ? 0.0005 : 1)) continue;
    const amount = signedTotal(resource, delta);
    const what = resource === 'memory' ? ' memory' : amount.endsWith('m') ? ' CPU' : '';
    lines.push({ resource, text: `${amount}${what}`, tone: delta < 0 ? 'good' : 'warn' });
  }
  if (lines.length === 0) return undefined;
  let basis = 'requested per pod; the replica count is not reported';
  if (seconds) basis = `requested on average, as the pods run ${formatRunningTime(seconds)} a day`;
  else if (ctx.job) basis = 'requested per pod; the running time is not known';
  else if (counted) basis = `requested, at the typical ${counted.pods} pods`;
  return { lines, basis };
}

export interface Verdict {
  badge: { label: string; tone: Tone };
  headline: string;
  why: string;
  scope: string;
}

function ratioText(a: number, b: number) {
  return formatRatio(a / b);
}

export function verdict(containers: ContainerResources[], ctx: AutoscalerContext): Verdict {
  const scope = containers.length === 1 ? `container ${containers[0].name || '(unnamed)'}` : `${containers.length} containers, summed per pod`;
  const change = (field: 'cpuRequest' | 'memoryRequest') => {
    const cur = podTotal(containers, field, 'current').value;
    const rec = podTotal(containers, field, 'recommended').value;
    if (cur === undefined || rec === undefined || cur <= 0 || rec <= 0) return undefined;
    return { cur, rec, rel: (rec - cur) / cur };
  };
  const cpu = change('cpuRequest');
  const mem = change('memoryRequest');
  const known = [cpu && { res: 'CPU', ...cpu }, mem && { res: 'Memory', ...mem }].filter((x): x is NonNullable<typeof x> => !!x);
  const significant = known.filter((k) => Math.abs(k.rel) >= 0.05);
  const down = significant.filter((k) => k.rel < 0);
  const up = significant.filter((k) => k.rel > 0);
  const hpaCpu = ctx.horizontal.some((h) => h.targets.some((t) => t.resource === 'cpu'));
  const sizedForHpa = ctx.scaling?.containers.some((c) => c.cpu?.sizing === 'HPAUtilization') ?? false;

  let badge: Verdict['badge'];
  let headline: string;
  if (known.length === 0) {
    badge = { label: 'No recommendation yet', tone: 'neutral' };
    headline = 'No request recommendation to compare yet';
  } else if (significant.length === 0) {
    badge = { label: 'Right-sized', tone: 'good' };
    headline = 'Requests already match observed use';
  } else if (up.length === 0) {
    badge = { label: 'Over-provisioned', tone: 'good' };
    const biggest = down.reduce((a, b) => (b.cur / b.rec > a.cur / a.rec ? b : a));
    const ratio = biggest.cur / biggest.rec;
    const needs = biggest.res === 'CPU' && hpaCpu && sizedForHpa ? 'the HPA needs' : 'observed use needs';
    headline = ratio >= 1.5
      ? `${biggest.res} request is ${ratioText(biggest.cur, biggest.rec)} higher than ${needs}`
      : `${biggest.res} request can come down ${formatPercentChange(biggest.cur, biggest.rec)?.replace('−', '')}`;
    if (down.length === 2 && ratio < 1.5) headline = 'CPU and memory requests can both come down';
  } else if (down.length === 0) {
    badge = { label: 'Under-provisioned', tone: 'warn' };
    const biggest = up.reduce((a, b) => (b.rel > a.rel ? b : a));
    headline = up.length === 2 ? 'CPU and memory requests are below what the pods use' : `${biggest.res} request is below what the pods use`;
  } else {
    badge = { label: 'Mixed', tone: 'info' };
    headline = `${down[0].res} request can come down, ${up[0].res.toLowerCase()} request should go up`;
  }

  return { badge, headline, why: whyLine(containers, ctx), scope };
}

function whyLine(containers: ContainerResources[], ctx: AutoscalerContext): string {
  const parts: string[] = [];
  const single = containers.length === 1 ? containers[0] : undefined;
  const sizing = single ? ctx.scaling?.containers.find((c) => c.name === single.name)?.cpu : undefined;
  const usage = parseResource(sizing?.perPodUsage);
  const cur = podTotal(containers, 'cpuRequest', 'current').value;
  const rec = podTotal(containers, 'cpuRequest', 'recommended').value;
  const hpa = ctx.horizontal.find((h) => h.targets.some((t) => t.resource === 'cpu'));
  const target = hpa?.targets.find((t) => t.resource === 'cpu')?.percent ?? sizing?.targetUtilization;
  if (usage !== undefined && usage > 0 && cur && rec) {
    const now = Math.round((usage / cur) * 100);
    const then = Math.round((usage / rec) * 100);
    parts.push(`Each pod uses about ${formatCpu(usage)} of CPU on average.`);
    if (hpa && isFiniteNumber(target)) {
      const idle = now < target / 2 ? `, well under the ${target}% target, so the ${hpa.kind} rarely adds pods` : ` against a ${target}% target`;
      parts.push(`With a ${formatCpu(cur)} request the ${hpa.kind} sees about ${now}% utilisation${idle}.`);
      parts.push(`At ${formatCpu(rec)} typical use lands at ${then}%${then >= target ? ` and the ${hpa.kind} adds pods at peaks` : ''}.`);
    } else {
      parts.push(`That is ${now}% of today's ${formatCpu(cur)} request and ${then}% of the recommended ${formatCpu(rec)}.`);
    }
  } else {
    const p95 = containers.reduce<number | undefined>((sum, c) => (c.p95.cpu === undefined ? sum : (sum ?? 0) + c.p95.cpu), undefined);
    if (p95 !== undefined && cur !== undefined) {
      parts.push(`The busiest pod's P95 CPU is ${formatCpu(p95)} against a ${formatCpu(cur)} request${rec !== undefined ? `; the recommendation is ${formatCpu(rec)}` : ''}.`);
    }
    const p95m = containers.reduce<number | undefined>((sum, c) => (c.p95.memory === undefined ? sum : (sum ?? 0) + c.p95.memory), undefined);
    const curm = podTotal(containers, 'memoryRequest', 'current').value;
    const recm = podTotal(containers, 'memoryRequest', 'recommended').value;
    if (p95m !== undefined && curm !== undefined) {
      const unit = memoryUnitFor(p95m, curm, recm);
      parts.push(`Memory P95 is ${formatMemoryBytes(p95m, unit)} against ${formatMemoryBytes(curm, unit)}${recm !== undefined ? `, recommended ${formatMemoryBytes(recm, unit)}` : ''}.`);
    }
  }
  if (parts.length === 0) {
    const reason = sizing?.reason ?? ctx.scaling?.reason;
    if (reason) parts.push(reason);
  }
  return parts.join(' ');
}

/** What the usage series say about one container, in base units. */
export interface ObservedUsage {
  /** Highest busiest-pod CPU in the window. */
  maxCpu?: number;
  busiestMedianCpu?: number;
  averageMedianCpu?: number;
}

export interface SummaryWarning {
  key: string;
  title: string;
  detail: string;
  /** The workload already runs short, rather than might. */
  severe?: boolean;
}

export const BUSIEST_TO_AVERAGE_WARNING = 3;

function containerList(names: string[]) {
  const shown = names.slice(0, 2).map((n) => n || '(unnamed)');
  return names.length > 2 ? `${shown.join(', ')} +${names.length - 2}` : shown.join(', ');
}

/** At most two amber lines: a recommended CPU limit below the observed max, and a busiest pod far above the average. */
export function summaryWarnings(containers: ContainerResources[], observed: Map<string, ObservedUsage>): SummaryWarning[] {
  const warnings: SummaryWarning[] = [];
  const multi = containers.length > 1;
  const limited = containers
    .map((c) => ({ c, limit: c.recommended.cpuLimit, max: observed.get(c.name)?.maxCpu }))
    .filter((x): x is { c: ContainerResources; limit: number; max: number } => x.limit !== undefined && x.max !== undefined && x.limit < x.max);
  if (limited.length === 1) {
    const { c, limit, max } = limited[0];
    warnings.push({
      key: 'limit',
      title: `CPU limit ${formatCpu(limit)} is below the observed max of ${formatCpu(max)}${multi ? ` (container ${c.name || '(unnamed)'})` : ''}`,
      detail: ', so the top bursts would be throttled. Consider leaving the limit unset.',
    });
  } else if (limited.length > 1) {
    warnings.push({
      key: 'limit',
      title: `CPU limit is below the observed max in ${limited.length} containers (${containerList(limited.map((x) => x.c.name))})`,
      detail: ', so their top bursts would be throttled.',
    });
  }
  const hot = containers
    .map((c) => {
      const o = observed.get(c.name);
      const ratio = o?.busiestMedianCpu !== undefined && o.averageMedianCpu ? o.busiestMedianCpu / o.averageMedianCpu : undefined;
      return { c, o, ratio };
    })
    .filter((x) => x.ratio !== undefined && x.ratio > BUSIEST_TO_AVERAGE_WARNING)
    .sort((a, b) => b.ratio! - a.ratio!);
  if (hot.length > 0) {
    const { c, o, ratio } = hot[0];
    const rec = c.recommended.cpuRequest;
    warnings.push({
      key: 'busiest',
      title: `Busiest pod runs ~${formatRatio(ratio!).replace('×', '')}× the average${multi ? ` (container ${c.name || '(unnamed)'})` : ''}`,
      detail: ` (${formatCpu(o!.busiestMedianCpu)} vs ${formatCpu(o!.averageMedianCpu)}): bursty load, or one hot pod that ${rec !== undefined ? formatCpu(rec) : 'the recommended request'} could starve. Check per-pod usage first.`,
    });
  }
  return warnings.slice(0, 2);
}

/* ------------------------------------------------------------------ */
/* Autoscaling fit (form B)                                            */
/* ------------------------------------------------------------------ */

export type ControllerTone = 'hpa' | 'keda' | 'vpa' | 'warn' | 'none' | 'unknown';

export interface FitCell {
  controller: string;
  tone: ControllerTone;
  detail: string;
  /** e.g. "controlledResources: [memory]" for a suggested VPA. */
  extra?: string;
  unchanged?: boolean;
}

export interface FitRow {
  resource: Resource;
  today: FitCell;
  /** undefined without a suggestion from the server. */
  suggested?: FitCell;
}

export interface FitModel {
  rows: FitRow[];
  /** Whether the server sent an autoscalingFit block. */
  available: boolean;
  headline?: string;
  evidence: Array<{ resource: Resource; text: string }>;
  why?: string;
  replicas: string;
  /** Whether today's owners are known; older servers do not report autoscalers. */
  reported: boolean;
}

/** HPA, KEDA, VPA, "HPA + VPA" or None, from a status.autoscalers kind or our own spelling. */
export function normalizeController(raw: string | undefined): string {
  const text = (raw ?? '').trim();
  if (!text || /^(none|nobody|manual|fixed|-)$/i.test(text)) return 'None';
  return text
    .split(/\s*[+,&]\s*|\s+and\s+/i)
    .map((part) => {
      const short = shortKind(part);
      return ['hpa', 'keda', 'vpa'].includes(short.toLowerCase()) ? short.toUpperCase() : short;
    })
    .join(' + ');
}

/** The controller of an autoscalingFit entry: kind hpa, keda, vpa or none. */
export const controllerOf = (ref: ControllerRef) => normalizeController(ref.kind);

function controllerTone(controller: string): ControllerTone {
  if (controller.includes('+')) return 'warn';
  if (controller === 'HPA') return 'hpa';
  if (controller === 'KEDA') return 'keda';
  if (controller === 'VPA') return 'vpa';
  return 'none';
}

const controllerLabel = (c: string) => (c === 'None' ? 'Nobody' : c);

function todayDetail(ctx: AutoscalerContext, resource: Resource, controller: string, containers: ContainerResources[]): string {
  const field = resource === 'cpu' ? 'cpuRequest' : 'memoryRequest';
  const request = podTotal(containers, field, 'current').value;
  if (controller === 'None') return request === undefined ? 'no request set' : `fixed ${formatResource(resource, request)} request, set by hand`;
  if (controller.includes('+')) return 'two autoscalers act on it: they can fight';
  if (controller === 'VPA') {
    const v = activeVpa(ctx) ?? ctx.vpa[0];
    return v?.updateMode ? `sets requests · updateMode ${v.updateMode}` : 'sets requests from observed use';
  }
  const h = horizontalFor(ctx, resource) ?? ctx.horizontal[0];
  const t = h?.targets.find((x) => x.resource === resource);
  const range = h ? formatReplicaBounds(h.min, h.max) : undefined;
  const at = isFiniteNumber(t?.percent) ? `adds pods at ${t!.percent}% avg` : 'adds pods as use grows';
  return [at, range].filter(Boolean).join(' · ');
}

function suggestedDetail(
  ctx: AutoscalerContext,
  resource: Resource,
  controller: string,
  containers: ContainerResources[],
  unchanged: boolean,
): string {
  const field = resource === 'cpu' ? 'cpuRequest' : 'memoryRequest';
  const rec = podTotal(containers, field, 'recommended').value;
  if (controller === 'VPA') return rec !== undefined ? `follows use · ≈${formatResource(resource, rec)} today` : 'follows use';
  if (controller === 'None') return rec !== undefined ? `fixed ${formatResource(resource, rec)} request from Sartor` : 'fixed request';
  if (controller === 'HPA' || controller === 'KEDA') {
    const typical = typicalReplicas(ctx);
    const base = unchanged ? 'keeps scaling pods' : 'scales pods on the average';
    return [base, typical !== undefined && unchanged ? `${typical} typical today` : undefined, rec !== undefined ? `at ${formatResource(resource, rec)}` : undefined]
      .filter(Boolean)
      .join(' · ');
  }
  return '';
}

function headlineFor(rows: Array<{ resource: Resource; current: string; suggested: string }>): string {
  const changed = rows.filter((r) => r.current !== r.suggested);
  const kept = rows.filter((r) => r.current === r.suggested && r.current !== 'None');
  const res = (rs: typeof rows) => rs.map((r) => (r.resource === 'cpu' ? 'CPU' : 'memory')).join(' and ');
  if (changed.length === 0) {
    const owners = rows.map((r) => (r.current === 'None' ? `${res([r])} set by hand` : `${r.current} on ${res([r])}`));
    return `Keep the current setup: ${owners.join(', ')}`;
  }
  const bySuggested = new Map<string, typeof rows>();
  for (const r of changed) bySuggested.set(r.suggested, [...(bySuggested.get(r.suggested) ?? []), r]);
  const actions = [...bySuggested.entries()].map(([to, rs]) => {
    const what = res(rs);
    if (to === 'None') return `Size ${what} by hand`;
    if (to === 'VPA') return `Add a VPA for ${what}${rs.length === 1 && rows.length > 1 ? ' only' : ''}`;
    if (to === 'HPA' || to === 'KEDA') return `Scale on ${what} with ${to === 'HPA' ? 'an HPA' : 'KEDA'}`;
    return `Use ${to} for ${what}`;
  });
  const keep = kept.map((r) => `the ${r.current} keeps ${res([r])}`);
  return `${actions.join('; ')}${keep.length > 0 ? `, so ${keep.join(' and ')}` : ''}`;
}

function replicasNote(ctx: AutoscalerContext): string {
  if (ctx.job) return 'Replicas: none, the pods run to completion';
  const h = ctx.horizontal[0];
  if (!h) {
    const typical = typicalReplicas(ctx);
    return typical !== undefined ? `Replicas: fixed at ${typical}, no horizontal autoscaler` : 'Replicas: no horizontal autoscaler';
  }
  const range = formatReplicaBounds(h.min, h.max);
  const on = [...h.targets.map(targetText), ...h.other].join(', ');
  return `Replicas: ${h.kind}${range ? ` ${range}` : ''}${on ? `, scaling on ${on}` : ''}`;
}

/** What a server ControllerRef adds to the derived detail: its target, metric or VPA mode. */
function refDetail(ref: ControllerRef | undefined, controller: string): string | undefined {
  if (!ref) return undefined;
  if (controller === 'HPA' || controller === 'KEDA') {
    if (isFiniteNumber(ref.targetUtilization)) return `adds pods at ${ref.targetUtilization}% avg`;
    if (ref.metric) return `scales on ${ref.metric}`;
  }
  if (controller === 'VPA' && ref.updateMode) return `sets requests · updateMode ${ref.updateMode}`;
  return undefined;
}

function evidenceText(resource: Resource, fit: ResourceFit, multi: boolean): string | undefined {
  const e = fit.evidence;
  const state = e.steady === true ? 'steady' : e.steady === false ? 'spiky' : undefined;
  const ratio = isFiniteNumber(e.peakToBaseline) ? `peak ${trimNumber(e.peakToBaseline, 2)}× baseline` : undefined;
  if (!state && !ratio) return undefined;
  const head = [RESOURCE_LABELS[resource], state].filter(Boolean).join(' ');
  return [head, ratio, multi && e.container ? `container ${e.container}` : undefined].filter(Boolean).join(' · ');
}

export function autoscalingFitModel(ctx: AutoscalerContext, containers: ContainerResources[], fit: RecommendationExplanation['autoscalingFit']): FitModel {
  const plan = RESOURCES.map((resource) => {
    const f = fit?.[resource];
    return {
      resource,
      current: f ? controllerOf(f.currentController) : derivedController(ctx, resource),
      suggested: f ? controllerOf(f.suggestedController) : undefined,
      fit: f,
    };
  });
  const reported = ctx.reported || !!fit?.cpu || !!fit?.memory;
  const rows: FitRow[] = plan.map((p) => {
    const unknown = !reported && p.current === 'None';
    const today: FitCell = unknown
      ? { controller: 'Not reported', tone: 'unknown', detail: 'no autoscaler data from this server' }
      : {
          controller: controllerLabel(p.current),
          tone: controllerTone(p.current),
          detail: refDetail(p.fit?.currentController, p.current) ?? todayDetail(ctx, p.resource, p.current, containers),
        };
    if (!p.suggested || !p.fit) return { resource: p.resource, today };
    const unchanged = !p.fit.change;
    const suggested: FitCell = {
      controller: controllerLabel(p.suggested),
      tone: controllerTone(p.suggested),
      detail: suggestedDetail(ctx, p.resource, p.suggested, containers, unchanged),
      unchanged,
    };
    const ref = p.fit.suggestedController;
    if (p.suggested === 'VPA' && !unchanged && ref.controlledResources.length > 0) {
      suggested.extra = `controlledResources: [${ref.controlledResources.join(', ')}]${ref.containers.length > 0 ? ` · ${ref.containers.join(', ')}` : ''}`;
    }
    return { resource: p.resource, today, suggested };
  });
  const available = plan.some((p) => p.suggested !== undefined);
  const multi = containers.length > 1;
  const evidence = plan.flatMap((p) => {
    const text = p.fit ? evidenceText(p.resource, p.fit, multi) : undefined;
    return text ? [{ resource: p.resource, text }] : [];
  });
  const reasons = [...new Set(plan.map((p) => p.fit?.reason).filter((r): r is string => !!r))];
  return {
    rows,
    available,
    headline: available
      ? headlineFor(plan.map((p) => ({ resource: p.resource, current: p.current, suggested: p.fit && !p.fit.change ? p.current : (p.suggested ?? p.current) })))
      : undefined,
    evidence,
    why: reasons.length > 0 ? reasons.join(' ') : undefined,
    replicas: reported ? replicasNote(ctx) : 'Replicas: not reported by this server',
    reported,
  };
}

/** Analysis age and window: "analyzed 4 min ago · last 7 days". */
export function analysisLine(timestamp: string | undefined, window: string | undefined, now = Date.now()): string | undefined {
  const parts: string[] = [];
  const t = timestamp ? Date.parse(timestamp) : NaN;
  if (Number.isFinite(t)) {
    const minutes = Math.max(0, Math.round((now - t) / 60000));
    parts.push(
      minutes < 1 ? 'analyzed just now' : minutes < 60 ? `analyzed ${minutes} min ago` : minutes < 48 * 60 ? `analyzed ${Math.round(minutes / 60)} h ago` : `analyzed ${Math.round(minutes / 1440)} days ago`,
    );
  }
  const w = windowText(window);
  if (w) parts.push(w);
  return parts.length > 0 ? parts.join(' · ') : undefined;
}

function windowMinutes(window: string): number {
  const m = /^(?:(\d+)d)?(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/.exec(window);
  return m ? Number(m[1] ?? 0) * 1440 + Number(m[2] ?? 0) * 60 + Number(m[3] ?? 0) + Number(m[4] ?? 0) / 60 : 0;
}

/** "168h" or the server's "168h0m0s" -> "last 7 days", "24h" -> "last 24 hours"; other text as sent. */
export function windowText(window: string | undefined): string | undefined {
  const text = window?.trim();
  if (!text) return undefined;
  const minutes = windowMinutes(text);
  if (!(minutes >= 1) || !Number.isInteger(minutes)) return `window ${text}`;
  const hours = minutes / 60;
  if (hours >= 48 && hours % 24 === 0) return `last ${hours / 24} days`;
  if (hours >= 1 && Number.isInteger(hours)) return `last ${hours} hour${hours === 1 ? '' : 's'}`;
  return `last ${minutes} min`;
}
