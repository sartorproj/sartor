import type { InfiniteData, QueryClient } from '@tanstack/react-query';
import { asList, asRecord, normalizeAmounts, type AtelierSummary, type Tailoring, type WorkloadSavingsRow, type WorkloadScan } from '../api';
import type { WorkloadRef } from '../paths';
import { sumSavings } from '../workloadReport';
import { workloadRow } from './adapters';
import type { Schemas } from './client';
import type { Settings } from './settings';

/** Answers of the API v2 for tests. */

export function workload(over: Partial<Schemas['Workload']> = {}): Schemas['Workload'] {
  const name = over.name ?? 'example-api';
  return {
    cluster: 'example-east',
    namespace: 'apps',
    group: 'apps',
    kind: 'Deployment',
    name,
    tailoring: { namespace: 'apps', name },
    fitProfile: 'balanced',
    fitProfileNamespace: 'apps',
    paused: false,
    targetFound: true,
    ready: { status: 'True', reason: 'Ready' },
    analyzed: { status: 'True', reason: 'AnalysisComplete' },
    lastAnalysis: '2026-01-05T10:00:00Z',
    consecutiveFailures: 0,
    containers: 1,
    replicas: 2,
    savings: {
      included: true,
      direction: 'over',
      cpu: { currentPerPodCores: 1, recommendedPerPodCores: 0.5, totalRequestedCores: 2, totalRecommendedCores: 1, reclaimableCores: 1, increaseCores: 0, netCores: 1, netPercent: 50 },
      memory: { currentPerPodGiB: 1, recommendedPerPodGiB: 0.5, totalRequestedGiB: 2, totalRecommendedGiB: 1, reclaimableGiB: 1, increaseGiB: 0, netGiB: 1, netPercent: 50 },
    },
    autoscalers: [],
    autoscalerConflicts: 0,
    ...over,
  };
}

/** Without `grants` it is the caller as older servers describe them. */
type AnyCaller = Omit<Schemas['Caller'], 'grants'> & Partial<Pick<Schemas['Caller'], 'grants'>>;

export const serverInfo = ({ caller = { role: 'viewer', authenticated: true }, ...over }: Partial<Omit<Schemas['ServerInfo'], 'caller'>> & { caller?: AnyCaller } = {}): Schemas['ServerInfo'] => ({
  version: '0.4.0',
  cluster: 'example-east',
  database: 'ready',
  missing: [],
  caller: caller as Schemas['Caller'],
  ...over,
});

export const cluster = (name: string, over: Partial<Schemas['Cluster']> = {}): Schemas['Cluster'] => ({ name, own: name === 'example-east', workloads: 1, openPullRequests: 0, changesWithoutGit: false, ...over });

export const agent = (state: Schemas['AgentState'], over: Partial<Schemas['Agent']> = {}): Schemas['Agent'] => ({ state, objects: 0, problems: [], missingCollectors: [], ...over });

export function scanOf(items: Schemas['Workload'][], over: Partial<WorkloadScan> = {}): WorkloadScan {
  const rows = items.map(workloadRow);
  return { items, rows, total: items.length, truncated: false, totals: sumSavings(rows), ...over };
}

export const scanOfRows = (rows: WorkloadSavingsRow[], over: Partial<WorkloadScan> = {}): WorkloadScan => ({
  items: [],
  rows,
  total: rows.length,
  truncated: false,
  totals: normalizeAmounts(undefined),
  ...over,
});

export const scalingTarget = (over: Partial<Schemas['AutoscalingTarget']> = {}): Schemas['AutoscalingTarget'] => ({
  autoscaler: { kind: 'HorizontalPodAutoscaler', name: 'example-api' },
  resource: 'cpu',
  before: { averageUtilization: 70 },
  after: { averageValue: '700m' },
  requestBase: '1',
  state: 'convertible',
  ...over,
});

export const autoscaling = (over: Partial<Schemas['Autoscaling']> = {}): Schemas['Autoscaling'] => ({
  utilizationTargets: 'keep',
  cpuRequestFloor: 'scalingPoint',
  targets: [scalingTarget()],
  containers: [{ name: 'app', recommended: { requests: { cpu: '250m' } } }],
  savings: { replicas: 2, cpuCores: 1.5 },
  ...over,
});

export const scalingForecast = (over: Partial<Schemas['ScalingForecast']> = {}): Schemas['ScalingForecast'] => ({
  mode: 'show',
  state: 'ready',
  reasons: [],
  method: 'sameTime',
  errorPercent: 12.4,
  limits: { maxErrorPercent: 20, maxExtraPodHoursPercent: 15 },
  lead: { minutes: 6, source: 'measured', pods: 41, waitedForNode: 3 },
  replay: { from: '2026-01-01T00:00:00Z', to: '2026-01-08T00:00:00Z', badMinutesBefore: 212, badMinutesAfter: 31, podHoursBefore: 1200, podHoursAfter: 1304, extraPodHoursPercent: 8.7 },
  pods: 7,
  checkedAt: '2026-01-08T03:00:00Z',
  forecastAt: '2026-01-08T10:00:00Z',
  ...over,
});

/** Puts a workload in the cache as the API v2 answers for this Tailoring, and returns the page of it. */
export function setTailoring(client: QueryClient, t: Tailoring, cluster = 'example-east'): string {
  const { target } = t.spec;
  const status = asRecord(t.status);
  const analysis = asRecord(status.lastAnalysis);
  const ref: WorkloadRef = { cluster, namespace: target.namespace ?? t.metadata.namespace, kind: target.kind, name: target.name, component: undefined };
  const base = workload({
    ...ref,
    tailoring: { namespace: t.metadata.namespace, name: t.metadata.name },
    fitProfile: t.spec.fitProfileRef.name,
    paused: t.spec.paused,
    gitOps: status.gitOps as Schemas['GitOps'],
    pullRequest: { provider: asRecord(asList(status.changes)[0]).provider as string, number: t.status.prNumber, url: t.status.prUrl, state: t.status.prState, warning: t.status.prWarning },
  });
  const detail = { ...base, conditions: t.status.conditions ?? [], autoscalerDetails: status.autoscalers, scaling: status.scaling } as Schemas['WorkloadDetail'];
  const recommendation = {
    workload: base,
    tailoring: base.tailoring,
    analyzedAt: analysis.timestamp,
    containers: asList(analysis.containers),
    estimatedSaving: {},
    reason: '',
    applicable: true,
    explanation: analysis.explanation,
  } as Schemas['Recommendation'];
  client.setQueryData(['v2', 'workload', ref], detail);
  client.setQueryData(['v2', 'recommendation', ref], recommendation);
  client.setQueryData<InfiniteData<Schemas['ChangeList']>>(['v2', 'changes', ref], { pages: [{ total: 0, phases: {}, items: [] }], pageParams: [undefined] });
  return `/clusters/${ref.cluster}/namespaces/${ref.namespace}/workloads/${ref.kind}/${ref.name}`;
}

export const WORKLOAD_ROUTE = '/clusters/:cluster/namespaces/:namespace/workloads/:kind/:name/:tab?';

/** The settings of a server whose Atelier summary reads as the given one. */
export function settingsOf(summary: AtelierSummary): Settings {
  return {
    name: summary.name || 'default',
    metricsSource: summary.metricsSource ?? { type: 'prometheus', url: summary.prometheusUrl ?? '', connected: summary.prometheusConnected === true },
    gitProvider: { type: summary.gitProviderType ?? '', connected: summary.gitProviderConnected === true, reason: summary.gitProviderReason, message: summary.gitProviderMessage },
    argoCD: { enabled: summary.argoCDEnabled === true, connected: summary.argoCDConnected },
    flux: { enabled: summary.fluxEnabled === true },
    openCost: { enabled: summary.openCostEnabled === true, connected: summary.openCostConnected, url: summary.openCostUrl },
  };
}

const ACTOR = { kind: 'apiKey', name: 'platform' } as const;

export const policy = (name: string, over: Partial<Schemas['Policy']> = {}): Schemas['Policy'] => ({
  name,
  priority: 100,
  enabled: true,
  scope: {},
  settings: {},
  guardrails: {},
  revision: 3,
  createdAt: '2026-01-01T10:00:00Z',
  updatedAt: '2026-01-02T10:00:00Z',
  createdBy: ACTOR,
  updatedBy: ACTOR,
  ...over,
});

export const identity = (over: Partial<Schemas['WorkloadIdentity']> = {}): Schemas['WorkloadIdentity'] => ({ cluster: 'example-east', namespace: 'apps', group: 'apps', kind: 'Deployment', name: 'example-api', ...over });

export const override = (over: Partial<Schemas['Override']> = {}): Schemas['Override'] => ({
  workload: identity(),
  paused: false,
  settings: {},
  revision: 7,
  createdAt: '2026-01-01T10:00:00Z',
  updatedAt: '2026-01-02T10:00:00Z',
  createdBy: ACTOR,
  updatedBy: ACTOR,
  ...over,
});

export const effectiveSettings = (over: Partial<Schemas['EffectiveSettings']> = {}): Schemas['EffectiveSettings'] => ({
  workload: identity(),
  policies: [],
  writes: { enabled: true, applyWith: 'pullRequest', blockedBy: [] },
  settings: [],
  guardrails: [],
  ...over,
});

export const change = (over: Partial<Schemas['Change']> = {}): Schemas['Change'] => ({
  id: 'chg_1',
  workload: identity(),
  phase: 'opened',
  applyWith: 'pullRequest',
  provider: 'github',
  number: 12,
  url: 'https://github.com/example/deployments/pull/12',
  state: 'open',
  createdAt: '2026-01-02T10:00:00Z',
  before: [{ name: 'app', requests: { cpu: '1', memory: '2Gi' } }],
  written: [{ name: 'app', requests: { cpu: '500m', memory: '1Gi' } }],
  replicas: 2,
  ...over,
});

/** What a server with access rules says about a caller with these grants. */
export const granted = (...grants: Schemas['Grant'][]): Schemas['ServerInfo'] => {
  const roles = ['admin', 'operator', 'approver', 'viewer'] as const;
  return serverInfo({
    caller: {
      role: roles.find((role) => grants.some((g) => g.role === role)) ?? 'viewer',
      clusters: grants.some((g) => !g.clusters) ? undefined : [...new Set(grants.flatMap((g) => g.clusters!))],
      grants,
      authenticated: true,
    },
  });
};

export const accessRule = (name: string, over: Partial<Schemas['AccessRule']> = {}): Schemas['AccessRule'] => ({
  name,
  subject: { type: 'apiKey', id: 'key_1', name: 'ci' },
  role: 'operator',
  source: 'api',
  revision: 4,
  createdAt: '2026-01-01T10:00:00Z',
  updatedAt: '2026-01-02T10:00:00Z',
  createdBy: ACTOR,
  updatedBy: ACTOR,
  ...over,
});

export const auditEvent = (over: Partial<Schemas['AuditEvent']> = {}): Schemas['AuditEvent'] => ({
  id: 'evt_1',
  time: '2026-01-02T10:00:00Z',
  actor: { kind: 'apiKey', id: 'key_1', name: 'ci', origin: 'api' },
  action: 'policy.update',
  object: { type: 'policy', name: 'careful' },
  result: 'succeeded',
  ...over,
});
