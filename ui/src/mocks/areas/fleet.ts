import { AUTOMATIC } from '../applying.ts';
import { ACTOR, amountsOf, identity, PRICING, randomNumbers, REPOSITORY, resources } from '../fleet.ts';
import { autoscalingOf, forecastSeries } from './forecast.ts';
import { problem, type MockContext, type MockRoute, type Schemas } from '../types.ts';

const WORKLOAD = '/clusters/:cluster/namespaces/:namespace/workloads/:kind/:name';

export const picked = ({ query }: MockContext) => {
  const clusters = query.getAll('cluster');
  return (cluster: string) => clusters.length === 0 || clusters.includes(cluster);
};

const findWorkload = ({ fleet, params }: MockContext) =>
  fleet.workloads.find((w) => w.cluster === params.cluster && w.namespace === params.namespace && w.kind === params.kind && w.name === params.name);

/** An answer about a workload, or a 404. */
const ofWorkload = (path: string, answer: (workload: Schemas['Workload'], context: MockContext) => object): MockRoute => ({
  path: WORKLOAD + path,
  answer: (context) => {
    const workload = findWorkload(context);
    return workload ? answer(workload, context) : problem(404, 'not_found', 'There is no such workload');
  },
});

const sizesOf = ({ savings: { cpu, memory } }: Schemas['Workload']) => ({
  cores: cpu?.currentPerPodCores ?? 1,
  newCores: cpu?.recommendedPerPodCores ?? 1,
  gib: memory?.currentPerPodGiB ?? 1,
  newGib: memory?.recommendedPerPodGiB ?? 1,
});

const writeBackOf = (w: Schemas['Workload']): Schemas['WriteBack'] => ({ repository: REPOSITORY, path: `apps/${w.name}/values.yaml`, type: 'helm' });

const FEATURES = ['alertEvidence', 'alertFixes', 'alertLogs', 'alertRoutes', 'alerts', 'clusterChanges', 'draining', 'integrations', 'messages', 'promotions'];

export function serverInfo({ scenario }: MockContext): Schemas['ServerInfo'] {
  const reason = 'The server runs without a database';
  const kept = scenario.previous ? [] : FEATURES.filter((f) => f !== 'integrations');
  const missing = scenario.database === 'none' ? ['policies', 'agents', 'auditEvents', 'consolidation', ...kept].map((feature) => ({ feature, reason })) : [];
  if (scenario.recommends) missing.push({ feature: 'gitWriteback', reason: 'The server only recommends for the clusters with an agent, because it was started without --enable-git-writeback' });
  if (scenario.trouble) missing.push(...['signIn', 'messages', 'approvals', 'gitWriteback'].map((feature) => ({ feature, reason: 'It is not set up on this server' })));
  return {
    version: '0.5.0',
    cluster: scenario.clusters[0],
    database: scenario.database,
    ...(!scenario.previous && { features: FEATURES }),
    missing,
    problems: scenario.problems ?? [],
    caller: scenario.caller,
  };
}

/** One open pull request has values that may be too low. */
const withWarning = (w: Schemas['Workload']): Schemas['Workload'] =>
  w.name === 'cart' && w.pullRequest?.state === 'open'
    ? {
        ...w,
        pullRequest: {
          ...w.pullRequest,
          warning: `Check pull request #${w.pullRequest.number} before merging it: it lowers the memory request of container app from 2048Mi to 900Mi. Sartor can't tell now whether that is enough and doesn't raise it. The reason: the scaling target in Git is not the one in the cluster.`,
        },
      }
    : w;

function workloadList(context: MockContext): Schemas['WorkloadList'] {
  const { fleet, query } = context;
  const inCluster = picked(context);
  const search = query.get('search')?.toLowerCase() ?? '';
  const directions = query.getAll('direction');
  const autoscalers = query.getAll('autoscaler');
  const scaled = (w: Schemas['Workload']) => autoscalers.length === 0 || (w.autoscalers.length === 0 ? autoscalers.includes('none') : w.autoscalers.some((kind) => autoscalers.includes(kind)));
  const items = fleet.workloads.filter((w) => inCluster(w.cluster) && scaled(w) && w.name.includes(search) && (directions.length === 0 || directions.includes(w.savings.direction ?? '')));
  return { items: items.map(withWarning), total: items.length, totals: amountsOf(items), pricing: PRICING };
}

function workloadDetail(w: Schemas['Workload'], context: MockContext): Schemas['WorkloadDetail'] {
  const { fleet, ago } = context;
  const open = fleet.changes.find((c) => c.phase === 'opened' && c.workload.cluster === w.cluster && c.workload.name === w.name);
  return {
    ...withWarning(w),
    ...(open && { pullRequest: { provider: open.provider!, number: open.number!, url: open.url!, state: 'open' } }),
    conditions: [{ type: 'Ready', status: w.ready!.status, reason: w.ready!.reason!, message: w.ready!.message ?? '', lastTransitionTime: ago(30) }],
    autoscalerDetails: w.autoscalers.map((kind) => ({ kind: kind === 'HPA' ? 'HorizontalPodAutoscaler' : 'ScaledObject', name: w.name })),
    containerSignals: [{ name: 'app', cpuThrottledPercent: w.signals?.maxCpuThrottledPercent, oomKills: w.signals?.oomKills, restarts: w.signals?.oomKills, ...(w.signals?.oomKills && { oomKillsAtLeast: true, lastOOMKill: ago(31) }) }],
    pricing: PRICING,
    autoscaling: autoscalingOf(w, context),
    writeBack: writeBackOf(w),
  };
}

function recommendation(w: Schemas['Workload'], { ago }: MockContext): Schemas['Recommendation'] {
  const { cores, newCores, gib, newGib } = sizesOf(w);
  if (w.analyzed?.status !== 'True') return { workload: identity(w), tailoring: w.tailoring, containers: [], estimatedSaving: {}, reason: 'Sartor has not analyzed the workload yet.', applicable: false };
  return {
    workload: identity(w),
    tailoring: w.tailoring,
    analyzedAt: w.targetFound === false ? w.lastAnalysis : ago(1),
    analysisWindow: '168h0m0s',
    strategy: 'percentile',
    containers: [{ name: 'app', current: { requests: resources(cores, gib), limits: resources(cores * 2, gib) }, recommended: { requests: resources(newCores, newGib), limits: resources(newCores * 2, newGib) } }],
    estimatedSaving: { replicas: w.replicas, cpuCores: w.savings.cpu?.netCores, memoryGiB: w.savings.memory?.netGiB },
    reason: 'P95 of the busiest pod over 7 days, plus 20%.',
    confidence: {
      score: 84,
      level: 'high',
      reasons: [
        { code: 'window', message: '7 days of data without gaps', impact: 20 },
        { code: 'variance', message: 'Usage varies by 38% from day to day', impact: -10 },
      ],
    },
    usage: [{ name: 'app', p95CPU: '310m', p99CPU: '420m', p95Memory: '900Mi', p99Memory: '1010Mi' }],
    applicable: true,
  };
}

const DAY = 86_400;

/** Seconds between two points, for a time of so many hours. */
const stepFor = (hours: number) => (hours <= 6 ? 60 : hours <= 24 ? 300 : hours <= 168 ? 3600 : 4 * 3600);

function usage(w: Schemas['Workload'], { fleet, query }: MockContext): Schemas['UsageSeries'] {
  const memory = query.get('resource') === 'memory';
  const { newCores, newGib } = sizesOf(w);
  const usual = memory ? newGib * 1024 : newCores;
  const random = randomNumbers(11);
  const hours = parseInt(query.get('window') ?? '') || 168;
  const step = stepFor(hours);
  const end = Math.floor(fleet.now / 1000 / step) * step;
  const times = Array.from({ length: (hours * 3600) / step }, (_, i) => end - hours * 3600 + (i + 1) * step);
  /** Between -1 at night and 1 in the afternoon. */
  const busy = (time: number) => Math.sin(((time % DAY) / DAY) * 2 * Math.PI - Math.PI * 0.75);
  const pods = w.replicas ?? 1;
  const scaled = w.autoscalers.length > 0 ? (time: number) => Math.max(1, pods + Math.round(busy(time) * 2)) : () => pods;
  return {
    aggregation: query.get('aggregation') ?? 'max',
    resourceType: memory ? 'memory' : 'cpu',
    unit: memory ? 'MiB' : 'cores',
    stepSeconds: step,
    points: times.map((timestamp) => ({ timestamp, value: +(usual * (0.6 + 0.2 * busy(timestamp) + 0.08 * random())).toPrecision(5) })),
    podCount: times.map((timestamp) => ({ timestamp, value: scaled(timestamp) })),
  };
}

function effectiveSettings(w: Schemas['Workload'], { fleet, scenario }: MockContext): Schemas['EffectiveSettings'] {
  const agent = fleet.changes.some((c) => c.applyWith === 'agent' && c.workload.cluster === w.cluster && c.workload.name === w.name);
  const paused = agent && w.namespace === 'payments';
  const from = (name: string, value: unknown, policy: string): Schemas['EffectiveSetting'] => ({ name, value, source: { type: 'policy', name: policy }, overrode: [] });
  return {
    workload: identity(w),
    tailoring: w.tailoring,
    policies: [
      { name: 'production-guardrails', priority: 200, mode: 'write' },
      { name: 'defaults', priority: 10, mode: 'write' },
    ],
    writes: agent
      ? { enabled: !paused, applyWith: 'agent', ...(`${w.cluster}/${w.name}` === AUTOMATIC && { automatic: true }), blockedBy: paused ? [{ code: 'changesPaused', message: 'The changes in this namespace are paused.' }] : [] }
      : { enabled: true, applyWith: 'pullRequest', blockedBy: [], writeBack: writeBackOf(w) },
    settings: [...(scenario.applies ? [from('applyWith', agent ? 'agent' : 'pullRequest', 'defaults')] : []), from('analysisWindow', '168h', 'defaults'), from('strategy', 'percentile', 'defaults')],
    guardrails: [from('minCPU', '100m', 'production-guardrails')],
  };
}

/** The changes of the fleet, and those that one workload had before, so that there is a history to look at. */
function allChanges({ fleet, ago }: MockContext): Schemas['Change'][] {
  const latest = fleet.changes.find((c) => c.workload.name === 'checkout-api');
  if (!latest) return fleet.changes;
  const [{ requests }] = latest.before;
  const earlier = (days: number, number: number, before: Schemas['ResourceValues'], written: Schemas['ResourceValues'], verification: { phase: 'Verified' | 'Regressed'; message: string }): Schemas['Change'] => ({
    ...latest,
    id: `chg_${number}`,
    phase: verification.phase === 'Verified' ? 'verified' : 'regressed',
    number,
    url: `https://github.com/${REPOSITORY}/pull/${number}`,
    state: 'merged',
    createdAt: ago(days * 24),
    mergedAt: ago(days * 24 - 5),
    rolledOutAt: ago(days * 24 - 5.2),
    before: [{ name: 'app', requests: before, limits: { memory: before.memory } }],
    written: [{ name: 'app', requests: written, limits: { memory: written.memory } }],
    verification: { ...verification, checkedAt: ago(days * 24 - 30) },
  });
  const small = { cpu: '250m', memory: '768Mi' };
  return [
    ...fleet.changes,
    earlier(5, 471, small, requests!, { phase: 'Verified', message: 'No OOM kills, restarts or throttling in 24 hours.' }),
    earlier(12, 438, { cpu: '1', memory: '2Gi' }, small, { phase: 'Regressed', message: 'More OOM kills than before: 3 instead of 0.' }),
  ].sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));
}

function changeList(context: MockContext): Schemas['ChangeList'] {
  const { query } = context;
  const inCluster = picked(context);
  const phases = query.getAll('phase');
  const approvals = query.getAll('approval');
  const is = (parameter: string, value: string) => !query.get(parameter) || query.get(parameter)!.split('.')[0] === value;
  const since = Date.parse(query.get('since') ?? '') || 0;
  const mine = allChanges(context).filter(
    ({ workload: w, createdAt }) => inCluster(w.cluster) && is('namespace', w.namespace) && is('kind', w.kind) && is('name', w.name) && Date.parse(createdAt) >= since,
  );
  const items = mine.filter((c) => {
    if (query.get('mayApprove') === 'true') return c.phase === 'proposed' && !!c.approval?.mayDecide?.approve;
    if (approvals.length > 0) return c.phase === 'proposed' && approvals.includes(c.approval?.state ?? '') && (phases.length === 0 || phases.includes(c.phase));
    return phases.length === 0 ? c.phase !== 'proposed' : phases.includes('all') || phases.includes(c.phase);
  });
  const counts: Record<string, number> = {};
  for (const { phase } of items) counts[phase] = (counts[phase] ?? 0) + 1;
  const start = Number(query.get('pageToken') ?? 0);
  const end = start + (Number(query.get('pageSize')) || 50);
  return { items: items.slice(start, end), total: items.length, phases: counts, ...(end < items.length && { nextPageToken: String(end) }) };
}

function changeDetail(context: MockContext): object {
  const change = allChanges(context).find((c) => c.id === context.params.change);
  if (!change) return problem(404, 'not_found', 'There is no such change');
  const sartor: Schemas['AuditActor'] = { kind: 'system', name: 'Sartor' };
  const { applied } = change;
  const events: Schemas['ChangeEvent'][] = [{ time: change.createdAt, phase: change.approval ? 'proposed' : applied ? 'applying' : 'opened', actor: sartor }];
  if (change.mergedAt) events.push({ time: change.mergedAt, phase: 'merged', actor: sartor });
  if (change.rolledOutAt) events.push({ time: change.rolledOutAt, phase: 'rolledOut', actor: sartor });
  if (applied && (change.phase === 'failed' || change.phase === 'undone')) events.push({ time: applied.since!, phase: change.phase, actor: applied.undo?.requestedBy ?? sartor, message: applied.undo?.message ?? applied.message });
  const { verification: v } = change;
  if (typeof v?.checkedAt === 'string') events.push({ time: v.checkedAt, phase: change.phase, actor: sartor, message: String(v.message) });
  return { ...change, events } satisfies Schemas['ChangeDetail'];
}

function overrides({ fleet, ago }: MockContext): Schemas['OverrideList'] {
  const [workload] = fleet.workloads.filter((w) => w.name === 'pricing-worker');
  return { items: workload ? [{ workload: identity(workload), reason: 'Load test this week', paused: true, settings: {}, revision: 2, createdAt: ago(70), updatedAt: ago(20), createdBy: ACTOR, updatedBy: ACTOR }] : [] };
}

export const fleetRoutes: MockRoute[] = [
  { path: '/server-info', answer: serverInfo },
  { path: '/clusters', answer: ({ fleet }) => ({ items: fleet.clusters }) satisfies Schemas['ClusterList'] },
  { path: '/workloads', answer: workloadList },
  ofWorkload('', workloadDetail),
  ofWorkload('/recommendation', recommendation),
  ofWorkload('/metrics', usage),
  ofWorkload('/forecast', () => ({ history: [], forecast: [], level: 0.9, model: 'none', sampleInterval: '1h', fallbackReason: 'there is not enough history.' }) satisfies Schemas['Forecast']),
  ofWorkload('/scaling-forecast', forecastSeries),
  ofWorkload('/effective-settings', effectiveSettings),
  ofWorkload('/override', () => problem(404, 'not_found', 'The workload has no override')),
  { path: '/changes', answer: changeList },
  { path: '/changes/:change', answer: changeDetail },
  { path: '/overrides', answer: overrides },
];
