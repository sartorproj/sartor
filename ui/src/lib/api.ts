import type { JobTime } from './runningTime';
import { workloadPath, type WorkloadRef } from './paths';
import type { components } from './v2/schema';

type Schemas = components['schemas'];
type Coverage = Schemas['Coverage'];

export interface TailoringSummary {
  name: string;
  namespace: string;
  /** Where the workload is. */
  cluster?: string;
  /** The page of the workload. */
  path?: string;
  /** More Tailorings of the same workload; the oldest one is shown. */
  otherTailorings?: Array<{ namespace: string; name: string }>;
  targetKind: string;
  targetName: string;
  targetNamespace?: string;
  /** For kinds with several parts, such as the node sets of an Elasticsearch. */
  targetComponent?: string;
  intent?: string; // Deprecated, use fitProfile
  fitProfile?: string;
  /** What the policies and the override choose; only without a Tailoring. */
  strategy?: string;
  managedBy?: 'Tailoring' | 'Policy';
  paused: boolean;
  targetFound: boolean;
  vpaDetected?: boolean;
  lastAnalysis?: string;
  containerCount: number;
  readyCondition: string;
  /** Why readyCondition is not True; older servers omit both. Read them through notReadyCause(). */
  notReadyReason?: string;
  notReadyMessage?: string;
  prState?: string;
  prNumber?: number;
  prUrl?: string;
  /** github or gitlab; absent on older servers and when the server does not know. */
  gitProvider?: string;
  /** Absent when it was not checked, and on older servers. Read it through gitOpsView(). */
  gitOps?: GitOpsStatus;
  // Analysis health; older servers omit these fields. Read them through
  // tailoringAnalysisState() rather than directly.
  /** Status of the Analyzed condition: "True", "False" or "Unknown". */
  analyzedCondition?: string;
  analyzedReason?: string;
  analyzedMessage?: string;
  /** RFC 3339. */
  nextAnalysisTime?: string;
  consecutiveFailures?: number;
  /** HPA, KEDA and VPA, in that order; older servers omit it. Read it through listAutoscalers(). */
  autoscalerKinds?: string[];
  /** A percentage target of an autoscaler can become a fixed value. */
  convertible?: boolean;
  /** Number of status.scaling.conflicts entries; older servers omit it. */
  autoscalerConflicts?: number;
  /** underProvisioned, overProvisioned, ok or unknown; older servers omit this and the fields below. */
  provisioning?: string;
  /** Over the last analysis window, summed over the containers it is known for; absent when unknown for all. */
  oomKills?: number;
  /** There can be more than oomKills. */
  oomKillsAtLeast?: boolean;
  /** The highest of the containers it is known for; absent when unknown for all, 0 when no container has a CPU limit. */
  maxCpuThrottledPercent?: number;
  /** No container has a CPU limit, so none can be throttled. */
  noCPULimit?: boolean;
  /** Unknown for at least one container, so oomKills and maxCpuThrottledPercent can be too low. */
  signalsUnknown?: boolean;
  workloadPattern?: string;
  recommendedStrategy?: string;
  /** 0-100. */
  profileConfidence?: number;
  profileMatchesActive?: boolean;
  /** 0-100, how well the measured usage represents the workload; not related to profileConfidence. */
  confidenceScore?: number;
  /** high, medium or low. */
  confidenceLevel?: string;
}

/** Which GitOps tools deploy a workload; no owners means that none was found. */
export interface GitOpsStatus {
  owners: Array<{ tool: string; kind: string; namespace?: string; name: string; suspended?: boolean; ready?: boolean }>;
  /** Why a merge may not reach the workload. */
  warnings?: Array<{ reason: string; message: string }>;
  note?: string;
}

export interface TailoringAnalysisState {
  /** Status of the Analyzed condition ("True", "False", "Unknown"), if the server reports one. */
  status?: string;
  reason?: string;
  message?: string;
  /** Parsed nextAnalysisTime; undefined when missing or unparseable. */
  nextAnalysisTime?: Date;
  consecutiveFailures: number;
}

export function nonEmptyString(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim() !== '' ? value.trim() : undefined;
}

export function tailoringAnalysisState(summary: TailoringSummary): TailoringAnalysisState {
  const next = nonEmptyString(summary.nextAnalysisTime);
  const nextDate = next ? new Date(next) : undefined;
  const failures = Number(summary.consecutiveFailures);
  return {
    status: nonEmptyString(summary.analyzedCondition),
    reason: nonEmptyString(summary.analyzedReason),
    message: nonEmptyString(summary.analyzedMessage),
    nextAnalysisTime: nextDate && !Number.isNaN(nextDate.getTime()) ? nextDate : undefined,
    consecutiveFailures: Number.isFinite(failures) && failures > 0 ? Math.floor(failures) : 0,
  };
}

/** Why the Tailoring is not ready; undefined when it is, or when the server does not say. */
export function notReadyCause(summary: TailoringSummary): { reason: string; message?: string } | undefined {
  const reason = nonEmptyString(summary.notReadyReason);
  if (!reason || summary.readyCondition === 'True') return undefined;
  return { reason, message: nonEmptyString(summary.notReadyMessage) };
}

export interface Tailoring {
  metadata: {
    name: string;
    namespace: string;
    creationTimestamp: string;
  };
  spec: {
    target: {
      kind: string;
      name: string;
      namespace?: string;
      cluster?: string;
      component?: string;
    };
    fitProfileRef: {
      name: string;
      namespace?: string;
    };
    writeBack: {
      repository: string;
      path: string;
      branch?: string;
      type: string;
    };
    paused: boolean;
  };
  status: {
    conditions?: Array<{
      type: string;
      status: string;
      reason: string;
      message: string;
    }>;
    lastAnalysis?: {
      timestamp: string;
      analysisWindow?: string;
      containers?: Array<{
        name: string;
        current?: {
          requests?: {
            cpu?: string;
            memory?: string;
          };
          limits?: {
            cpu?: string;
            memory?: string;
          };
        };
        recommended?: {
          requests?: {
            cpu?: string;
            memory?: string;
          };
          limits?: {
            cpu?: string;
            memory?: string;
          };
        };
        p95CPU?: string;
        p99CPU?: string;
        p95Memory?: string;
        p99Memory?: string;
      }>;
    };
    prState?: string;
    prUrl?: string;
    prNumber?: number;
    commitSHA?: string;
    /** What to check before merging the open pull request. */
    prWarning?: string;
    branchName?: string;
    ignored?: boolean;
    mergedAt?: string;
    message?: string;
    argoCDApp?: string;
    argoCDSyncTriggered?: boolean;
    argoCDSyncTime?: string;
    /** As in TailoringSummary. */
    gitOps?: GitOpsStatus;
    analysisTimestampWhenPRCreated?: string;
    vpaDetected?: boolean;
    // Older servers omit these; read them through the normalizers in ./scaling.
    autoscalers?: DetectedAutoscaler[];
    scaling?: ScalingSummary;
  };
}

/** status.autoscalers[]; minReplicas and later fields need a newer server. */
export interface DetectedAutoscaler {
  /** HorizontalPodAutoscaler, VerticalPodAutoscaler or ScaledObject. */
  kind: string;
  name?: string;
  /** VPA update mode (Off, Initial, Recreate, Auto, ...). */
  updateMode?: string;
  utilizationResources?: string[];
  /** The ScaledObject that owns this HPA. */
  managedBy?: string;
  minReplicas?: number;
  maxReplicas?: number;
  utilizationTargets?: Array<{ resource: string; container?: string; averageUtilization: number }>;
  /** Metrics besides cpu/memory Utilization, e.g. "External" or a KEDA trigger type. */
  otherMetrics?: string[];
}

/** PerPod, HPAUtilization or VPABaseline. */
export type ScalingSizing = string;

export interface ResourceScaling {
  sizing: ScalingSizing;
  perPodRequest?: string;
  request?: string;
  /** Percent. */
  targetUtilization?: number;
  perPodUsage?: string;
  /** P99/P50 as a decimal string, e.g. "3.20". */
  peakToBaseline?: string;
  spiky?: boolean;
  reason?: string;
}

export interface ResourceValues {
  cpu?: string;
  memory?: string;
}

export interface ScalingSummary {
  /** Kind/name. */
  autoscalers?: string[];
  /** source: History, Current or Fixed. */
  replicas?: { min: number; typical: number; max: number; source: string };
  alignedResources?: string[];
  containers?: Array<{ name: string; cpu?: ResourceScaling; memory?: ResourceScaling }>;
  vpa?: Array<{
    name: string;
    updateMode?: string;
    writeBack: boolean;
    containers?: Array<{
      name: string;
      minAllowed?: ResourceValues;
      maxAllowed?: ResourceValues;
      currentMinAllowed?: ResourceValues;
      currentMaxAllowed?: ResourceValues;
    }>;
    reason?: string;
  }>;
  conflicts?: Array<{ resource?: string; autoscalers: string[]; message: string }>;
  reason: string;
}

export interface FitProfile {
  metadata: {
    name: string;
    namespace: string;
    creationTimestamp?: string;
    labels?: Record<string, string>;
    annotations?: Record<string, string>;
  };
  spec: {
    strategy: string;
    displayName?: string;
    description?: string;
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    parameters?: Record<string, any> | { raw?: string };
    priority?: number;
    labels?: Record<string, string>;
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    safetyRailsOverride?: any;
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    resourceQuotaOverride?: any;
  };
  status?: {
    strategyValid?: boolean;
    parametersValid?: boolean;
    validationMessage?: string;
    usageCount?: number;
    lastValidated?: string;
    conditions?: Array<{
      type: string;
      status: string;
      reason?: string;
      message?: string;
      lastTransitionTime?: string;
    }>;
  };
}

export interface Strategy {
  name: string;
  displayName: string;
  description: string;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  parametersSchema?: Record<string, any>;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  exampleParameters?: Record<string, any>;
}

/** What the last check of a connection found. */
export interface Checked {
  /** Absent while nobody knows, which isn't "not connected". */
  connected?: boolean;
  message?: string;
  /** `server` or `agents`. Absent when a controller checks, and on older servers. */
  checkedBy?: string;
  checkedAt?: string;
}

/** Whether the usage of the workloads in a cluster can be read. */
export interface ClusterMetrics {
  cluster: string;
  /** `agent` for the backend that the agent asks, `central` for that of the Atelier. */
  source: string;
  type?: string;
  connected?: boolean;
  message?: string;
  checkedAt?: string;
}

export interface AtelierSummary {
  name: string;
  /** The metrics backend in use; older servers omit it. Read it through metricsSource(). */
  metricsSource?: Checked & { type: string; url: string; preset?: string; clusters?: ClusterMetrics[] };
  /** Of spec.prometheus; not connected when Prometheus is not the backend. */
  prometheusUrl: string;
  prometheusConnected?: boolean;
  gitProviderType: string;
  /** Absent while nobody knows. */
  gitProviderConnected?: boolean;
  /** Why Git is not connected, or what needs attention although it is; older servers omit both. Read them through gitConnectionNotice(). */
  gitProviderReason?: string;
  gitProviderMessage?: string;
  argoCDEnabled: boolean;
  argoCDConnected: boolean;
  /** Sartor may read the resources of Flux; older servers omit it. */
  fluxEnabled?: boolean;
  openCostEnabled: boolean;
  openCostConnected: boolean;
  openCostUrl?: string;
  managedTailorings: number;
  batchMode: boolean;
}

/**
 * How the metrics endpoint reduces the pods of a workload at each step: the
 * busiest pod (max), the average pod (avg) or all pods together (sum).
 */
export const METRICS_AGGREGATIONS = ['max', 'avg', 'sum'] as const;
export type MetricsAggregation = (typeof METRICS_AGGREGATIONS)[number];

/** Seconds since the epoch; cores for CPU, MiB for memory. */
export interface UsagePoint {
  timestamp: number;
  value: number;
}

/**
 * A response of the metrics endpoint. Without `aggregation` the server answers
 * with a bare array of the busiest pod's points (as servers that predate the
 * parameter always do); aggregation is then undefined, whatever was requested.
 */
export interface UsageSeries {
  aggregation?: MetricsAggregation;
  /** Steps where no pod had samples (value null) are left out. */
  points: UsagePoint[];
  /** Pods with samples at each step; empty when the server sent none. */
  podCount: UsagePoint[];
  /** Steps between the runs of a job, or where no pod had samples for long. Absent from servers that don't tell them from missed scrapes. */
  gaps?: number[];
  /** "cores" or "MiB". */
  unit?: string;
  /** CPU only, a Go duration such as "5m0s". */
  rateWindow?: string;
  stepSeconds?: number;
  /** Why there are no points, when no pod has samples in the window. */
  reason?: string;
}

function usagePoints(raw: unknown): UsagePoint[] {
  const byTimestamp = new Map<number, number>();
  for (const item of asList(raw)) {
    const p = asRecord(item);
    const timestamp = optionalNumber(p.timestamp);
    const value = optionalNumber(p.value);
    if (timestamp !== undefined && value !== undefined && value >= 0) byTimestamp.set(timestamp, value);
  }
  return [...byTimestamp.entries()].sort(([a], [b]) => a - b).map(([timestamp, value]) => ({ timestamp, value }));
}

/** Coerces the `data` of a metrics response (legacy array or UsageSeriesResponse) into UsageSeries, dropping malformed points. */
export function normalizeUsageSeries(raw: unknown): UsageSeries {
  if (Array.isArray(raw)) return { points: usagePoints(raw), podCount: [] };
  const r = asRecord(raw);
  const aggregation = METRICS_AGGREGATIONS.find((a) => a === (typeof r.aggregation === 'string' ? r.aggregation.trim().toLowerCase() : ''));
  const series: UsageSeries = { aggregation, points: usagePoints(r.points), podCount: usagePoints(r.podCount) };
  const gaps = asList(r.points)
    .map(asRecord)
    .filter((p) => p.gap === true && optionalNumber(p.value) === undefined)
    .map((p) => optionalNumber(p.timestamp))
    .filter((t) => t !== undefined);
  if (gaps.length > 0) series.gaps = gaps;
  setIfDefined(series, 'unit', nonEmptyString(r.unit));
  setIfDefined(series, 'rateWindow', nonEmptyString(r.rateWindow));
  setIfDefined(series, 'stepSeconds', nonNegative(r.stepSeconds));
  setIfDefined(series, 'reason', nonEmptyString(r.reason));
  return series;
}

/** Where a calculation step's number comes from. */
export const EXPLANATION_BASES = ['total', 'averagePerPod', 'busiestPod', 'rule'] as const;
export type ExplanationBasis = (typeof EXPLANATION_BASES)[number];

/**
 * A number used or produced by a step. The server sends decimal strings in
 * millicores, bytes, percent or replicas; value is undefined when it sent an
 * empty one (a quantity that was not set).
 */
export interface ExplanationValue {
  value?: number;
  unit?: string;
}

export interface ExplanationInput extends ExplanationValue {
  name: string;
}

export interface ExplanationStep {
  key: string;
  label: string;
  /** undefined for a basis this UI does not know. */
  basis?: ExplanationBasis;
  inputs: ExplanationInput[];
  output?: ExplanationValue;
}

/** How one recommended value was calculated. */
export interface ValueDerivation {
  /** The recommended quantity, e.g. "100m"; undefined when none is recommended. */
  value?: string;
  steps: ExplanationStep[];
  /** Why there is no value. */
  reason?: string;
}

export interface ResourceExplanation {
  request: ValueDerivation;
  limit: ValueDerivation;
  /** How the autoscalers affected the request (status.scaling); undefined without autoscalers. */
  reason?: string;
}

/** A check of the server that a recommended value passed, or that changed it. */
export interface AppliedGuard {
  guard: string;
  resource?: string;
  /** The guard changed the value, which is then also a step. */
  clamped: boolean;
  message: string;
}

export interface ContainerExplanation {
  name: string;
  cpu: ResourceExplanation;
  memory: ResourceExplanation;
  /** What to act on or keep in mind about the recommendation; empty on older servers. */
  warnings: string[];
  guards: AppliedGuard[];
}

/** hpa, keda, vpa or none. */
export type ControllerKind = string;

export interface ControllerRef {
  kind: ControllerKind;
  name?: string;
  /** What a horizontal autoscaler scales on, e.g. "cpu Utilization". */
  metric?: string;
  targetUtilization?: number;
  updateMode?: string;
  controlledResources: string[];
  /** The containers a VPA controls the resource of, when not all of them. */
  containers: string[];
}

export interface FitEvidence {
  /** The highest P99/P50 ratio over the containers. */
  peakToBaseline?: number;
  container?: string;
  spikeThreshold?: number;
  /** undefined when unknown. */
  steady?: boolean;
}

export interface ResourceFit {
  currentController: ControllerRef;
  /** The current controller again when the server answers "same". */
  suggestedController: ControllerRef;
  change: boolean;
  reason?: string;
  evidence: FitEvidence;
}

export interface AutoscalingFit {
  /** The rule that suggests a change, or noChange. */
  rule?: string;
  cpu?: ResourceFit;
  memory?: ResourceFit;
}

export interface RecommendationExplanation {
  containers: ContainerExplanation[];
  strategy?: string;
  /** Of the recommendation policy, only what the steps do not say. */
  policy?: { source?: string; runtimeMemoryCap?: string };
  /** undefined when the server sent none (no container was analysed). */
  autoscalingFit?: AutoscalingFit;
  /** Why there is nothing to explain, from the explanation endpoint. */
  reason?: string;
}

const isObject = (raw: unknown): raw is Record<string, unknown> => !!raw && typeof raw === 'object' && !Array.isArray(raw);

function explanationValue(raw: unknown): ExplanationValue | undefined {
  if (!isObject(raw)) return undefined;
  const out: ExplanationValue = {};
  setIfDefined(out, 'value', optionalNumber(raw.value));
  setIfDefined(out, 'unit', nonEmptyString(raw.unit));
  return out;
}

function explanationSteps(raw: unknown): ExplanationStep[] {
  return asList(raw)
    .filter(isObject)
    .map((r, i) => {
      const step: ExplanationStep = {
        key: nonEmptyString(r.key) ?? `step-${i}`,
        label: nonEmptyString(r.label) ?? nonEmptyString(r.key) ?? `Step ${i + 1}`,
        inputs: asList(r.inputs)
          .filter(isObject)
          .map((input, j) => ({ ...explanationValue(input), name: nonEmptyString(input.name) ?? `input ${j + 1}` })),
      };
      setIfDefined(step, 'basis', EXPLANATION_BASES.find((b) => b === r.basis));
      setIfDefined(step, 'output', explanationValue(r.output));
      return step;
    });
}

function valueDerivation(raw: unknown): ValueDerivation {
  const r = asRecord(raw);
  const out: ValueDerivation = { steps: explanationSteps(r.steps) };
  setIfDefined(out, 'value', quantityString(r.value));
  setIfDefined(out, 'reason', nonEmptyString(r.reason));
  return out;
}

function resourceExplanation(raw: unknown): ResourceExplanation {
  const r = asRecord(raw);
  const out: ResourceExplanation = { request: valueDerivation(r.request), limit: valueDerivation(r.limit) };
  setIfDefined(out, 'reason', nonEmptyString(r.reason));
  return out;
}

function controllerRef(raw: unknown): ControllerRef {
  const r = asRecord(raw);
  const ref: ControllerRef = {
    kind: nonEmptyString(r.kind)?.toLowerCase() ?? 'none',
    controlledResources: asList(r.controlledResources).map(nonEmptyString).filter((x): x is string => !!x),
    containers: asList(r.containers).map(nonEmptyString).filter((x): x is string => !!x),
  };
  setIfDefined(ref, 'name', nonEmptyString(r.name));
  setIfDefined(ref, 'metric', nonEmptyString(r.metric));
  setIfDefined(ref, 'targetUtilization', optionalNumber(r.targetUtilization));
  setIfDefined(ref, 'updateMode', nonEmptyString(r.updateMode));
  return ref;
}

const sameController = (a: ControllerRef, b: ControllerRef) => a.kind === b.kind && (a.name ?? '') === (b.name ?? '');

function resourceFit(raw: unknown): ResourceFit | undefined {
  if (!isObject(raw) || !isObject(raw.currentController)) return undefined;
  const current = controllerRef(raw.currentController);
  const same = typeof raw.suggestedController === 'string' && raw.suggestedController.trim().toLowerCase() === 'same';
  const suggested = same || !isObject(raw.suggestedController) ? current : controllerRef(raw.suggestedController);
  const e = asRecord(raw.evidence);
  const evidence: FitEvidence = {};
  setIfDefined(evidence, 'peakToBaseline', optionalNumber(e.peakToBaseline));
  setIfDefined(evidence, 'container', nonEmptyString(e.container));
  setIfDefined(evidence, 'spikeThreshold', optionalNumber(e.spikeThreshold));
  setIfDefined(evidence, 'steady', typeof e.steady === 'boolean' ? e.steady : undefined);
  const fit: ResourceFit = {
    currentController: current,
    suggestedController: suggested,
    change: same ? false : typeof raw.change === 'boolean' ? raw.change : !sameController(current, suggested),
    evidence,
  };
  setIfDefined(fit, 'reason', nonEmptyString(raw.reason));
  return fit;
}

/**
 * Coerces status.lastAnalysis.explanation, or the data of the explanation
 * endpoint, into RecommendationExplanation.
 */
export function normalizeExplanation(raw: unknown): RecommendationExplanation {
  const r = asRecord(raw);
  const containers = asList(r.containers)
    .filter(isObject)
    .map((c) => ({
      name: nonEmptyString(c.name) ?? '',
      cpu: resourceExplanation(c.cpu),
      memory: resourceExplanation(c.memory),
      warnings: asList(c.warnings).flatMap((w) => nonEmptyString(w) ?? []),
      guards: asList(c.guards)
        .map(asRecord)
        .flatMap((g) => {
          const message = nonEmptyString(g.message);
          return message ? { guard: nonEmptyString(g.guard) ?? '', resource: nonEmptyString(g.resource), clamped: g.clamped === true, message } : [];
        }),
    }));
  const explanation: RecommendationExplanation = { containers };
  setIfDefined(explanation, 'strategy', nonEmptyString(r.strategy));
  if (isObject(r.policy)) explanation.policy = { source: nonEmptyString(r.policy.source), runtimeMemoryCap: nonEmptyString(r.policy.runtimeMemoryCap) };
  setIfDefined(explanation, 'reason', nonEmptyString(r.reason));
  if (isObject(r.autoscalingFit)) {
    const fit: AutoscalingFit = {};
    setIfDefined(fit, 'rule', nonEmptyString(r.autoscalingFit.rule));
    setIfDefined(fit, 'cpu', resourceFit(r.autoscalingFit.cpu));
    setIfDefined(fit, 'memory', resourceFit(r.autoscalingFit.memory));
    if (fit.cpu || fit.memory) explanation.autoscalingFit = fit;
  }
  return explanation;
}

export const EXPLANATION_NOT_RECORDED = 'The last analysis did not record an explanation; it is recorded from the next analysis on.';

/** status.lastAnalysis.explanation of a Tailoring; undefined for analyses that predate it. */
export function embeddedExplanation(tailoring: unknown): RecommendationExplanation | undefined {
  const raw = asRecord(asRecord(asRecord(tailoring).status).lastAnalysis).explanation;
  return isObject(raw) ? normalizeExplanation(raw) : undefined;
}

/** Values use the units of the metrics endpoint: cores for CPU, MiB for memory. */
export interface PrometheusForecast {
  history: Array<{ timestamp: number; value: number }>;
  forecast: Array<{ timestamp: number; value: number; lower: number; upper: number }>;
  level: number;
  model: string;
  sampleInterval: number | string;
  fallbackReason?: string;
}

/** The server does not have the requested endpoint (it predates it). */
export class EndpointUnavailableError extends Error {
  constructor(message = 'This needs a newer Sartor server version.') {
    super(message);
    this.name = 'EndpointUnavailableError';
  }
}

/** The server rejected the request's parameters (HTTP 400). */
export class BadRequestError extends Error {
  constructor(message = 'The server rejected the request.') {
    super(message);
    this.name = 'BadRequestError';
  }
}

/** CPU request change in cores, summed over containers and multiplied by replicas. */
export interface CpuSavings {
  /** Sum of request decreases (current above recommended). */
  reclaimableCores: number;
  /** Sum of request increases (recommended above current). */
  increaseCores: number;
  /** reclaimableCores - increaseCores. */
  netCores: number;
  /** Current requests x replicas of the included Tailorings; undefined from a server that predates it. */
  totalRequestedCores?: number;
  /** netCores as a percentage of totalRequestedCores, negative for a net increase; undefined when the total is zero or the server predates it. */
  netPercent?: number;
}

/** Memory request change in GiB, summed over containers and multiplied by replicas. */
export interface MemorySavings {
  reclaimableGiB: number;
  increaseGiB: number;
  netGiB: number;
  totalRequestedGiB?: number;
  netPercent?: number;
}

/** Cost of the request change, in the currency of the prices. */
export interface CostSavings {
  reclaimablePerHour: number;
  increasePerHour: number;
  netPerHour: number;
  reclaimablePerMonth: number;
  increasePerMonth: number;
  netPerMonth: number;
}

export interface SavingsAmounts {
  cpu: CpuSavings;
  memory: MemorySavings;
  /** Only present when the server has a price, from the request or the Atelier. */
  cost?: CostSavings;
}

/** The prices behind the cost figures. A resource without a price is not counted. */
export interface SavingsPricing {
  cpuPricePerCoreHour?: number;
  memPricePerGiBHour?: number;
  /** "static" for the built-in list prices, "opencost", or "override" for prices set by the user. */
  source?: string;
  provider?: string;
  region?: string;
  /** ISO code; undefined when the source does not report one. */
  currency?: string;
  /** Day the prices were read or computed. */
  asOf?: string;
  /** Why a price is missing or comes from another source than the configured one. */
  note?: string;
}

/** Kubernetes quantities as serialized by the server, e.g. "250m", "512Mi". */
function finiteNumber(value: unknown): number {
  const n = typeof value === 'string' && value.trim() !== '' ? Number(value) : value;
  return typeof n === 'number' && Number.isFinite(n) ? n : 0;
}

function optionalNumber(value: unknown): number | undefined {
  if (value === undefined || value === null) return undefined;
  const n = typeof value === 'string' && value.trim() !== '' ? Number(value) : value;
  return typeof n === 'number' && Number.isFinite(n) ? n : undefined;
}

function count(value: unknown): number {
  return Math.max(0, Math.round(finiteNumber(value)));
}

function nonNegative(value: unknown): number | undefined {
  const n = optionalNumber(value);
  return n !== undefined && n >= 0 ? n : undefined;
}

export function asRecord(value: unknown): Record<string, unknown> {
  return value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : {};
}

export function asList(value: unknown): unknown[] {
  return Array.isArray(value) ? value : [];
}

function setIfDefined<T extends object, K extends keyof T>(target: T, key: K, value: T[K] | undefined) {
  if (value !== undefined) target[key] = value;
}

const HOURS_PER_MONTH = 730;

function normalizeCost(raw: unknown): CostSavings | undefined {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return undefined;
  const cost = asRecord(raw);
  const perHour = (name: string) => finiteNumber(cost[`${name}PerHour`]);
  const perMonth = (name: string) => optionalNumber(cost[`${name}PerMonth`]) ?? perHour(name) * HOURS_PER_MONTH;
  return {
    reclaimablePerHour: perHour('reclaimable'),
    increasePerHour: perHour('increase'),
    netPerHour: perHour('net'),
    reclaimablePerMonth: perMonth('reclaimable'),
    increasePerMonth: perMonth('increase'),
    netPerMonth: perMonth('net'),
  };
}

export function normalizePricing(raw: unknown): SavingsPricing | undefined {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return undefined;
  const r = asRecord(raw);
  const pricing: SavingsPricing = {};
  for (const key of ['cpuPricePerCoreHour', 'memPricePerGiBHour'] as const) setIfDefined(pricing, key, nonNegative(r[key]));
  for (const key of ['source', 'provider', 'region', 'currency', 'asOf', 'note'] as const) setIfDefined(pricing, key, nonEmptyString(r[key]));
  return pricing;
}

export function normalizeAmounts(raw: unknown): SavingsAmounts {
  const r = asRecord(raw);
  const cpu = asRecord(r.cpu);
  const memory = asRecord(r.memory);
  const amounts: SavingsAmounts = {
    cpu: {
      reclaimableCores: finiteNumber(cpu.reclaimableCores),
      increaseCores: finiteNumber(cpu.increaseCores),
      netCores: finiteNumber(cpu.netCores),
    },
    memory: {
      reclaimableGiB: finiteNumber(memory.reclaimableGiB),
      increaseGiB: finiteNumber(memory.increaseGiB),
      netGiB: finiteNumber(memory.netGiB),
    },
  };
  setIfDefined(amounts.cpu, 'totalRequestedCores', nonNegative(cpu.totalRequestedCores));
  setIfDefined(amounts.cpu, 'netPercent', optionalNumber(cpu.netPercent));
  setIfDefined(amounts.memory, 'totalRequestedGiB', nonNegative(memory.totalRequestedGiB));
  setIfDefined(amounts.memory, 'netPercent', optionalNumber(memory.netPercent));
  setIfDefined(amounts, 'cost', normalizeCost(r.cost));
  return amounts;
}

export const WORKLOAD_DIRECTIONS = ['over', 'under', 'unchanged', 'mixed'] as const;
export type WorkloadDirection = (typeof WORKLOAD_DIRECTIONS)[number];

export const AUTOSCALER_KINDS = ['HPA', 'KEDA', 'VPA'] as const;
/** Values of the autoscalerKind filter; "none" selects workloads without autoscalers. */
export const AUTOSCALER_FILTERS = [...AUTOSCALER_KINDS, 'none'] as const;
export type AutoscalerFilter = (typeof AUTOSCALER_FILTERS)[number];

export const EXCLUDED_REASONS = ['noAnalysis', 'targetNotFound', 'noReplicas', 'noCurrentRequest'] as const;

export const MAX_WORKLOADS_LIMIT = 500;
export const DEFAULT_WORKLOADS_LIMIT = 50;

/** CPU request change of one workload in cores; a field is null when the server sent no usable number. */
export interface WorkloadCpu {
  currentPerPodCores: number | null;
  recommendedPerPodCores: number | null;
  totalRequestedCores: number | null;
  totalRecommendedCores: number | null;
  reclaimableCores: number | null;
  increaseCores: number | null;
  /** totalRequested - totalRecommended: positive frees requests. */
  netCores: number | null;
  /** netCores as a percentage of totalRequestedCores; null when that is zero. */
  netPercent: number | null;
}

export interface WorkloadMemory {
  currentPerPodGiB: number | null;
  recommendedPerPodGiB: number | null;
  totalRequestedGiB: number | null;
  totalRecommendedGiB: number | null;
  reclaimableGiB: number | null;
  increaseGiB: number | null;
  netGiB: number | null;
  netPercent: number | null;
}

/** What the workload of a Tailoring requests, and what its recommendation would change. */
export interface WorkloadSavingsRow extends JobTime {
  cluster: string;
  /** The page of the workload. */
  path?: string;
  /** The workload as the API v2 names it. */
  ref?: WorkloadRef;
  /** Namespace of the Tailoring. */
  namespace: string;
  tailoring: string;
  workloadKind: string;
  workloadName: string;
  workloadNamespace: string;
  included: boolean;
  /** noAnalysis, targetNotFound, noReplicas or noCurrentRequest (or a newer reason); null when included. */
  excludedReason: string | null;
  /** null for jobs. */
  replicas: number | null;
  direction: WorkloadDirection | null;
  /** null for excluded rows. */
  cpu: WorkloadCpu | null;
  memory: WorkloadMemory | null;
  cost?: CostSavings;
  autoscalerKinds: string[];
  autoscalerConflicts: number;
  /** A percentage target of an autoscaler can become a fixed value. */
  convertible?: boolean;
}

function nullableNumber(value: unknown): number | null {
  return optionalNumber(value) ?? null;
}

function normalizeWorkloadCpu(raw: unknown): WorkloadCpu | null {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const r = asRecord(raw);
  return {
    currentPerPodCores: nullableNumber(r.currentPerPodCores),
    recommendedPerPodCores: nullableNumber(r.recommendedPerPodCores),
    totalRequestedCores: nullableNumber(r.totalRequestedCores),
    totalRecommendedCores: nullableNumber(r.totalRecommendedCores),
    reclaimableCores: nullableNumber(r.reclaimableCores),
    increaseCores: nullableNumber(r.increaseCores),
    netCores: nullableNumber(r.netCores),
    netPercent: nullableNumber(r.netPercent),
  };
}

function normalizeWorkloadMemory(raw: unknown): WorkloadMemory | null {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const r = asRecord(raw);
  return {
    currentPerPodGiB: nullableNumber(r.currentPerPodGiB),
    recommendedPerPodGiB: nullableNumber(r.recommendedPerPodGiB),
    totalRequestedGiB: nullableNumber(r.totalRequestedGiB),
    totalRecommendedGiB: nullableNumber(r.totalRecommendedGiB),
    reclaimableGiB: nullableNumber(r.reclaimableGiB),
    increaseGiB: nullableNumber(r.increaseGiB),
    netGiB: nullableNumber(r.netGiB),
    netPercent: nullableNumber(r.netPercent),
  };
}

/** Known kinds in the server's order and spelling, then other kinds as reported; duplicates and non-strings dropped. */
export function normalizeAutoscalerKinds(raw: unknown): string[] {
  const seen = new Set<string>();
  for (const value of asList(raw)) {
    const text = nonEmptyString(value);
    if (!text) continue;
    const known = AUTOSCALER_KINDS.find((k) => k.toLowerCase() === text.toLowerCase());
    seen.add(known ?? text);
  }
  const rank = (k: string) => {
    const i = (AUTOSCALER_KINDS as readonly string[]).indexOf(k);
    return i < 0 ? AUTOSCALER_KINDS.length : i;
  };
  return [...seen].sort((a, b) => rank(a) - rank(b) || a.localeCompare(b));
}

function enumValue<T extends string>(value: unknown, allowed: readonly T[]): T | null {
  if (typeof value !== 'string') return null;
  return allowed.find((a) => a.toLowerCase() === value.trim().toLowerCase()) ?? null;
}

export function normalizeWorkloadRow(raw: unknown): WorkloadSavingsRow {
  const r = asRecord(raw);
  const included = r.included === true;
  const replicas = optionalNumber(r.replicas);
  const row: WorkloadSavingsRow = {
    cluster: nonEmptyString(r.cluster) ?? '',
    namespace: nonEmptyString(r.namespace) ?? '',
    tailoring: nonEmptyString(r.tailoring) ?? '',
    workloadKind: nonEmptyString(r.workloadKind) ?? '',
    workloadName: nonEmptyString(r.workloadName) ?? '',
    workloadNamespace: nonEmptyString(r.workloadNamespace) ?? '',
    included,
    excludedReason: included ? null : (nonEmptyString(r.excludedReason) ?? null),
    replicas: replicas !== undefined && replicas >= 0 ? Math.round(replicas) : null,
    direction: enumValue(r.direction, WORKLOAD_DIRECTIONS),
    cpu: normalizeWorkloadCpu(r.cpu),
    memory: normalizeWorkloadMemory(r.memory),
    autoscalerKinds: normalizeAutoscalerKinds(r.autoscalerKinds),
    autoscalerConflicts: count(r.autoscalerConflicts),
  };
  setIfDefined(row, 'path', nonEmptyString(r.path));
  setIfDefined(row, 'podSecondsPerDay', nonNegative(r.podSecondsPerDay));
  setIfDefined(row, 'cost', normalizeCost(r.cost));
  return row;
}

export const FLEET_SCOPES = ['managed', 'all'] as const;
/** Workloads with a Tailoring, or every pod the metrics backend knows. */
export type FleetScope = (typeof FLEET_SCOPES)[number];

export const FLEET_WINDOWS = ['168h', '336h', '720h'] as const;
export type FleetWindow = (typeof FLEET_WINDOWS)[number];

export interface FleetQuery {
  window: FleetWindow;
  scope: FleetScope;
  clusters: string[];
  namespaces: string[];
}

/** One value per timestamp; null where there is no data. */
export type FleetValues = Array<number | null>;

export interface FleetResource {
  requested: FleetValues;
  limits: FleetValues;
  /** The average over the step that ends at the timestamp. */
  usage: FleetValues;
  /** Requested with each day's recommendations applied; undefined when none are recorded in the window. */
  recommended?: FleetValues;
  /** At the last timestamp; undefined when unknown. */
  containersWithoutLimit?: number;
}

export interface FleetSeriesError {
  resource: string;
  series: string;
  message: string;
}

/** A pull or merge request of Sartor that was merged in the window. */
export interface FleetEvent {
  /** When it was merged, in Unix seconds; requests drop later, once it is deployed. */
  time: number;
  provider: string;
  number?: number;
  url?: string;
  cluster: string;
  /** Namespace and name of the Tailoring. */
  namespace: string;
  tailoring: string;
  /** Only without a Tailoring. */
  path?: string;
  /** Change of the requests over all replicas, negative when they shrink; undefined when unknown. */
  cpuCores?: number;
  memoryGiB?: number;
  /** What was observed after the rollout, e.g. "Verified" or "Regressed"; only from servers that check it. */
  verification?: string;
}

/** Running total of the request decreases since the start of the window; null before every change is recorded. */
export interface FleetSavings {
  cpuCores: FleetValues;
  memoryGiB: FleetValues;
  /** What the freed requests cost in a month, at today's prices for every step; undefined without a price. */
  costPerMonth?: FleetValues;
  pricing?: SavingsPricing;
  /** "merged" counts every merged change; "verified" only those that passed the check after the rollout. Both count from the merge. */
  basis: string;
}

/** GET /api/v1/analytics/fleet: totals over all replicas, CPU in cores and memory in GiB. */
export interface FleetReport {
  coverage?: Coverage;
  scope: FleetScope;
  /** Workloads with a Tailoring that match the filters, in both scopes. */
  workloads: number;
  /** Matching Tailorings whose workload is not in the totals. */
  excluded: { notAnalyzed: number; invalidTarget: number; targetNotFound: number };
  stepSeconds: number;
  /** false when the metrics source cannot total a fleet. */
  supported: boolean;
  /** Some of the window was not read in time and is null; repeating the request gets it. */
  partial: boolean;
  /** First step with data, in Unix seconds; undefined without data and while partial. */
  dataFrom?: number;
  timestamps: number[];
  cpu?: FleetResource;
  memory?: FleetResource;
  /** First step with a recommended value; undefined without any and while partial. */
  recommendedFrom?: number;
  /** Oldest first; undefined from a server that does not record merges. */
  events?: FleetEvent[];
  /** Since when every change is recorded; events before it can be incomplete. */
  eventsFrom?: number;
  savings?: FleetSavings;
  errors: FleetSeriesError[];
  notCovered?: string[];
}

function unixSeconds(value: unknown): number | undefined {
  if (typeof value !== 'string') return undefined;
  const ms = Date.parse(value);
  return Number.isNaN(ms) ? undefined : ms / 1000;
}

function normalizeFleetValues(raw: unknown, length: number, parse = nonNegative): FleetValues {
  const values = asList(raw);
  return Array.from({ length }, (_, i) => parse(values[i]) ?? null);
}

function httpUrl(value: unknown): string | undefined {
  const text = nonEmptyString(value);
  return text && /^https?:\/\//i.test(text) ? text : undefined;
}

/** The workload of a change without a Tailoring. */
function workloadOf(change: Record<string, unknown>): { name: string; path: string } | undefined {
  const w = asRecord(change.workload);
  const [cluster, namespace, kind, name] = [w.cluster, w.namespace, w.kind, w.name].map(nonEmptyString);
  if (!cluster || !namespace || !kind || !name) return undefined;
  return { name, path: workloadPath({ cluster, namespace, kind, name, group: nonEmptyString(w.group), component: nonEmptyString(w.component) }) };
}

function normalizeFleetEvent(raw: unknown): FleetEvent | undefined {
  const r = asRecord(raw);
  const time = unixSeconds(r.time);
  if (time === undefined || (r.type !== undefined && r.type !== 'merged')) return undefined;
  const event: FleetEvent = {
    time,
    provider: nonEmptyString(r.provider) ?? '',
    cluster: nonEmptyString(r.cluster) ?? '',
    namespace: nonEmptyString(r.namespace) ?? '',
    tailoring: nonEmptyString(r.tailoring) ?? workloadOf(r)?.name ?? '',
  };
  setIfDefined(event, 'path', workloadOf(r)?.path);
  setIfDefined(event, 'number', count(r.number) || undefined);
  setIfDefined(event, 'url', httpUrl(r.url));
  setIfDefined(event, 'cpuCores', optionalNumber(r.cpuCores));
  setIfDefined(event, 'memoryGiB', optionalNumber(r.memoryGiB));
  setIfDefined(event, 'verification', nonEmptyString(r.verification));
  return event;
}

function normalizeFleetSavings(raw: unknown, length: number): FleetSavings | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  const r = asRecord(raw);
  const savings: FleetSavings = {
    cpuCores: normalizeFleetValues(r.cpuCores, length, optionalNumber),
    memoryGiB: normalizeFleetValues(r.memoryGiB, length, optionalNumber),
    basis: nonEmptyString(r.basis) ?? 'merged',
  };
  if (Array.isArray(r.costPerMonth)) savings.costPerMonth = normalizeFleetValues(r.costPerMonth, length, optionalNumber);
  setIfDefined(savings, 'pricing', normalizePricing(r.pricing));
  return savings;
}

function normalizeFleetResource(raw: unknown, length: number): FleetResource | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  const r = asRecord(raw);
  const resource: FleetResource = {
    requested: normalizeFleetValues(r.requested, length),
    limits: normalizeFleetValues(r.limits, length),
    usage: normalizeFleetValues(r.usage, length),
  };
  if (Array.isArray(r.recommended)) resource.recommended = normalizeFleetValues(r.recommended, length);
  setIfDefined(resource, 'containersWithoutLimit', nonNegative(r.containersWithoutLimit));
  return resource;
}

/** Only sent to callers that don't see everything. */
function coverageOf(raw: unknown): Coverage | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  const r = asRecord(raw);
  return { clusters: count(r.clusters), namespaces: count(r.namespaces) };
}

/** Coerces a fleet response into FleetReport, tolerating missing or malformed fields. */
export function normalizeFleet(raw: unknown): FleetReport {
  const r = asRecord(raw);
  const timestamps = asList(r.timestamps).map(finiteNumber);
  const excluded = asRecord(r.excluded);
  const hours = /^(\d+)h$/.exec(typeof r.step === 'string' ? r.step : '');
  const report: FleetReport = {
    coverage: coverageOf(r.coverage),
    scope: r.scope === 'all' ? 'all' : 'managed',
    workloads: count(r.workloads),
    excluded: { notAnalyzed: count(excluded.notAnalyzed), invalidTarget: count(excluded.invalidTarget), targetNotFound: count(excluded.targetNotFound) },
    stepSeconds: hours ? Number(hours[1]) * 3600 : timestamps.length > 1 ? timestamps[1] - timestamps[0] : 3600,
    supported: r.supported === true,
    partial: r.partial === true,
    timestamps,
    errors: asList(r.errors).map((e) => {
      const error = asRecord(e);
      return {
        resource: nonEmptyString(error.resource) ?? '',
        series: nonEmptyString(error.series) ?? '',
        message: nonEmptyString(error.message) ?? '',
      };
    }),
  };
  setIfDefined(report, 'dataFrom', unixSeconds(r.dataFrom));
  setIfDefined(report, 'cpu', normalizeFleetResource(r.cpu, timestamps.length));
  setIfDefined(report, 'memory', normalizeFleetResource(r.memory, timestamps.length));
  setIfDefined(report, 'recommendedFrom', unixSeconds(r.recommendedFrom));
  setIfDefined(report, 'eventsFrom', unixSeconds(r.eventsFrom));
  if (Array.isArray(r.events)) {
    report.events = r.events
      .map(normalizeFleetEvent)
      .filter((e) => e !== undefined)
      .sort((a, b) => a.time - b.time);
  }
  setIfDefined(report, 'savings', normalizeFleetSavings(r.savings, timestamps.length));
  const notCovered = asList(r.notCovered).filter((c): c is string => typeof c === 'string' && c.length > 0);
  if (notCovered.length > 0) report.notCovered = notCovered;
  return report;
}

/** One merged pull or merge request and what was seen after its rollout. */
export interface VerifiedChange {
  /** The page of the workload; only without a Tailoring. */
  path?: string;
  cluster: string;
  /** Namespace and name of the Tailoring. */
  namespace: string;
  tailoring: string;
  provider: string;
  prNumber?: number;
  prUrl?: string;
  /** An agent applied it, so there is no pull request. */
  inCluster?: boolean;
  changeId?: string;
  /** AwaitingRollout, Observing, Verified, Regressed or Inconclusive; other values as sent. */
  phase: string;
  message?: string;
  mergedAt?: string;
  observeUntil?: string;
  /**
   * Decrease of the requests x replicas, negative when they grew; undefined when unknown.
   * Of a verified change only what is still in place, of the others what was written.
   */
  cpuCores?: number;
  memoryGiB?: number;
}

/** GET /api/v1/analytics/verified-savings: decreases are positive. */
export interface VerifiedSavingsReport {
  coverage?: Coverage;
  /** Verified changes only. */
  totals: { cpuCores: number; memoryGiB: number; costPerMonth?: number };
  pricing?: SavingsPricing;
  /** Newest merge first. */
  changes: VerifiedChange[];
}

export function normalizeVerifiedSavings(raw: unknown): VerifiedSavingsReport {
  const r = asRecord(raw);
  const totals = asRecord(r.totals);
  return {
    coverage: coverageOf(r.coverage),
    totals: {
      cpuCores: finiteNumber(totals.cpuCores),
      memoryGiB: finiteNumber(totals.memoryGiB),
      costPerMonth: optionalNumber(asRecord(totals.cost).netPerMonth),
    },
    pricing: normalizePricing(r.pricing),
    changes: asList(r.changes)
      .map(asRecord)
      .map((c) => ({
        cluster: nonEmptyString(c.cluster) ?? '',
        namespace: nonEmptyString(c.namespace) ?? '',
        tailoring: nonEmptyString(c.tailoring) ?? workloadOf(c)?.name ?? '',
        path: workloadOf(c)?.path,
        provider: nonEmptyString(c.provider) ?? '',
        prNumber: optionalNumber(c.prNumber),
        prUrl: nonEmptyString(c.prUrl),
        ...(c.applyWith === 'agent' && { inCluster: true, changeId: nonEmptyString(c.changeId) }),
        phase: nonEmptyString(c.phase) ?? 'Unknown',
        message: nonEmptyString(c.message),
        mergedAt: nonEmptyString(c.mergedAt),
        observeUntil: nonEmptyString(c.observeUntil),
        cpuCores: optionalNumber(c.cpuCores),
        memoryGiB: optionalNumber(c.memoryGiB),
      })),
  };
}

/** What requests shrink, times the replicas; negative when they grow. */
export interface DiscoverySavings {
  cpuCores: number;
  memoryGiB: number;
  /** undefined without a price. */
  cost?: CostSavings;
}

export interface DiscoveryWorkload extends DiscoverySavings, JobTime {
  namespace: string;
  kind: string;
  name: string;
  /** 0 for jobs. */
  replicas: number;
  requestedCpuCores: number;
  requestedMemoryGiB: number;
  /** underProvisioned, overProvisioned, ok or unknown. */
  provisioning: string;
  /** OOM-killed or throttled: counts only with what it needs more. */
  protected: boolean;
  /** Why it has too little, or that its signals are unavailable. */
  message?: string;
  notes: string[];
  /** provisioning, containers, signals and confidence where a Tailoring has them, for the helpers that read one. */
  status: Tailoring['status'];
  /** From the API v2, where a workload belongs to a cluster; the report of the API v1 has none. */
  cluster?: string;
  group?: string;
  component?: string;
  /** The Tailoring the API v2 already names for this workload. */
  tailoringRef?: { namespace: string; name: string };
}

export interface DiscoverySkipped {
  namespace: string;
  kind: string;
  name: string;
  /** noMetrics, scaledToZero, suspended, timeout or failed; other values as sent. */
  reason: string;
  message?: string;
  cluster?: string;
}

/** A code with its text. */
export interface GPUMessage {
  code: string;
  message: string;
}

export interface GPUCluster {
  /** Value of the cluster label; empty without one. */
  name: string;
  warnings: GPUMessage[];
}

/** The usage of a workload's GPUs in the analysis window. Shares are 0-1. */
export interface GPUUsage {
  migProfiles: string[];
  shared: boolean;
  /** false when only the coarser GPU utilization was available. */
  engineMetric: boolean;
  /** The oldest sample. */
  first?: string;
  coverage?: number;
  gpuHours?: number;
  /** Share of the time in which the GPUs were at least 5% active. */
  busyShare?: number;
  activityP99?: number;
  /** undefined when the exporter does not report the memory. */
  memoryPeakBytes?: number;
  memoryTotalBytes?: number;
  /** The most GPUs one pod used at the same time. */
  usedPerPod?: number;
  /** busyShare over the comparison window. */
  longerBusyShare?: number;
}

export interface GPURecommendation {
  /** idle, mostlyIdle, fewerGPUs, smallerGPU, mig, timeSlicing, neverRan, notMeasured or fits; other values as sent. */
  kind: string;
  message: string;
  gpusPerPod: number;
  model?: string;
  migProfile?: string;
  podsPerGPU?: number;
  /** As the server sends it; undefined when nothing is recommended. */
  confidence?: unknown;
  notes: string[];
  /** Instead of the recommendation, not in addition. */
  alternatives: GPURecommendation[];
}

export interface GPUWorkload {
  /** undefined without a cluster label. */
  cluster?: string;
  namespace: string;
  kind: string;
  name: string;
  /** undefined when unknown. */
  gpusPerPod?: number;
  pods: number;
  pendingPods: number;
  models: string[];
  usage?: GPUUsage;
  recommendation: GPURecommendation;
  /** The nodes the amount comes from. */
  nodes: string[];
  /** The workloads that have to change too. */
  together: Array<{ namespace: string; kind: string; name: string }>;
  /** Part of the savings; with a low confidence not in the totals. */
  perMonth?: number;
  currency?: string;
  /** Part of the efficiency gain, with the same exception. */
  gpuHoursPerMonth: number;
}

export interface GPUNode {
  cluster?: string;
  name: string;
  nodePool?: string;
  model?: string;
  gpus: number;
  machine?: string;
  /** own, machineType or estimated; undefined without a price. */
  priceBasis?: string;
  /** freed, smaller or stays. */
  outcome: string;
  target?: { machine: string; count: number };
  perMonth?: number;
  currency?: string;
  /** Why the node stays although its workloads need less. */
  blockedBy: GPUMessage[];
  notes: string[];
}

/** The GPUs of all clusters in the metrics. The amounts are for whole nodes, so they overlap with the CPU and memory savings. */
export interface GPUReport {
  clusters: GPUCluster[];
  /** What affects all clusters. */
  warnings: GPUMessage[];
  /** Without low confidence, except in the field that names it. currency is undefined for own prices only. */
  amounts: Array<{ currency?: string; perMonth: number; lowConfidencePerMonth: number }>;
  gpuHoursPerMonth: number;
  lowConfidenceGPUHoursPerMonth: number;
  nodes: GPUNode[];
  workloads: GPUWorkload[];
}

const messages = (raw: unknown): GPUMessage[] =>
  asList(raw)
    .map(asRecord)
    .flatMap((m) => {
      const message = nonEmptyString(m.message) ?? nonEmptyString(m.code);
      return message ? [{ code: nonEmptyString(m.code) ?? '', message }] : [];
    });

const strings = (raw: unknown): string[] => asList(raw).flatMap((v) => nonEmptyString(v) ?? []);

/** Zero is how the server writes that it doesn't know. */
const positive = (raw: unknown): number | undefined => optionalNumber(raw) || undefined;

function normalizeGPURecommendation(raw: unknown): GPURecommendation {
  const r = asRecord(raw);
  return {
    kind: nonEmptyString(r.kind) ?? 'unknown',
    message: nonEmptyString(r.message) ?? '',
    gpusPerPod: count(r.gpusPerPod),
    model: nonEmptyString(r.model),
    migProfile: nonEmptyString(r.migProfile),
    podsPerGPU: positive(r.podsPerGPU),
    confidence: r.confidence ?? undefined,
    notes: strings(r.notes),
    alternatives: asList(r.alternatives).map(normalizeGPURecommendation),
  };
}

function normalizeGPUUsage(raw: unknown): GPUUsage | undefined {
  if (!raw) return undefined;
  const r = asRecord(raw);
  return {
    migProfiles: strings(r.migProfiles),
    shared: r.shared === true,
    engineMetric: r.engineMetric !== false,
    first: nonEmptyString(r.first),
    coverage: nonNegative(r.coverage),
    gpuHours: nonNegative(r.gpuHours),
    busyShare: nonNegative(r.busyShare),
    activityP99: nonNegative(r.activityP99),
    memoryPeakBytes: positive(r.memoryPeakBytes),
    memoryTotalBytes: positive(r.memoryTotalBytes),
    usedPerPod: nonNegative(r.usedPerPod),
    longerBusyShare: nonNegative(r.longerBusyShare),
  };
}

function normalizeGPUNode(raw: unknown): GPUNode {
  const r = asRecord(raw);
  const machine = nonEmptyString(asRecord(r.target).machine);
  return {
    cluster: nonEmptyString(r.cluster),
    name: nonEmptyString(r.name) ?? '',
    nodePool: nonEmptyString(r.nodePool),
    model: nonEmptyString(r.model),
    gpus: count(r.gpus),
    machine: nonEmptyString(r.machine),
    priceBasis: nonEmptyString(r.priceBasis),
    outcome: nonEmptyString(r.outcome) ?? 'stays',
    target: machine ? { machine, count: Math.max(1, count(r.targetCount)) } : undefined,
    perMonth: positive(r.perMonth),
    currency: nonEmptyString(r.currency),
    blockedBy: messages(r.blockedBy),
    notes: strings(r.notes),
  };
}

/** undefined without GPUs in the metrics, and on servers that don't report them. */
export function normalizeGPUReport(raw: unknown): GPUReport | undefined {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return undefined;
  const r = asRecord(raw);
  const ref = (v: Record<string, unknown>) => ({ namespace: nonEmptyString(v.namespace) ?? '', kind: nonEmptyString(v.kind) ?? '', name: nonEmptyString(v.name) ?? '' });
  const efficiency = asRecord(r.efficiency);
  return {
    clusters: asList(r.clusters)
      .map(asRecord)
      .map((c) => ({ name: nonEmptyString(c.name) ?? '', warnings: messages(c.warnings) })),
    warnings: messages(r.warnings),
    amounts: asList(asRecord(r.savings).amounts)
      .map(asRecord)
      .map((a) => ({ currency: nonEmptyString(a.currency), perMonth: finiteNumber(a.perMonth), lowConfidencePerMonth: finiteNumber(a.lowConfidencePerMonth) })),
    gpuHoursPerMonth: finiteNumber(efficiency.gpuHoursPerMonth),
    lowConfidenceGPUHoursPerMonth: finiteNumber(efficiency.lowConfidenceGPUHoursPerMonth),
    nodes: asList(r.nodes).map(normalizeGPUNode),
    workloads: asList(r.workloads)
      .map(asRecord)
      .map((w) => ({
        ...ref(w),
        cluster: nonEmptyString(w.cluster),
        gpusPerPod: positive(w.gpusPerPod),
        pods: count(w.pods),
        pendingPods: count(w.pendingPods),
        models: strings(w.models),
        usage: normalizeGPUUsage(w.usage),
        recommendation: normalizeGPURecommendation(w.recommendation),
        nodes: strings(w.nodes),
        together: asList(w.together).map(asRecord).map(ref),
        perMonth: positive(w.perMonth),
        currency: nonEmptyString(w.currency),
        gpuHoursPerMonth: finiteNumber(w.gpuHoursPerMonth),
      })),
  };
}

/** GET /api/v1/discovery/report: all workloads of the cluster, with or without a Tailoring. */
export interface DiscoveryReport {
  coverage?: Coverage;
  schemaVersion: number;
  generatedAt?: string;
  cluster: string;
  window?: string;
  /** undefined when no workload could be compared with a longer window. */
  comparisonWindow?: string;
  /** Workloads are missing because the time ran out or a query failed. */
  partial: boolean;
  metricsSource?: string;
  totals: DiscoverySavings & {
    workloads: number;
    analyzed: number;
    underProvisioned: number;
    protected: number;
    signalsUnknown: number;
    requestedCpuCores: number;
    requestedMemoryGiB: number;
    /** Decreases that are not part of the other totals. */
    lowConfidence: DiscoverySavings & { workloads: number };
  };
  pricing?: SavingsPricing;
  /** Problems that affect the whole report. */
  warnings: string[];
  /** Largest saving first. */
  workloads: DiscoveryWorkload[];
  skipped: DiscoverySkipped[];
  /** undefined without GPUs in the metrics, and on older servers. */
  gpu?: GPUReport;
  /** When the last scan failed and this report is from the one before; only from the API v2. */
  failedAt?: string;
}

export function normalizeDiscoveryReport(raw: unknown): DiscoveryReport {
  const r = asRecord(raw);
  const totals = asRecord(r.totals);
  const low = asRecord(totals.lowConfidence);
  const savings = (v: Record<string, unknown>): DiscoverySavings => ({ cpuCores: finiteNumber(v.cpuCores), memoryGiB: finiteNumber(v.memoryGiB), cost: normalizeCost(v.cost) });
  const requested = (v: Record<string, unknown>) => ({ requestedCpuCores: finiteNumber(v.requestedCpuCores), requestedMemoryGiB: finiteNumber(v.requestedMemoryGiB) });
  const target = (v: Record<string, unknown>) => ({ namespace: nonEmptyString(v.namespace) ?? '', kind: nonEmptyString(v.kind) ?? '', name: nonEmptyString(v.name) ?? '' });
  const texts = (v: unknown) => asList(v).flatMap((t) => nonEmptyString(t) ?? []);
  return {
    schemaVersion: count(r.schemaVersion),
    generatedAt: nonEmptyString(r.generatedAt),
    cluster: nonEmptyString(r.cluster) ?? '',
    window: nonEmptyString(r.window),
    comparisonWindow: nonEmptyString(r.comparisonWindow),
    partial: r.partial === true,
    metricsSource: nonEmptyString(r.metricsSource),
    coverage: coverageOf(r.coverage),
    totals: {
      ...savings(totals),
      ...requested(totals),
      workloads: count(totals.workloads),
      analyzed: count(totals.analyzed),
      underProvisioned: count(totals.underProvisioned),
      protected: count(totals.protected),
      signalsUnknown: count(totals.signalsUnknown),
      lowConfidence: { ...savings(low), workloads: count(low.workloads) },
    },
    pricing: normalizePricing(r.pricing),
    warnings: texts(r.warnings),
    workloads: asList(r.workloads)
      .map(asRecord)
      .map((w) => ({
        ...target(w),
        ...savings(w),
        ...requested(w),
        replicas: count(w.replicas),
        podSecondsPerDay: nonNegative(w.podSecondsPerDay),
        provisioning: nonEmptyString(w.provisioning) ?? 'unknown',
        protected: w.protected === true,
        message: nonEmptyString(w.message),
        notes: texts(w.notes),
        status: normalizeTailoring({
          status: { provisioning: nonEmptyString(w.provisioning) ?? 'unknown', lastAnalysis: { containers: w.containers, signals: w.signals, confidence: w.confidence } },
        }).status,
      })),
    skipped: asList(r.skipped)
      .map(asRecord)
      .map((w) => ({ ...target(w), reason: nonEmptyString(w.reason) ?? 'unknown', message: nonEmptyString(w.message) })),
    gpu: normalizeGPUReport(r.gpu),
  };
}

/** All workloads that match a filter, or as many as are read. */
export interface WorkloadScan {
  items: Schemas['Workload'][];
  /** The same workloads, as the analytics count them. */
  rows: WorkloadSavingsRow[];
  /** Matching workloads on the server; more than rows.length when truncated. */
  total: number;
  truncated: boolean;
  /** Over all matching workloads, also when truncated. */
  totals: SavingsAmounts;
  /** The totals with every convertible target converted; only when the server filtered by convertible. */
  convertedTotals?: SavingsAmounts;
  pricing?: SavingsPricing;
}

/** A quantity as a string; numbers are stringified, anything else dropped. */
export function quantityString(value: unknown): string | undefined {
  if (typeof value === 'number') return Number.isFinite(value) ? String(value) : undefined;
  return nonEmptyString(value);
}

function normalizeRequirements(raw: unknown) {
  const r = asRecord(raw);
  const values = (v: unknown) => {
    if (!v || typeof v !== 'object' || Array.isArray(v)) return undefined;
    const q = asRecord(v);
    return { cpu: quantityString(q.cpu), memory: quantityString(q.memory) };
  };
  return { requests: values(r.requests), limits: values(r.limits) };
}

/**
 * Guarantees the object structure the detail page walks (metadata, spec,
 * status, lastAnalysis containers) so that a malformed response renders
 * empty values instead of throwing. Other fields are passed through.
 */
export function normalizeTailoring(raw: unknown): Tailoring {
  const r = asRecord(raw);
  const metadata = asRecord(r.metadata);
  const spec = asRecord(r.spec);
  const status = asRecord(r.status);
  const target = asRecord(spec.target);
  const fitProfileRef = asRecord(spec.fitProfileRef);
  const normalized = {
    ...r,
    metadata: {
      ...metadata,
      name: nonEmptyString(metadata.name) ?? '',
      namespace: nonEmptyString(metadata.namespace) ?? '',
    },
    spec: {
      ...spec,
      target: {
        ...target,
        kind: nonEmptyString(target.kind) ?? '',
        name: nonEmptyString(target.name) ?? '',
        namespace: nonEmptyString(target.namespace),
        cluster: nonEmptyString(target.cluster),
      },
      fitProfileRef: {
        ...fitProfileRef,
        name: nonEmptyString(fitProfileRef.name) ?? '',
        namespace: nonEmptyString(fitProfileRef.namespace),
      },
      writeBack: asRecord(spec.writeBack),
      paused: spec.paused === true,
    },
    status: {
      ...status,
      conditions: asList(status.conditions).filter((c) => c && typeof c === 'object'),
      prState: nonEmptyString(status.prState),
      prUrl: nonEmptyString(status.prUrl),
      prNumber: optionalNumber(status.prNumber),
      branchName: nonEmptyString(status.branchName),
    },
  } as unknown as Tailoring;
  if (status.lastAnalysis && typeof status.lastAnalysis === 'object' && !Array.isArray(status.lastAnalysis)) {
    const analysis = asRecord(status.lastAnalysis);
    normalized.status.lastAnalysis = {
      ...analysis,
      timestamp: nonEmptyString(analysis.timestamp) ?? '',
      containers: asList(analysis.containers)
        .filter((c) => c && typeof c === 'object' && !Array.isArray(c))
        .map((c) => {
          const container = asRecord(c);
          return {
            name: nonEmptyString(container.name) ?? '',
            current: normalizeRequirements(container.current),
            recommended: normalizeRequirements(container.recommended),
            p95CPU: quantityString(container.p95CPU),
            p99CPU: quantityString(container.p99CPU),
            p95Memory: quantityString(container.p95Memory),
            p99Memory: quantityString(container.p99Memory),
          };
        }),
    };
  } else {
    delete normalized.status.lastAnalysis;
  }
  return normalized;
}
