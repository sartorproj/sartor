import { PRICING } from '../fleet.ts';
import { problem, type MockContext, type MockRoute, type Schemas } from '../types.ts';
import { LONG_CLUSTER } from '../trouble.ts';
import { picked } from './fleet.ts';

type Blocker = Schemas['ConsolidationBlocker'];
type Node = Schemas['ConsolidationNode'];
type ObjectRef = Schemas['ConsolidationObject'];

const HOLDS = ['blocks', 'temporary', 'mayBlock'];

const MACHINES: Record<string, number> = { 'm6i.xlarge': 140.16, 'm6i.2xlarge': 280.32, 'g5.xlarge': 734.38 };

const deployment = (namespace: string, name: string): ObjectRef => ({ group: 'apps', kind: 'Deployment', namespace, name });

interface Thing extends Pick<Blocker, 'code' | 'autoscaler' | 'effect' | 'object' | 'message' | 'fix' | 'pods' | 'reason'> {
  cluster: string;
  id: string;
  workloads?: ObjectRef[];
  /** Hours since it was first seen, and since it is gone. */
  since: number;
  gone?: number;
}

const OWN_THINGS: Thing[] = [
  {
    cluster: 'prod-east',
    id: 'budget-checkout',
    code: 'pdbNeverAllows',
    autoscaler: 'karpenter',
    effect: 'blocks',
    object: { group: 'policy', kind: 'PodDisruptionBudget', namespace: 'shop', name: 'checkout-api' },
    workloads: [deployment('shop', 'checkout-api')],
    message: 'Its minAvailable is 100%, so none of the pods can ever move.',
    fix: { text: 'Set maxUnavailable to 1 instead of minAvailable.', warning: 'One pod less can serve requests while another one starts.', git: { oneAtATime: true } },
    pods: 3,
    since: 700,
  },
  {
    cluster: 'prod-east',
    id: 'keep-transcoder',
    code: 'doNotDisrupt',
    autoscaler: 'karpenter',
    effect: 'blocks',
    object: deployment('media', 'transcoder'),
    message: 'Its pods have karpenter.sh/do-not-disrupt, so Karpenter leaves their nodes alone.',
    fix: { text: 'Remove the annotation, or run these pods in a NodePool of their own.', warning: 'A video that is being converted starts again on the new node.', git: { annotation: 'karpenter.sh/do-not-disrupt' } },
    pods: 2,
    reason: 'otherBlockers',
    since: 460,
  },
  {
    cluster: 'prod-east',
    id: 'lonely-pod',
    code: 'podWithoutController',
    autoscaler: 'karpenter',
    effect: 'blocks',
    object: { kind: 'Pod', namespace: 'media', name: 'debug-shell' },
    message: 'Nothing would create this pod again, so Karpenter keeps its node.',
    fix: { text: 'Delete the pod if nobody needs it, or run it as a Deployment.' },
    pods: 1,
    reason: 'otherBlockers',
    since: 95,
  },
  {
    cluster: 'prod-east',
    id: 'pool-budget',
    code: 'budgetZero',
    autoscaler: 'karpenter',
    effect: 'blocks',
    object: { group: 'karpenter.sh', kind: 'NodePool', name: 'gpu' },
    message: 'A budget of the NodePool allows 0 disruptions at any time.',
    fix: { text: 'Allow at least 1 node in the budget, also only at night.' },
    pods: 0,
    reason: 'noRoom',
    since: 1300,
  },
  {
    cluster: 'prod-east',
    id: 'rollout-query',
    code: 'pdbNotNow',
    autoscaler: 'karpenter',
    effect: 'temporary',
    object: { group: 'policy', kind: 'PodDisruptionBudget', namespace: 'search', name: 'query-api' },
    workloads: [deployment('search', 'query-api')],
    message: 'A rollout is running, and until it is done no pod may move.',
    pods: 3,
    reason: 'temporary',
    since: 1,
  },
  {
    cluster: 'prod-east',
    id: 'old-annotation',
    code: 'outdatedAnnotation',
    autoscaler: 'karpenter',
    effect: 'none',
    object: deployment('platform', 'notifications'),
    message: 'Its pods have karpenter.sh/do-not-evict, which has no effect since Karpenter 1.0.',
    fix: { text: 'Use karpenter.sh/do-not-disrupt, or remove it.' },
    pods: 1,
    reason: 'noEffect',
    since: 2000,
  },
  {
    cluster: 'prod-west',
    id: 'system-pod',
    code: 'systemPod',
    autoscaler: 'clusterAutoscaler',
    effect: 'blocks',
    object: deployment('kube-system', 'metrics-relay'),
    message: 'The Cluster Autoscaler only moves pods in kube-system that have a PodDisruptionBudget.',
    fix: { text: 'Add a PodDisruptionBudget with maxUnavailable 1.' },
    pods: 1,
    since: 350,
  },
  {
    cluster: 'prod-west',
    id: 'ledger-storage',
    code: 'localStorage',
    autoscaler: 'clusterAutoscaler',
    effect: 'mayBlock',
    object: { group: 'apps', kind: 'StatefulSet', namespace: 'payments', name: 'ledger' },
    message: 'Its pods have an emptyDir volume. Whether that holds the node depends on a setting that can’t be read.',
    fix: { text: 'Set cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes for the volume.', warning: 'What is in the volume is lost when the pod moves.' },
    pods: 2,
    reason: 'notSure',
    since: 510,
  },
  {
    cluster: 'prod-east',
    id: 'budget-cart',
    code: 'pdbNeverAllows',
    autoscaler: 'karpenter',
    effect: 'blocks',
    object: { group: 'policy', kind: 'PodDisruptionBudget', namespace: 'shop', name: 'cart' },
    workloads: [deployment('shop', 'cart')],
    message: 'It needed 2 available pods, and the Deployment has 2.',
    fix: { text: 'Set maxUnavailable to 1 instead of minAvailable.' },
    pods: 2,
    since: 900,
    gone: 120,
  },
];

const OUTCOMES: Record<string, string> = {
  removable: 'Its pods fit on other nodes.',
  goesAnyway: 'Nothing holds it, so the autoscaler can remove it by itself.',
  noRoom: 'Its pods fit nowhere else.',
  temporary: 'A rollout is running.',
  recent: 'The node isn’t a day old.',
  notSure: 'The smallest size of its node group isn’t known.',
};

type Spec = [cluster: string, name: string, pool: string, machine: string, outcome: Node['outcome'], heldBy: string[], cpu: number, memory: number];

const OF_THREE: Spec[] = [
  ['prod-east', 'node-a1', 'general', 'm6i.2xlarge', 'removable', ['budget-checkout'], 0.31, 0.44],
  ['prod-east', 'node-a2', 'general', 'm6i.2xlarge', 'removable', ['budget-checkout'], 0.27, 0.38],
  ['prod-east', 'node-a3', 'general', 'm6i.xlarge', 'removable', ['keep-transcoder', 'lonely-pod'], 0.42, 0.21],
  ['prod-east', 'node-a4', 'general', 'm6i.xlarge', 'temporary', ['rollout-query'], 0.58, 0.61],
  ['prod-east', 'node-a5', 'general', 'm6i.xlarge', 'noRoom', ['old-annotation'], 0.91, 0.87],
  ['prod-east', 'node-a6', 'general', 'm6i.xlarge', 'recent', [], 0.12, 0.09],
  ['prod-east', 'node-a7', 'general', 'm6i.xlarge', 'goesAnyway', [], 0.05, 0.08],
  ['prod-east', 'node-g1', 'gpu', 'g5.xlarge', 'noRoom', ['pool-budget'], 0.74, 0.66],
  ['prod-east', 'node-g2', 'gpu', 'g5.xlarge', 'noRoom', ['pool-budget'], 0.79, 0.7],
  ['prod-west', 'node-b1', 'workers', 'spot', 'removable', ['system-pod'], 0.18, 0.24],
  ['prod-west', 'node-b2', 'workers', 'm6i.xlarge', 'notSure', ['ledger-storage'], 0.33, 0.4],
  ['prod-west', 'node-b3', 'workers', 'm6i.xlarge', 'notSure', ['ledger-storage'], 0.35, 0.52],
  ['prod-west', 'node-b4', 'workers', 'm6i.xlarge', 'noRoom', [], 0.88, 0.81],
];

/** More clusters with the nodes of prod-east. Of the second nobody can say what could go, and the third has no autoscaler. */
const [UNSURE, WITHOUT_AUTOSCALER] = ['example-cluster-2', 'example-cluster-7'];
const ALIKE = ['example-cluster-1', UNSURE, WITHOUT_AUTOSCALER, LONG_CLUSTER];
const idIn = (cluster: string, id: string) => `${cluster}-${id}`;
const ofEast = <T,>(all: T[], cluster: (item: T) => string, copy: (item: T, name: string) => T) => [...all, ...ALIKE.flatMap((name) => all.filter((item) => cluster(item) === 'prod-east').map((item) => copy(item, name)))];
const NODES = ofEast(OF_THREE, ([cluster]) => cluster, ([, name, pool, machine, outcome, heldBy, ...rest], cluster): Spec => [cluster, name, pool, machine, outcome === 'removable' && [UNSURE, WITHOUT_AUTOSCALER].includes(cluster) ? 'notSure' : outcome, heldBy.map((id) => idIn(cluster, id)), ...rest]);
const THINGS = ofEast(OWN_THINGS, (t) => t.cluster, (t, cluster) => ({ ...t, cluster, id: idIn(cluster, t.id) }));

const refOf = ({ id, code, effect, object }: Thing): Schemas['ConsolidationBlockerRef'] => ({ id, code, effect, object });

function nodesOf({ scenario, ago }: MockContext): Node[] {
  if (scenario.empty || scenario.database === 'none') return [];
  return NODES.filter(([cluster]) => scenario.clusters.includes(cluster)).map(([cluster, name, pool, machine, outcome, heldBy, cpuRequested, memoryRequested]) => {
    const price = MACHINES[machine];
    return {
      cluster,
      name,
      autoscaler: cluster === 'prod-west' ? 'clusterAutoscaler' : 'karpenter',
      pool,
      instanceType: machine === 'spot' ? 'm6i.xlarge' : machine,
      region: 'us-east-1',
      zone: 'us-east-1a',
      spot: machine === 'spot',
      createdAt: ago(outcome === 'recent' ? 6 : 800),
      pods: Math.round(cpuRequested * 20),
      cpuRequested,
      memoryRequested,
      outcome,
      message: OUTCOMES[outcome],
      blockers: heldBy.map((id) => refOf(THINGS.find((t) => t.id === id)!)),
      ...(price === undefined ? { noPrice: 'spot' } : { price: { perMonth: price, basis: 'machineType', currency: 'USD', asOf: PRICING.asOf } }),
      savingPerMonth: outcome === 'removable' ? (price ?? 0) : 0,
      ...(heldBy.some((id) => id.endsWith('keep-transcoder')) && { warnings: ['A video that is being converted starts again.'] }),
    };
  });
}

const savingOf = (nodes: Node[]): Schemas['ConsolidationSaving'] => ({ nodes: nodes.length, withoutPrice: nodes.filter((n) => !n.price).length, perMonth: +nodes.reduce((sum, n) => sum + n.savingPerMonth, 0).toFixed(2) });

function blockersOf(context: MockContext, gone: boolean): Blocker[] {
  const { scenario, ago } = context;
  const nodes = nodesOf(context);
  if (nodes.length === 0) return [];
  return THINGS.filter((t) => scenario.clusters.includes(t.cluster) && (t.gone !== undefined) === gone).map(({ since, gone: goneSince, ...t }) => {
    const held = nodes.filter((n) => n.blockers.some((b) => b.id === t.id));
    const removable = held.filter((n) => n.outcome === 'removable');
    const others = held.flatMap((n) => n.blockers).filter((b) => b.id !== t.id);
    return {
      ...t,
      workloadCount: t.workloads?.length ?? 0,
      nodes: held.length || 1,
      alone: savingOf(removable.filter((n) => n.blockers.length === 1)),
      together: savingOf(removable),
      currency: 'USD',
      ...(t.reason === 'otherBlockers' && { otherBlockers: others, otherBlockerCount: others.length }),
      since: ago(since),
      ...(goneSince !== undefined && { resolvedAt: ago(goneSince) }),
    };
  });
}

function consolidation(context: MockContext): Schemas['Consolidation'] {
  const { scenario, ago } = context;
  const nodes = nodesOf(context);
  return {
    items: scenario.clusters.filter(picked(context)).map((cluster): Schemas['ClusterConsolidation'] => {
      if (scenario.empty) return { cluster, state: 'pending', message: 'The agent reads the nodes for the first time.' };
      if (scenario.database === 'none') return { cluster, state: 'noAgent', message: 'Only an agent can collect the nodes and what holds them.' };
      const own = nodes.filter((n) => n.cluster === cluster);
      if (own.length === 0) return { cluster, state: 'off', message: 'The agent doesn’t collect the nodes. Turn on consolidation in the values of its chart.' };
      const away = cluster === 'prod-west';
      const outcomes: Record<string, number> = {};
      for (const { outcome } of own) outcomes[outcome] = (outcomes[outcome] ?? 0) + 1;
      return {
        cluster,
        ...(away ? { state: 'disconnected', message: 'The agent was last seen 5 hours ago.' } : { state: 'ready' }),
        report: {
          collectedAt: ago(away ? 5 : 0.1),
          partial: away,
          ...(away && { missing: ['PersistentVolume'], notes: ['These kinds couldn’t be read: PersistentVolume.'] }),
          autoscalers: cluster === WITHOUT_AUTOSCALER ? [] : [away ? { name: 'clusterAutoscaler', managed: true, nodes: own.length } : { name: 'karpenter', version: '1.12.0', managed: false, nodes: own.length }],
          pricing: { source: 'list', currency: 'USD', asOf: PRICING.asOf },
          totals: { nodes: own.length, blocked: own.filter((n) => n.blockers.some((b) => HOLDS.includes(b.effect))).length, removable: savingOf(own.filter((n) => n.outcome === 'removable')), outcomes },
        },
      };
    }),
  };
}

/** Whether a text or one of a list of values is what the query asks for, or it asks for none. */
const asksFor = ({ query }: MockContext, name: string, ...values: Array<string | undefined>) => {
  const wanted = query.getAll(name);
  return wanted.length === 0 || values.some((v) => v !== undefined && wanted.includes(v));
};
const finds = ({ query }: MockContext, ...names: Array<string | undefined>) => {
  const wanted = query.get('search')?.toLowerCase() ?? '';
  return names.some((n) => n?.toLowerCase().includes(wanted));
};

function blockerList(context: MockContext): Schemas['ConsolidationBlockerList'] {
  const { query } = context;
  const inCluster = picked(context);
  const kind = query.get('kind')?.split('.')[0];
  const items = blockersOf(context, query.get('resolved') === 'true').filter((b) => {
    const objects = [b.object, ...(b.workloads ?? [])];
    return (
      inCluster(b.cluster) &&
      asksFor(context, 'effect', b.effect) &&
      asksFor(context, 'autoscaler', b.autoscaler) &&
      finds(context, ...objects.map((o) => o.name)) &&
      objects.some((o) => asksFor(context, 'namespace', o.namespace) && asksFor(context, 'name', o.name) && (!kind || kind === o.kind))
    );
  });
  const sort = query.get('sort');
  items.sort((a, b) => (sort === 'nodes' ? b.nodes - a.nodes : sort === 'since' ? Date.parse(b.since) - Date.parse(a.since) : b.alone.perMonth - a.alone.perMonth || b.together.perMonth - a.together.perMonth || b.nodes - a.nodes));
  return { items, total: items.length };
}

function nodeList(context: MockContext): Schemas['ConsolidationNodeList'] {
  const { query } = context;
  const inCluster = picked(context);
  const items = nodesOf(context).filter(
    (n) => inCluster(n.cluster) && asksFor(context, 'outcome', n.outcome) && asksFor(context, 'autoscaler', n.autoscaler) && asksFor(context, 'blocker', ...n.blockers.map((b) => b.id)) && finds(context, n.name, n.pool),
  );
  const sort = query.get('sort');
  const price = (n: Node) => n.price?.perMonth ?? -1;
  items.sort((a, b) => (sort === 'name' ? a.name.localeCompare(b.name) : (sort === 'price' ? 0 : b.savingPerMonth - a.savingPerMonth) || price(b) - price(a)));
  return { items, total: items.length };
}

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

export const nodesRoutes: MockRoute[] = [
  { path: '/consolidation', answer: consolidation },
  { path: '/consolidation/blockers', answer: blockerList },
  { path: '/consolidation/nodes', answer: nodeList },
  { path: '/clusters/:cluster/draining', answer: draining },
];
