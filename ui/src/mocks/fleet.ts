import { withoutGit } from './applying.ts';
import { PERSON, type Scenario } from './scenarios.ts';
import { troubled } from './trouble.ts';
import type { Schemas } from './types.ts';

/*
 * An invented fleet of a realistic size. It is made again for every request from the same seed, so
 * all answers fit together, and only the times move on.
 */

export interface MockFleet {
  /** In milliseconds. */
  now: number;
  clusters: Schemas['Cluster'][];
  workloads: Schemas['Workload'][];
  changes: Schemas['Change'][];
}

export const NAMESPACES = ['shop', 'payments', 'search', 'platform', 'media'];

const NAMES = ['checkout-api', 'cart', 'catalog', 'pricing-worker', 'ledger', 'fraud-scoring', 'payout-runner', 'indexer', 'query-api', 'suggest', 'ingress-gateway', 'auth', 'notifications', 'event-relay', 'image-resizer', 'transcoder', 'thumbnails'];

const KINDS: Record<string, string> = { 'payout-runner': 'CronJob', indexer: 'StatefulSet', ledger: 'StatefulSet' };

export const REPOSITORY = 'example/deployments';

export const ACTOR: Schemas['AuditActor'] = { kind: 'apiKey', name: 'platform' };

export const PRICING: Schemas['Pricing'] = { cpuPricePerCoreHour: 0.031, memPricePerGiBHour: 0.0042, source: 'list', provider: 'aws', region: 'us-east-1', currency: 'USD', asOf: '2026-12-01' };

const round = (value: number, digits = 3) => +value.toFixed(digits);

export function randomNumbers(seed: number): () => number {
  let state = seed;
  return () => (state = (state * 16807) % 2147483647) / 2147483647;
}

/** Positive amounts are saved. */
export function costOf(cores: number, gib: number): Schemas['Cost'] {
  const net = cores * PRICING.cpuPricePerCoreHour! + gib * PRICING.memPricePerGiBHour!;
  const up = Math.max(-net, 0);
  const down = Math.max(net, 0);
  return {
    reclaimablePerHour: round(down, 4),
    increasePerHour: round(up, 4),
    netPerHour: round(net, 4),
    reclaimablePerMonth: round(down * 730, 2),
    increasePerMonth: round(up * 730, 2),
    netPerMonth: round(net * 730, 2),
  };
}

export const resources = (cores: number, gib: number): Schemas['ResourceValues'] => ({ cpu: `${Math.round(cores * 1000)}m`, memory: `${Math.round(gib * 1024)}Mi` });

export const identity = ({ cluster, namespace, group, kind, name }: Schemas['WorkloadIdentity']): Schemas['WorkloadIdentity'] => ({ cluster, namespace, group, kind, name });

export function amountsOf(workloads: Schemas['Workload'][]): Schemas['Amounts'] {
  const sum = (value: (s: Schemas['WorkloadSavings']) => number | undefined) => round(workloads.reduce((total, w) => total + (value(w.savings) ?? 0), 0));
  const cores = sum((s) => s.cpu?.netCores);
  const gib = sum((s) => s.memory?.netGiB);
  const requestedCores = sum((s) => s.cpu?.totalRequestedCores);
  const requestedGiB = sum((s) => s.memory?.totalRequestedGiB);
  return {
    cpu: { reclaimableCores: sum((s) => s.cpu?.reclaimableCores), increaseCores: sum((s) => s.cpu?.increaseCores), netCores: cores, totalRequestedCores: requestedCores, netPercent: requestedCores ? (cores / requestedCores) * 100 : null },
    memory: { reclaimableGiB: sum((s) => s.memory?.reclaimableGiB), increaseGiB: sum((s) => s.memory?.increaseGiB), netGiB: gib, totalRequestedGiB: requestedGiB, netPercent: requestedGiB ? (gib / requestedGiB) * 100 : null },
    cost: costOf(cores, gib),
  };
}

function savingsOf(cores: number, newCores: number, gib: number, newGib: number, replicas: number): Schemas['WorkloadSavings'] {
  const cpu = (cores - newCores) * replicas;
  const memory = (gib - newGib) * replicas;
  return {
    included: true,
    direction: cpu < 0 ? 'under' : 'over',
    cpu: { currentPerPodCores: cores, recommendedPerPodCores: newCores, totalRequestedCores: cores * replicas, totalRecommendedCores: newCores * replicas, reclaimableCores: Math.max(cpu, 0), increaseCores: Math.max(-cpu, 0), netCores: cpu, netPercent: (1 - newCores / cores) * 100 },
    memory: { currentPerPodGiB: gib, recommendedPerPodGiB: newGib, totalRequestedGiB: gib * replicas, totalRecommendedGiB: newGib * replicas, reclaimableGiB: Math.max(memory, 0), increaseGiB: Math.max(-memory, 0), netGiB: memory, netPercent: (1 - newGib / gib) * 100 },
    cost: costOf(cpu, memory),
  };
}

function pullRequestOf(i: number, number: number): Schemas['PullRequest'] | undefined {
  const state = i % 5 === 1 ? 'open' : i % 5 === 3 ? 'merged' : undefined;
  return state && { provider: 'github', number, url: `https://github.com/${REPOSITORY}/pull/${number}`, state };
}

function makeWorkloads(clusters: string[], ago: (hours: number) => string): Schemas['Workload'][] {
  const random = randomNumbers(7);
  const pick = <T,>(values: T[]) => values[Math.floor(random() * values.length)];
  return clusters.flatMap((cluster, c) =>
    NAMES.map((name, i): Schemas['Workload'] => {
      const namespace = NAMESPACES[Math.floor(i / 3.5)];
      const kind = KINDS[name] ?? 'Deployment';
      const replicas = 1 + Math.floor(random() * 9);
      const cores = pick([0.5, 1, 2, 4]);
      const gib = pick([1, 2, 4, 8]);
      const tooSmall = i % 6 === 5;
      const analyzed = name !== 'event-relay';
      const gitFails = name === 'suggest';
      const newCores = round(tooSmall ? cores * 1.4 : cores * (0.2 + random() * 0.6), 2);
      const newGib = round(tooSmall ? gib * 1.5 : gib * (0.3 + random() * 0.6), 2);
      const flux = i % 2 === 1;
      return {
        cluster,
        namespace,
        group: kind === 'CronJob' ? 'batch' : 'apps',
        kind,
        name,
        ...(i % 4 !== 3 && { tailoring: { namespace, name } }),
        fitProfile: ['balanced', 'conservative', 'spiky-web'][i % 3],
        fitProfileNamespace: 'sartor-system',
        ...(i % 4 !== 3 && { fitProfileFound: true }),
        strategy: 'percentile',
        paused: name === 'notifications',
        targetFound: true,
        ready: gitFails ? { status: 'False', reason: 'GitAccessFailed', message: `The repository ${REPOSITORY} was not found or the token may not read it.` } : { status: 'True', reason: 'Ready', message: '' },
        analyzed: analyzed ? { status: 'True', reason: 'AnalysisComplete' } : { status: 'False', reason: 'NoData' },
        lastAnalysis: ago(1 + i / 10),
        consecutiveFailures: 0,
        containers: i % 3 === 0 ? 2 : 1,
        replicas,
        provisioning: !analyzed ? 'unknown' : tooSmall ? 'underProvisioned' : 'overProvisioned',
        savings: analyzed ? savingsOf(cores, newCores, gib, newGib, replicas) : { included: false, excludedReason: 'noAnalysis' },
        confidence: { score: tooSmall ? 88 : 55 + i * 2, level: i < 4 ? 'medium' : 'high' },
        autoscalers: i % 4 === 0 ? ['HPA'] : i % 5 === 2 ? ['KEDA'] : [],
        autoscalerConflicts: name === 'query-api' ? 1 : 0,
        pullRequest: pullRequestOf(i, 300 + c * NAMES.length + i),
        gitOps: { owners: [{ tool: flux ? 'flux' : 'argocd', kind: flux ? 'HelmRelease' : 'Application', namespace: 'gitops', name, ready: true }] },
        signals: { oomKills: name === 'fraud-scoring' ? 4 : 0, ...(name === 'fraud-scoring' && { oomKillsAtLeast: true }), maxCpuThrottledPercent: tooSmall ? 31 : 2 },
        profileFit: { pattern: 'steady', strategy: 'percentile', confidence: 80, matchesActive: i % 3 !== 0 },
      };
    }),
  );
}

const PHASES: Schemas['ChangePhase'][] = ['opened', 'merged', 'rolledOut', 'verified', 'regressed', 'closed', 'proposed', 'opened', 'verified', 'inconclusive'];

const byAlex: Schemas['AuditActor'] = { kind: 'person', id: PERSON.id, name: PERSON.name, origin: 'ui' };

/** What the caller can do about a change that waits for an approval, as the server would answer. */
function mayDecide({ grants, credential }: Scenario['caller'], { cluster, namespace }: Schemas['Workload'], own: boolean): Schemas['MayDecide'] {
  const role = credential === 'session' && grants.some((g) => ['approver', 'admin'].includes(g.role) && (!g.clusters || g.clusters.includes(cluster)) && (!g.namespaces || g.namespaces.includes(namespace)));
  if (!role) return { approve: false, reject: false, code: 'forbidden' };
  return own ? { approve: false, reject: true, code: 'own_request' } : { approve: true, reject: true };
}

/** What newer servers say about the content of an approval, in the parts that this page has to show. */
function written(w: Schemas['Workload'], i: number, own: boolean, ago: (hours: number) => string): Partial<Schemas['ChangeApproval']> & Pick<Schemas['ChangeApproval'], 'ruleChanges'> {
  const workload = { provider: 'github', headBranch: `sartor/${w.namespace}-${w.name}`, containerPaths: { app: 'resources' } };
  if (own) {
    return {
      ...workload,
      ruleChanges: [{ policy: 'production-guardrails', at: ago(50), by: byAlex }],
      writeBackType: 'flux-helmrelease',
      flux: { name: w.name, namespace: 'gitops', valuesConfigMap: { name: `${w.name}-values`, key: 'values.yaml' } },
    };
  }
  if (i !== 26) return { ...workload, ruleChanges: [], writeBackType: 'helm', helmValuePath: 'resources' };
  return {
    ...workload,
    ruleChanges: [
      { at: ago(28), by: ACTOR },
      { policy: 'night-batch', deleted: true, at: ago(30), by: { kind: 'person', id: 'usr_kim', name: 'Kim Example', origin: 'ui' } },
    ],
    writeBackType: 'helm',
    helmValuePath: 'resources',
    scalingTargets: [{ kind: 'HorizontalPodAutoscaler', name: w.name, resource: 'cpu', from: [{ averageUtilization: 70 }], to: { averageUtilization: 85 } }],
    verticalPodAutoscalers: [{ name: w.name, container: 'app', minAllowed: { cpu: '100m', memory: '256Mi' }, maxAllowed: { cpu: '2' } }],
    alignedResources: ['cpu'],
    autoscalerFile: { path: `apps/${w.name}/autoscaling.yaml`, helmValuePath: 'autoscaling.metrics' },
  };
}

/** Every value that changes in Git. For the change with everything, some only move along with the calculated ones. */
function fileChanges(w: Schemas['Workload'], own: boolean, all: boolean): Schemas['FileChange'][] {
  const path = `apps/${w.name}/values.yaml`;
  const [from, to] = [resources(w.savings.cpu!.currentPerPodCores, w.savings.memory!.currentPerPodGiB), resources(w.savings.cpu!.recommendedPerPodCores, w.savings.memory!.recommendedPerPodGiB)];
  const requests = (['cpu', 'memory'] as const).map((r): Schemas['FileChange'] => ({
    path,
    ...(own && { object: { kind: 'ConfigMap', name: `${w.name}-values`, namespace: 'gitops' } }),
    field: `${own ? 'data["values.yaml"].' : ''}resources.requests.${r}`,
    from: from[r],
    to: to[r],
  }));
  if (!all) return requests;
  const vpa = { path: `apps/${w.name}/vpa.yaml`, object: { kind: 'VerticalPodAutoscaler', name: w.name, namespace: w.namespace } };
  const policy = 'spec.resourcePolicy.containerPolicies[containerName=app]';
  return [
    ...requests,
    { path, field: 'worker.resources.requests.cpu', from: from.cpu, to: to.cpu },
    { path: 'apps/shared.yaml', object: { kind: 'Deployment', name: 'report-worker', namespace: 'reports' }, field: 'spec.template.spec.containers[name=worker].resources.requests.cpu', from: from.cpu, to: to.cpu, otherObject: { kind: 'Deployment', name: 'report-worker', namespace: 'reports' } },
    { path: `apps/${w.name}/autoscaling.yaml`, field: 'autoscaling.metrics[type=Resource,name=cpu].resource.target.averageUtilization', from: '70', to: '85' },
    { ...vpa, field: `${policy}.minAllowed.cpu`, from: '250m', to: '100m' },
    { ...vpa, field: `${policy}.minAllowed.memory`, from: '4Gi', to: '256Mi' },
    { ...vpa, field: `${policy}.controlledValues`, to: 'RequestsAndLimits' },
  ];
}

/** The changes without a pull request: people have to approve them where people can sign in. */
function waiting({ caller, signIn }: Scenario, w: Schemas['Workload'], i: number, ago: (hours: number) => string): Partial<Schemas['Change']> {
  if (!signIn) return { waitingFor: { code: 'cooldown', message: 'The last change of this workload was less than 24 hours ago.', until: ago(-9) } };
  const own = i % 20 === 16;
  const may = mayDecide(caller, w, own);
  // It also changes a workload in another namespace, which not everybody can see.
  const hidden = i === 26 && may.approve && !caller.grants.some((g) => g.role === 'admin');
  return {
    waitingFor: { code: 'approval', message: 'Somebody has to approve these values.' },
    approval: {
      ...written(w, i, own, ago),
      fileChanges: fileChanges(w, own, i === 26).filter((e) => !hidden || !e.otherObject),
      hiddenFileChanges: hidden,
      state: 'pending',
      digest: `digest-${i}`,
      applyWith: 'pullRequest',
      repository: REPOSITORY,
      path: `apps/${w.name}/values.yaml`,
      requesters: own ? [byAlex] : i === 26 ? [{ kind: 'person', id: 'usr_kim', name: 'Kim Example', origin: 'ui' }] : [],
      requesterUnknown: i === 26,
      allowSelf: false,
      policies: [{ name: 'production-guardrails', updatedAt: ago(50), updatedBy: own ? byAlex : ACTOR }],
      requestedAt: ago(3 + i * 6),
      // Within 7 days.
      expiresAt: ago(3 + i * 6 - 168),
      mayDecide: hidden ? { approve: false, reject: true, code: 'forbidden' } : may,
    },
  };
}

function makeChanges(scenario: Scenario, workloads: Schemas['Workload'][], ago: (hours: number) => string): Schemas['Change'][] {
  return workloads
    .filter((w) => w.savings.included)
    .slice(0, 34)
    .map((w, i): Schemas['Change'] => {
      const phase = PHASES[i % PHASES.length];
      const number = 512 - i;
      const merged = !['opened', 'closed', 'proposed'].includes(phase);
      const { cpu, memory } = w.savings;
      return {
        id: `chg_${i}`,
        workload: identity(w),
        tailoring: w.tailoring,
        phase,
        applyWith: 'pullRequest',
        ...(phase === 'proposed'
          ? waiting(scenario, w, i, ago)
          : { provider: 'github', number, url: `https://github.com/${REPOSITORY}/pull/${number}`, state: merged ? 'merged' : phase === 'closed' ? 'closed' : 'open' }),
        createdAt: ago(3 + i * 7),
        ...(merged && { mergedAt: ago(1 + i * 7) }),
        ...(merged && phase !== 'merged' && { rolledOutAt: ago(0.5 + i * 7) }),
        replicas: w.replicas,
        before: [{ name: 'app', requests: resources(cpu!.currentPerPodCores, memory!.currentPerPodGiB) }],
        written: [{ name: 'app', requests: resources(cpu!.recommendedPerPodCores, memory!.recommendedPerPodGiB) }],
        ...(phase === 'regressed' && { verification: { phase: 'Regressed', message: 'More OOM kills than before: 3 instead of 0.' } }),
      };
    });
}

function makeCluster(name: string, workloads: Schemas['Workload'][], ago: (hours: number) => string, home: string): Schemas['Cluster'] {
  const own = workloads.filter((w) => w.cluster === name);
  const lastSeen = ago(name === 'prod-west' ? 5 : 0.01);
  return {
    name,
    own: name === home,
    workloads: own.length,
    openPullRequests: own.filter((w) => w.pullRequest?.state === 'open').length,
    changesWithoutGit: false,
    ...(own.length > 0 && { lastAnalysis: ago(1) }),
    agent: {
      state: name === 'prod-west' ? 'unreachable' : 'connected',
      version: '0.5.0',
      kubernetesVersion: '1.36.2',
      transport: 'grpc',
      connectedAt: ago(80),
      lastSeenAt: lastSeen,
      snapshotAt: lastSeen,
      certificateExpiresAt: ago(-700),
      objects: 900,
      metrics: { source: 'central', configured: 'auto', label: 'cluster' },
      problems: [],
      missingCollectors: name === 'staging' ? [{ group: 'keda.sh', kind: 'ScaledObject', state: 'forbidden', message: 'The agent may not list ScaledObjects.' }] : [],
    },
  };
}

/** Registered, and its agent was never here. */
const newCluster = (name: string, ago: (hours: number) => string): Schemas['Cluster'] => ({
  name,
  own: true,
  workloads: 0,
  openPullRequests: 0,
  changesWithoutGit: false,
  agent: { state: 'waiting', objects: 0, problems: [], missingCollectors: [], tokenExpiresAt: ago(-24) },
});

const applies = (cluster: Schemas['Cluster'], { applies: some }: Scenario): Schemas['Cluster'] => (some?.includes(cluster.name) ? { ...cluster, changesWithoutGit: true, agent: { ...cluster.agent!, capabilities: ['apply/v1'], ...(cluster.name === 'staging' ? { kubernetesVersion: '1.34.3', inPlaceResize: 'runningPods' } : { inPlaceResize: 'allPods' }) } } : some && cluster.agent ? { ...cluster, agent: { ...cluster.agent, kubernetesVersion: '1.32.11', inPlaceResize: 'none' } } : cluster);

export function makeFleet(scenario: Scenario, now: number, ago: (hours: number) => string): MockFleet {
  const fleet = calmFleet(scenario, now, ago);
  return scenario.trouble ? troubled(fleet, ago) : fleet;
}

function calmFleet(scenario: Scenario, now: number, ago: (hours: number) => string): MockFleet {
  const workloads = scenario.empty ? [] : makeWorkloads(scenario.clusters, ago).filter((w) => !scenario.namespaces || scenario.namespaces.includes(w.namespace));
  const made = makeChanges(scenario, workloads, ago);
  const changes = scenario.applies ? withoutGit(made, scenario.applies, ago) : made;
  return { now, workloads, changes, clusters: scenario.clusters.map((name) => (scenario.empty && !scenario.found ? newCluster(name, ago) : applies(makeCluster(name, workloads, ago, scenario.clusters[0]), scenario))) };
}
