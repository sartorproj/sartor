import type { Schemas } from './types.ts';

/* What agents apply without Git, in the scenarios where they may. */

type Ago = (hours: number) => string;
type Change = Schemas['Change'];
type Applied = Omit<Schemas['ChangeApplied'], 'over'>;

const SARTOR: Schemas['AuditActor'] = { kind: 'system', name: 'Sartor' };
const PERSON: Schemas['AuditActor'] = { kind: 'person', name: 'Sam Rivera' };

const NODES_NOT_READABLE = 'The agent may not read all nodes and pods, so it cannot tell whether a node has room for more. Running pods are not raised, and get the values when they are replaced.';

interface Made {
  phase: Schemas['ChangePhase'];
  applied: (pods: number, ago: Ago) => Applied;
}

const MADE: Record<string, Made> = {
  'prod-east/cart': {
    phase: 'applying',
    applied: (pods, ago) => ({ phase: 'First', since: ago(0.1), wanted: pods, live: 1 }),
  },
  'prod-east/catalog': {
    phase: 'merged',
    applied: (pods, ago) => ({
      phase: 'Waiting',
      since: ago(2),
      wanted: pods,
      live: 3,
      notices: [
        { reason: 'NodesNotReadable', message: NODES_NOT_READABLE, count: 2, pods: ['catalog-6d9f7c5b8-2xk4q', 'catalog-6d9f7c5b8-9wz7m'] },
        { reason: 'MemoryWithNextPod', message: 'These pods have less CPU now. They keep their memory until they are replaced.', count: pods - 5 },
      ],
    }),
  },
  'prod-east/pricing-worker': { phase: 'verified', applied: (pods, ago) => ({ phase: 'Done', since: ago(18), wanted: pods, live: pods, automatic: true, inGit: { state: 'Opened', change: OPENED } }) },
  'prod-east/ledger': {
    phase: 'undone',
    applied: (pods, ago) => ({
      phase: 'Undone',
      since: ago(26),
      wanted: pods,
      live: pods,
      undo: { requestedAt: ago(26.5), requestedBy: SARTOR, onlyMore: true, message: 'More OOM kills than before: 3 instead of 0.', sentAt: ago(26.5) },
    }),
  },
  'prod-east/fraud-scoring': {
    phase: 'failed',
    applied: (_, ago) => ({ phase: 'Failed', reason: 'FirstPodUnhealthy', message: 'the first pod was not ready for 5 minutes, so it has its old values again', since: ago(34) }),
  },
  'prod-east/auth': {
    phase: 'undone',
    applied: (pods, ago) => ({
      phase: 'Undoing',
      since: ago(0.2),
      wanted: pods,
      live: 4,
      undo: { requestedAt: ago(0.2), requestedBy: PERSON, onlyMore: false, message: 'Sign-in is slow since yesterday.', sentAt: ago(0.2) },
    }),
  },
  'staging/checkout-api': { phase: 'rolledOut', applied: (pods, ago) => ({ phase: 'Watching', since: ago(4), wanted: pods, live: pods }) },
};

/** The pull request of the automatic one. */
const OPENED = 'chg_automatic';
export const AUTOMATIC = 'prod-east/pricing-worker';

/** It lowered CPU and raised memory. Sartor's own undo gave the CPU back, and new pods keep the memory. */
const PARTLY = 'prod-east/ledger';

/** Waits for an approval where somebody can give one. */
const ASKS = 'prod-east/indexer';

const OF_PULL_REQUESTS = ['provider', 'number', 'url', 'state', 'waitingFor', 'verification'] as const;

/** Waits for an approval, like one that opens a pull request, but without anything about files. */
function waitingForAgent(change: Change, { approval, waitingFor }: Change): Change {
  const { state, requesters, requesterUnknown, allowSelf, policies, requestedAt, expiresAt, mayDecide, ruleChanges } = approval!;
  return {
    ...change,
    phase: 'proposed',
    applyWith: 'agent',
    waitingFor,
    approval: { state, digest: `digest-${change.id}`, requesters, requesterUnknown, allowSelf, policies, requestedAt, expiresAt, mayDecide, ruleChanges, applyWith: 'agent', fileChanges: [], hiddenFileChanges: false },
  };
}

/** The same changes, but some were made by the agent. */
export function withoutGit(changes: Change[], clusters: string[], ago: Ago): Change[] {
  const waiting = changes.find((c) => c.approval && clusters.includes(c.workload.cluster));
  return changes.flatMap((change) => {
    const { cluster, name } = change.workload;
    const made = clusters.includes(cluster) ? MADE[`${cluster}/${name}`] : undefined;
    const asks = waiting && `${cluster}/${name}` === ASKS && change.phase === 'opened';
    if (!made && !asks) return change;
    const rest = { ...change };
    for (const field of OF_PULL_REQUESTS) delete rest[field];
    if (!made) return waitingForAgent(rest, waiting!);
    if (`${cluster}/${name}` === PARTLY) rest.written = change.written.map((c) => ({ ...c, requests: { ...c.requests, memory: '1536Mi' } }));
    const { phase } = made;
    const applied = { ...made.applied(change.replicas ?? 1, ago), over: false };
    if (phase === 'applying' || phase === 'failed') delete rest.mergedAt;
    if (phase !== 'verified' && phase !== 'rolledOut') delete rest.rolledOutAt;
    const out: Change = { ...rest, phase, applyWith: 'agent', applied };
    if (!applied.automatic) return out;
    const open: Change = { ...change, id: OPENED, phase: 'opened', state: 'open', createdAt: ago(20) };
    for (const field of ['verification', 'rolledOutAt', 'mergedAt'] as const) delete open[field];
    return [open, out];
  });
}

const FOR_NEW_PODS = ['Batches', 'Waiting', 'Watching', 'Done'];

/** What new pods get: the values of the change, or where Sartor undid it the higher ones of before and after. */
function forNewPods(change: Change): Schemas['ApplyingNamespace']['changes'][number]['newPods'] {
  const partly = `${change.workload.cluster}/${change.workload.name}` === PARTLY;
  return Object.fromEntries(change.written.map(({ name, ...written }, i) => [name, partly ? { requests: { ...written.requests, cpu: change.before[i].requests?.cpu } } : written]));
}

export function applyingIn(cluster: string, changes: Change[], ago: Ago): Schemas['Applying'] {
  const own = changes.filter((c) => c.workload.cluster === cluster && c.applied);
  const namespace = (name: string, over: Partial<Schemas['ApplyingNamespace']> = {}): Schemas['ApplyingNamespace'] => ({
    name,
    stopped: false,
    stoppedInCluster: false,
    paused: false,
    pausedByAgent: false,
    notices: [],
    changes: own
      .filter((c) => c.workload.namespace === name)
      .map((c) => {
        const active = FOR_NEW_PODS.includes(c.applied!.phase!) || `${cluster}/${c.workload.name}` === PARTLY;
        return { id: c.id, workload: c.workload, phase: c.applied!.phase!, active, ...(active && { newPods: forNewPods(c) }), known: true };
      }),
    ...over,
  });
  if (cluster === 'staging') {
    return { cluster, canApply: true, brakes: [{ id: 'brk_1', level: 'pause', reason: 'Upgrade of the nodes', by: PERSON, at: ago(0.05) }], namespaces: [namespace('shop')] };
  }
  return {
    cluster,
    canApply: true,
    brakes: [{ id: 'brk_2', namespace: 'platform', level: 'stop', reason: 'Sign-in is slow since yesterday', by: PERSON, at: ago(0.2), sentAt: ago(0.2) }],
    namespaces: [namespace('shop'), namespace('payments', { paused: true, pausedByAgent: true }), namespace('platform', { stopped: true }), namespace('media', { stopped: true, stoppedInCluster: true })],
  };
}
