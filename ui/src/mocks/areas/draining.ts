import { PRICING } from '../fleet.ts';
import { problem, type MockContext, type MockRoute, type Schemas } from '../types.ts';

type Draining = Schemas['ClusterDraining'];
type Drain = Schemas['NodeDrain'];
type Pod = Schemas['DrainPod'];
type Ago = MockContext['ago'];

const ALEX = { kind: 'person', id: 'usr_alex', name: 'Alex Moreno' };
const SAM = { kind: 'person', id: 'usr_sam', name: 'Sam Okafor' };

const pod = (namespace: string, kind: string, workload: string, suffix: string, fitsOn?: string, dataLost?: string[]): Pod => ({
  namespace,
  name: `${workload}-${suffix}`,
  uid: `${namespace}-${workload}-${suffix}`,
  workload: { group: 'apps', kind, namespace, name: workload },
  ...(fitsOn && { fitsOn }),
  ...(dataLost && { dataLost }),
});

const stay = [pod('kube-system', 'DaemonSet', 'log-shipper', 'x7k2p'), pod('kube-system', 'DaemonSet', 'node-metrics', 'q4m9d')];

const PLAN: Omit<Drain['plan'], 'collectedAt'> = {
  node: 'node-a7',
  nodeUID: 'uid-a7',
  autoscaler: 'karpenter',
  pool: 'general',
  evict: [pod('shop', 'Deployment', 'catalog', '6d5f8c7b9-h2x4k', 'node-a3'), pod('platform', 'Deployment', 'notifications', '7c9b6d4f5-p8w2z', 'node-a2', ['cache']), pod('search', 'StatefulSet', 'indexer', '1', 'node-a2')],
  stay,
  blockers: [],
};

const WEST: typeof PLAN = {
  ...PLAN,
  node: 'node-b3',
  nodeUID: 'uid-b3',
  autoscaler: 'clusterAutoscaler',
  pool: 'workers',
  evict: [pod('shop', 'Deployment', 'cart', '5f7d9c6b8-k3n7v', 'node-b4'), pod('media', 'Deployment', 'thumbnailer', '84c6f9d7b-t5r2q', 'node-b1'), pod('payments', 'Deployment', 'invoices', '6b8d4f7c9-w9x3m', 'node-b4')],
};

const price: NonNullable<Drain['price']> = { perMonth: 140.16, basis: 'machineType', currency: 'USD', asOf: PRICING.asOf };
const settings = (mode: Draining['settings']['mode']): Draining['settings'] => ({ mode, maxNodesPerDay: 3, readyTimeoutSeconds: 600, removalTimeoutSeconds: 1800, allowSelfApproval: false });

const budget = {
  code: 'pdbNeverAllows',
  object: { group: 'policy', kind: 'PodDisruptionBudget', namespace: 'shop', name: 'checkout-api' },
  workload: { group: 'apps', kind: 'Deployment', namespace: 'shop', name: 'checkout-api' },
  message: 'Its minAvailable is 100%, so none of the pods can ever move.',
  fix: { text: 'Set maxUnavailable to 1 instead of minAvailable.', warning: 'One pod less can serve requests while another one starts.', git: { oneAtATime: true } },
  temporary: false,
};

const search = (ago: Ago): Draining['search'] => ({
  at: ago(0.05),
  nodes: 6,
  blocked: [
    { ...PLAN, node: 'node-a1', nodeUID: 'uid-a1', evict: [], stay: [], collectedAt: ago(0.05), blockers: [budget] },
    { ...PLAN, node: 'node-a4', nodeUID: 'uid-a4', evict: [], stay: [], collectedAt: ago(0.05), blockers: [{ code: 'pdbNotNow', object: { group: 'policy', kind: 'PodDisruptionBudget', namespace: 'search', name: 'query-api' }, message: 'A rollout is running, and until it is done no pod may move.', temporary: true }] },
    { ...PLAN, node: 'node-g1', nodeUID: 'uid-g1', evict: [], stay: [], collectedAt: ago(0.05), blockers: [{ code: 'gpu', object: { group: 'apps', kind: 'Deployment', namespace: 'search', name: 'embedder' }, message: 'Pods of Deployment search/embedder use a GPU (nvidia.com/gpu). They can take long to start, and may lose their work.', fix: { text: 'Set the annotation cluster-autoscaler.kubernetes.io/safe-to-evict: "true" on the pods if they can be moved at any time.', git: { annotation: 'cluster-autoscaler.kubernetes.io/safe-to-evict', value: 'true' } }, temporary: false }] },
  ],
});

const planned = (ago: Ago, dryRun: boolean, mayDecide: boolean): Drain => ({
  id: 'drn_1',
  node: PLAN.node,
  state: 'planned',
  dryRun,
  plan: { ...PLAN, collectedAt: ago(0.05) },
  price,
  plannedAt: ago(0.6),
  checkedAt: ago(0.05),
  ...(!dryRun && {
    approval: {
      state: 'pending',
      digest: 'sha256:5d2c1f0e',
      requestedAt: ago(0.6),
      expiresAt: ago(-23.4),
      requesterUnknown: false,
      allowSelf: false,
      mayDecide: mayDecide ? { approve: true, reject: true } : { approve: false, reject: false, code: 'forbidden', message: 'You need the role approver for the whole cluster' },
    },
  }),
});

const running = (ago: Ago): Drain => ({
  id: 'drn_2',
  node: WEST.node,
  state: 'running',
  dryRun: false,
  plan: { ...WEST, collectedAt: ago(0.2) },
  price,
  requestedBy: SAM,
  plannedAt: ago(1),
  checkedAt: ago(0.2),
  approval: { state: 'approved', digest: 'sha256:8a7b6c5d', requestedAt: ago(1), expiresAt: ago(-23), requesterUnknown: false, allowSelf: false, decision: { by: ALEX, at: ago(0.2), comment: 'Quiet hour' } },
  progress: {
    phase: 'evicting',
    message: 'Waits until the replacement of media/thumbnailer-84c6f9d7b-t5r2q is ready',
    startedAt: ago(0.15),
    cordonedAt: ago(0.14),
    updatedAt: ago(0.01),
    pods: WEST.evict.map(({ namespace, name }, i) => ({ namespace, name, state: (['ready', 'gone', 'waiting'] as const)[i] })),
  },
});

const ended = (id: string, node: string, ago: Ago, hours: number, more: Partial<Drain>): Drain => ({ id, node, state: 'ended', dryRun: false, plan: { ...PLAN, node, nodeUID: `uid-${node}`, collectedAt: ago(hours + 1), evict: [] }, plannedAt: ago(hours + 1), checkedAt: ago(hours + 1), endedAt: ago(hours), ...more });

const removed = (ago: Ago) => ended('drn_0', 'node-a8', ago, 30, { result: 'removed', message: 'Karpenter removed the node 4 minutes after its last pod had gone' });
const notReady = (ago: Ago) => ended('drn_3', 'node-a6', ago, 2, { result: 'rolledBack', reason: 'notReady', message: 'The replacement of shop/catalog-6d5f8c7b9-h2x4k wasn’t ready after 10 minutes. The node is uncordoned, and the pods that were evicted stay where they are' });

function draining({ scenario, params, ago }: MockContext): Draining | Response {
  const { cluster } = params;
  if (!scenario.clusters.includes(cluster)) return problem(404, 'not_found', 'There is no such cluster');
  if (scenario.database === 'none') return problem(501, 'not_configured', 'The server runs without a database');
  const what = scenario.drains?.[cluster];
  const base: Draining = { cluster, canDrain: cluster !== 'staging', connected: true, canStart: !scenario.recommends, settings: settings('off'), search: { nodes: 0, blocked: [] }, last: [] };
  if (!what) return base;
  const on: Draining = { ...base, canDrain: true, settings: settings(what === 'dryRun' ? 'dryRun' : 'on'), settingsBy: ALEX, settingsAt: ago(72), search: search(ago), last: [removed(ago)] };
  const admin = scenario.caller.role === 'admin';
  if (what === 'waits') return { ...on, current: planned(ago, false, admin) };
  if (what === 'dryRun') return { ...on, current: planned(ago, true, admin), last: [] };
  if (what === 'held') return { ...on, hold: { code: 'notReady', message: 'The pods of node-a6 didn’t get ready. Save the settings again to go on' }, last: [notReady(ago), removed(ago)] };
  return { ...on, connected: what !== 'away', current: running(ago), search: { nodes: 0, blocked: [] }, last: [] };
}

export const drainingRoutes: MockRoute[] = [{ path: '/clusters/:cluster/draining', answer: draining }];
