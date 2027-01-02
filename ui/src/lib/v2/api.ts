import {
  BadRequestError,
  normalizeAmounts,
  normalizeFleet,
  normalizePricing,
  normalizeUsageSeries,
  normalizeVerifiedSavings,
  type FleetQuery,
  type FleetReport,
  type MetricsAggregation,
  type PrometheusForecast,
  type UsageSeries,
  type VerifiedSavingsReport,
  type WorkloadScan,
} from '../api';
import { kindSelector, type WorkloadRef } from '../paths';
import type { WorkloadFilters } from '../workloadQuery';
import { withPhase, workloadRow } from './adapters';
import { done, etagOf, isUnavailable, ProblemError, unwrap, v2, type Schemas } from './client';
import type { operations } from './schema';

const PAGE = 1000;
/** More than one a day for half a year. */
const RECENT_CHANGES = 200;
export const MAX_WORKLOADS = 10_000;

export interface DiscoveredFilters {
  clusters?: string[];
  namespaces?: string[];
  kinds?: string[];
  search?: string;
  managed?: boolean;
  sort?: 'workload' | 'cpu' | 'memory' | 'cost';
  order?: 'asc' | 'desc';
}

interface Page<T> {
  items: T[];
  nextPageToken?: string;
  /** Some lists don't count. */
  total?: number;
}

/** Every page of an answer, up to `max`, without repeats when an item moves between pages. */
async function allPages<T>(read: (pageToken?: string) => Promise<Page<T>>, keyOf: (item: T) => string, max = MAX_WORKLOADS): Promise<{ items: T[]; total: number; truncated: boolean }> {
  const items = new Map<string, T>();
  let page: Page<T>;
  let pageToken: string | undefined;
  do {
    page = await read(pageToken);
    for (const item of page.items) items.set(keyOf(item), item);
    pageToken = page.nextPageToken;
  } while (pageToken && page.items.length > 0 && items.size < max);
  const kept = [...items.values()].slice(0, max);
  return { items: kept, total: Math.max(page.total ?? 0, kept.length), truncated: !!pageToken };
}

const workloadParams = (w: WorkloadRef) => ({
  path: { cluster: w.cluster, namespace: w.namespace, kind: kindSelector(w), name: w.name },
  query: { component: w.component || undefined },
});

function filterParams(f: Partial<WorkloadFilters>): NonNullable<operations['listWorkloads']['parameters']['query']> {
  return {
    cluster: f.clusters,
    namespace: f.namespaces,
    kind: f.kinds,
    direction: f.directions,
    autoscaler: f.autoscalers,
    conflicts: f.conflicts,
    included: f.included,
    convertible: f.convertible,
    search: f.search?.trim() || undefined,
  };
}

const WORKLOAD = '/clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}';
const ifMatch = (current: { revision: number }) => ({ header: { 'If-Match': etagOf(current) } });

/** Only replaces what the caller has seen, and only creates what isn't there. */
const ifUnchanged = (current: { revision: number } | undefined) => (current ? ifMatch(current) : { header: { 'If-None-Match': '*' } });

/** The request, with a message of our own when what it creates is there already. */
async function creating<T>(request: Promise<T>, taken: string): Promise<T> {
  try {
    return await request;
  } catch (error) {
    if (error instanceof ProblemError && error.status === 412) throw new ProblemError(taken, 409, 'exists');
    throw error;
  }
}

export interface ChangeFilters {
  clusters?: string[];
  namespace?: string;
  /** None for all that have a pull request. */
  phases?: NonNullable<NonNullable<operations['listChanges']['parameters']['query']>['phase']>;
  /** Only changes without a pull request whose approval is in this state. */
  approval?: NonNullable<NonNullable<operations['listChanges']['parameters']['query']>['approval']>;
  /** Only changes created at this time or later. */
  since?: string;
}

export type AlertFilters = Pick<NonNullable<operations['listAlerts']['parameters']['query']>, 'state' | 'severity' | 'namespace' | 'since' | 'before'> & { clusters?: string[] };
export type IncidentFilters = Pick<NonNullable<operations['listIncidents']['parameters']['query']>, 'state' | 'since'>;

/** What happened between two times, for one workload or for the picked clusters. */
export interface RecordedFilters {
  clusters?: string[];
  workload?: WorkloadRef;
  since: string;
  before: string;
}

const recordedParams = ({ clusters, workload: w, since, before }: RecordedFilters) => ({
  ...(w ? { cluster: [w.cluster], namespace: w.namespace, kind: kindSelector(w), name: w.name } : { cluster: clusters }),
  since,
  before,
});

export type AuditFilters = Omit<NonNullable<operations['listAuditEvents']['parameters']['query']>, 'pageSize' | 'pageToken'>;
export type ExportFormat = 'jsonl' | 'csv';

const NO_SIGN_IN: Schemas['Session'] = { signIn: { enabled: false, providers: [], recovery: false } };
/** How long a server that refused a parameter isn't asked with it. It can be updated while the page is open. */
const REFUSED_MS = 10 * 60_000;
let refusedPhaseAt = -Infinity;
let refusedMayApproveAt = -Infinity;

/** Older servers refuse `phase` and answer with all changes that have a pull request. The caller has to filter them. */
async function getChanges(query: NonNullable<operations['listChanges']['parameters']['query']>): Promise<Schemas['ChangeList']> {
  const get = async (q: typeof query) => {
    const list = await unwrap(v2.GET('/changes', { params: { query: q } }));
    return { ...list, items: list.items.map(withPhase) };
  };
  if (!query.phase) return get(query);
  const { phase, ...rest } = query;
  if (Date.now() - refusedPhaseAt < REFUSED_MS) return get(rest);
  try {
    return await get({ ...rest, phase });
  } catch (error) {
    if (!(error instanceof BadRequestError) || !error.message.includes('no parameter "phase"')) throw error;
    refusedPhaseAt = Date.now();
    return get(rest);
  }
}

/** The newest changes that the caller may approve, and how many there are. Older servers can't pick them, so only their newest pending ones count. */
async function getMine(clusters: string[], pageSize: number): Promise<{ items: Schemas['Change'][]; total: number }> {
  const cluster = clusters.length > 0 ? clusters : undefined;
  if (Date.now() - refusedMayApproveAt >= REFUSED_MS) {
    try {
      const { items, total } = await getChanges({ cluster, mayApprove: true, pageSize });
      return { items, total };
    } catch (error) {
      if (!(error instanceof BadRequestError) || !error.message.includes('no parameter "mayApprove"')) throw error;
      refusedMayApproveAt = Date.now();
    }
  }
  const items = (await getChanges({ cluster, approval: ['pending'], pageSize: 50 })).items.filter((c) => c.approval?.mayDecide?.approve);
  return { items, total: items.length };
}

type BlockerQuery = NonNullable<operations['listConsolidationBlockers']['parameters']['query']>;
type NodeQuery = NonNullable<operations['listConsolidationNodes']['parameters']['query']>;

export type BlockerFilters = Pick<BlockerQuery, 'cluster' | 'namespace' | 'autoscaler' | 'effect' | 'search' | 'resolved' | 'sort'>;
export type NodeFilters = Pick<NodeQuery, 'cluster' | 'autoscaler' | 'outcome' | 'blocker' | 'search' | 'sort' | 'order'>;

export const apiV2 = {
  /** Also for servers without sign-in: older ones don't know it, or ask for a key first. */
  getSession: async (): Promise<Schemas['Session']> => {
    try {
      return await unwrap(v2.GET('/auth/session'));
    } catch (error) {
      if (isUnavailable(error) || (error instanceof ProblemError && [401, 403, 404].includes(error.status))) return NO_SIGN_IN;
      throw error;
    }
  },

  logout: () => unwrap(v2.POST('/auth/logout')),

  recover: (key: string) => done(v2.POST('/auth/recovery', { body: { key } })),

  listPersonalTokens: () => unwrap(v2.GET('/auth/tokens')),

  createPersonalToken: (body: Schemas['PersonalTokenInput']) => unwrap(v2.POST('/auth/tokens', { body })),

  revokePersonalToken: (token: string) => done(v2.DELETE('/auth/tokens/{token}', { params: { path: { token } } })),

  /** One page of the people who have signed in or whom an identity provider has sent, by name. */
  listUsers: (search: string, pageToken?: string, pageSize = 100) => unwrap(v2.GET('/users', { params: { query: { search: search || undefined, pageSize, pageToken } } })),

  /** One page of the groups that identity providers have sent, by name. */
  listGroups: (search: string, pageToken?: string, pageSize = 100) => unwrap(v2.GET('/groups', { params: { query: { search: search || undefined, pageSize, pageToken } } })),

  listScimProviders: () => unwrap(v2.GET('/scim-providers')),


  endUserSessions: (user: string) => done(v2.DELETE('/users/{user}/sessions', { params: { path: { user } } })),

  getServerInfo: () => unwrap(v2.GET('/server-info')),

  listClusters: () => unwrap(v2.GET('/clusters')),

  /** All matching workloads, read page by page up to `max`. */
  listWorkloads: async (filters: Partial<WorkloadFilters> = {}, max = MAX_WORKLOADS): Promise<WorkloadScan> => {
    const query = filterParams(filters);
    // A workload that changes its place between two pages is on both.
    const items = new Map<string, Schemas['Workload']>();
    let page: Schemas['WorkloadList'];
    let pageToken: string | undefined;
    do {
      page = await unwrap(v2.GET('/workloads', { params: { query: { ...query, pageSize: PAGE, pageToken } } }));
      for (const w of page.items) items.set([w.cluster, w.namespace, w.group, w.kind, w.name, w.component].join('\0'), w);
      pageToken = page.nextPageToken;
    } while (pageToken && page.items.length > 0 && items.size < max);
    const kept = [...items.values()].slice(0, max);
    return {
      items: kept,
      rows: kept.map(workloadRow),
      total: Math.max(page.total, kept.length),
      truncated: !!pageToken,
      totals: normalizeAmounts(page.totals),
      convertedTotals: page.convertedTotals && normalizeAmounts(page.convertedTotals),
      pricing: normalizePricing(page.pricing),
    };
  },

  getWorkload: (w: WorkloadRef) => unwrap(v2.GET('/clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}', { params: workloadParams(w) })),

  getRecommendation: (w: WorkloadRef) =>
    unwrap(v2.GET('/clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}/recommendation', { params: workloadParams(w) })),

  /** The usage of a container, put together over the pods as `aggregation` says. */
  getMetrics: async (w: WorkloadRef, container: string, resource: Schemas['Resource'], window: string, aggregation: MetricsAggregation): Promise<UsageSeries> => {
    const { path, query } = workloadParams(w);
    const answer = await unwrap(
      v2.GET('/clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}/metrics', {
        params: { path, query: { ...query, container, resource, window, aggregation, podCount: true } },
      }),
    );
    return normalizeUsageSeries(answer);
  },

  getForecast: async (w: WorkloadRef, container: string, resource: Schemas['Resource'], window: string): Promise<PrometheusForecast> => {
    const { path, query } = workloadParams(w);
    return unwrap(
      v2.GET('/clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}/forecast', {
        params: { path, query: { ...query, container, resource, window, horizon: '24h', confidence: 0.95 } },
      }),
    );
  },

  getScalingForecast: (w: WorkloadRef) =>
    unwrap(v2.GET('/clusters/{cluster}/namespaces/{namespace}/workloads/{kind}/{name}/scaling-forecast', { params: workloadParams(w) })),

  /** One page of the changes of a workload, newest first. */
  listChanges: (w: WorkloadRef, pageToken?: string): Promise<Schemas['ChangeList']> =>
    getChanges({ cluster: [w.cluster], namespace: w.namespace, kind: kindSelector(w), name: w.name, component: w.component || undefined, pageSize: 20, pageToken }),

  /** The newest changes of a workload in one go, with those that have no pull request. */
  listRecentChanges: async (w: WorkloadRef): Promise<{ items: Schemas['Change'][]; more: boolean }> => {
    const query = { cluster: [w.cluster], namespace: w.namespace, kind: kindSelector(w), name: w.name, component: w.component || undefined, phase: ['all' as const], pageSize: RECENT_CHANGES };
    const { items, nextPageToken } = await getChanges(query);
    return { items, more: !!nextPageToken };
  },

  /** Changes that are ready but have no pull request yet. */
  listWaitingChanges: async (w: WorkloadRef): Promise<Schemas['Change'][]> => {
    const query = { cluster: [w.cluster], namespace: w.namespace, kind: kindSelector(w), name: w.name, component: w.component || undefined, phase: ['proposed' as const], pageSize: 5 };
    const { items } = await getChanges(query);
    // Older servers don't filter by the phase.
    return items.filter((c) => c.phase === 'proposed');
  },

  /** One page of the changes of all workloads, newest first. */
  listAllChanges: ({ clusters, namespace, phases, approval, since }: ChangeFilters, pageToken?: string) =>
    getChanges({ cluster: clusters, namespace: namespace || undefined, phase: phases, approval, since, pageSize: 50, pageToken }),

  getChange: async (change: string) => withPhase(await unwrap(v2.GET('/changes/{change}', { params: { path: { change } } }))),

  /** What waits for the approval of the caller, newest first. Own requests, which they can only reject, wait for somebody else. */
  listMyApprovals: async (clusters: string[]) => (await getMine(clusters, 50)).items,

  countMyApprovals: async (clusters: string[]) => (await getMine(clusters, 1)).total,

  /** How many changes wait for an approval. */
  countPendingApprovals: async () => ({ total: (await unwrap(v2.GET('/changes', { params: { query: { approval: ['pending'], pageSize: 1 } } }))).total }),

  /** Approves what has this digest, and nothing else. */
  approveChange: (change: string, body: Schemas['ChangeApprovalInput']) => unwrap(v2.POST('/changes/{change}/approve', { params: { path: { change } }, body })),

  rejectChange: (change: string, body: Schemas['ChangeRejectionInput']) => unwrap(v2.POST('/changes/{change}/reject', { params: { path: { change } }, body })),

  /** The agent undoes it as soon as it is connected. */
  undoChange: (change: string, message?: string) => unwrap(v2.POST('/changes/{change}/undo', { params: { path: { change } }, body: message ? { message } : {} })),

  /** Writes the values that the agent applied to Git. The answer is another change. */
  openPullRequest: (change: string) => unwrap(v2.POST('/changes/{change}/pull-request', { params: { path: { change } } })),

  getApplying: (cluster: string) => unwrap(v2.GET('/clusters/{cluster}/applying', { params: { path: { cluster } } })),

  /** Pauses or stops the changes of the agent, in one namespace or in the whole cluster. */
  setBrake: (cluster: string, namespace: string | undefined, body: Schemas['BrakeInput']) => unwrap(v2.PUT('/clusters/{cluster}/brake', { params: { path: { cluster }, query: { namespace } }, body })),

  /** Ends the pause or stop with this id, or that of the agent itself with `agent`. Another one stays, and is in the error. */
  endBrake: (cluster: string, namespace: string | undefined, id: string) => unwrap(v2.DELETE('/clusters/{cluster}/brake', { params: { path: { cluster }, query: { namespace, id } } })),

  listPolicies: () => unwrap(v2.GET('/policies')),

  listPolicyPresets: () => unwrap(v2.GET('/policy-presets')),

  getPolicy: (policy: string) => unwrap(v2.GET('/policies/{policy}', { params: { path: { policy } } })),

  /** Creates the policy, or replaces `current` if nobody changed it since. */
  savePolicy: (policy: string, body: Schemas['PolicyInput'], current?: { revision: number }) => {
    const request = unwrap(v2.PUT('/policies/{policy}', { params: { path: { policy }, ...ifUnchanged(current) }, body }));
    return current ? request : creating(request, `There is already a policy ${policy}`);
  },

  deletePolicy: (policy: string, current: { revision: number }) => done(v2.DELETE('/policies/{policy}', { params: { path: { policy }, ...ifMatch(current) } })),

  /** What the policy would change; what its deletion would change when `policy` is left out. */
  previewPolicy: (name: string, policy?: Schemas['PolicyInput']) => unwrap(v2.POST('/policies:preview', { body: { name, policy } })),

  listOverrides: (clusters: string[], pageToken?: string) => unwrap(v2.GET('/overrides', { params: { query: { cluster: clusters, pageSize: 100, pageToken } } })),

  getEffectiveSettings: (w: WorkloadRef) => unwrap(v2.GET(`${WORKLOAD}/effective-settings`, { params: workloadParams(w) })),

  getOverride: (w: WorkloadRef) => unwrap(v2.GET(`${WORKLOAD}/override`, { params: workloadParams(w) })),

  /** Creates the override, or replaces `current` if nobody changed it since. */
  saveOverride: (w: WorkloadRef, body: Schemas['OverrideInput'], current?: { revision: number }) => {
    const request = unwrap(v2.PUT(`${WORKLOAD}/override`, { params: { ...workloadParams(w), ...ifUnchanged(current) }, body }));
    return current ? request : creating(request, 'The workload has an override by now');
  },

  /** What the override would change; what its deletion would change when `override` is left out. */
  previewOverride: (w: WorkloadRef, override?: Schemas['OverrideInput']) => unwrap(v2.POST(`${WORKLOAD}/override:preview`, { params: workloadParams(w), body: { override } })),

  deleteOverride: (w: WorkloadRef, current: { revision: number }) => done(v2.DELETE(`${WORKLOAD}/override`, { params: { ...workloadParams(w), ...ifMatch(current) } })),

  listAccessRules: () => unwrap(v2.GET('/access-rules')),

  getAccessRule: (rule: string) => unwrap(v2.GET('/access-rules/{rule}', { params: { path: { rule } } })),

  /** Creates the rule, or replaces `current` if nobody changed it since. */
  saveAccessRule: (rule: string, body: Schemas['AccessRuleInput'], current?: { revision: number }) => {
    const request = unwrap(v2.PUT('/access-rules/{rule}', { params: { path: { rule }, ...ifUnchanged(current) }, body }));
    return current ? request : creating(request, `There is already an access rule ${rule}`);
  },

  deleteAccessRule: (rule: string, current: { revision: number }) => done(v2.DELETE('/access-rules/{rule}', { params: { path: { rule }, ...ifMatch(current) } })),

  listApiKeys: () =>
    allPages(
      (pageToken) => unwrap(v2.GET('/api-keys', { params: { query: { pageSize: PAGE, pageToken } } })),
      (key) => key.id,
    ),

  /** One page of the audit log, newest first. */
  listAuditEvents: (filters: AuditFilters, pageToken?: string) => unwrap(v2.GET('/audit-events', { params: { query: { ...filters, pageSize: 100, pageToken } } })),

  exportAuditEvents: (filters: AuditFilters, format: ExportFormat, signal?: AbortSignal): Promise<ReadableStream<Uint8Array>> =>
    unwrap<ReadableStream<Uint8Array>>(v2.GET('/audit-events:export', { params: { query: { ...filters, format } }, parseAs: 'stream', signal }) as never),

  createCluster: (body: Schemas['NewCluster']) => unwrap(v2.POST('/clusters', { body })),

  createBootstrapToken: (cluster: string, body: Schemas['NewBootstrapToken']) =>
    unwrap(v2.POST('/clusters/{cluster}/bootstrap-tokens', { params: { path: { cluster } }, body })),

  /** The last scan of each cluster, or of the given ones. */
  getDiscovery: (clusters: string[] = []) => unwrap(v2.GET('/discovery', { params: { query: { cluster: clusters } } })),

  listDiscoveredWorkloads: (filters: DiscoveredFilters = {}, max = MAX_WORKLOADS) =>
    allPages(
      (pageToken) =>
        unwrap(
          v2.GET('/discovery/workloads', {
            params: {
              query: {
                cluster: filters.clusters,
                namespace: filters.namespaces,
                kind: filters.kinds,
                search: filters.search?.trim() || undefined,
                managed: filters.managed,
                sort: filters.sort,
                order: filters.order,
                pageSize: PAGE,
                pageToken,
              },
            },
          }),
        ),
      (w) => [w.cluster, w.namespace, w.group, w.kind, w.name, w.component].join('\0'),
      max,
    ),

  listSkippedWorkloads: (clusters: string[] = [], max = MAX_WORKLOADS) =>
    allPages(
      (pageToken) => unwrap(v2.GET('/discovery/skipped', { params: { query: { cluster: clusters, pageSize: PAGE, pageToken } } })),
      (s) => [s.workload.cluster, s.workload.namespace, s.workload.group, s.workload.kind, s.workload.name, s.workload.component, s.reason].join('\0'),
      max,
    ),

  /** What is known about the nodes of each cluster, and why nothing newer is. */
  getConsolidation: (clusters: string[] = []) => unwrap(v2.GET('/consolidation', { params: { query: { cluster: clusters } } })),

  /** One page of what keeps nodes from being removed. */
  listBlockers: (filters: BlockerFilters, pageToken?: string) => unwrap(v2.GET('/consolidation/blockers', { params: { query: { ...filters, pageSize: 50, pageToken } } })),

  listWorkloadBlockers: (w: WorkloadRef) =>
    unwrap(v2.GET('/consolidation/blockers', { params: { query: { cluster: [w.cluster], namespace: [w.namespace], kind: [kindSelector(w)], name: w.name, pageSize: 20 } } })),

  listNodes: (filters: NodeFilters, pageToken?: string) => unwrap(v2.GET('/consolidation/nodes', { params: { query: { ...filters, pageSize: 50, pageToken } } })),

  /** What is emptied in a cluster, what would be, and the settings of that. */
  getDraining: (cluster: string) => unwrap(v2.GET('/clusters/{cluster}/draining', { params: { path: { cluster } } })),

  putDraining: (cluster: string, body: Schemas['DrainingSettings']) => unwrap(v2.PUT('/clusters/{cluster}/draining', { params: { path: { cluster } }, body })),

  /** Asks for the plan of one node. Without somebody who approves it, nothing happens. */
  requestDrain: (cluster: string, node: string) => unwrap(v2.POST('/clusters/{cluster}/drains', { params: { path: { cluster } }, body: { node } })),

  approveDrain: (cluster: string, drain: string, body: { digest: string; comment?: string }) => unwrap(v2.POST('/clusters/{cluster}/drains/{drain}/approve', { params: { path: { cluster, drain } }, body })),

  rejectDrain: (cluster: string, drain: string, body: { digest: string; comment: string }) => unwrap(v2.POST('/clusters/{cluster}/drains/{drain}/reject', { params: { path: { cluster, drain } }, body })),

  stopDrain: (cluster: string, drain: string, message?: string) => unwrap(v2.POST('/clusters/{cluster}/drains/{drain}/stop', { params: { path: { cluster, drain } }, body: message ? { message } : {} })),

  /** Opens a pull request that ends a blocker, or returns the one that is open for that. */
  proposeBlockerFix: (cluster: string, body: Schemas['BlockerFixRequest']) => unwrap(v2.POST('/clusters/{cluster}/blocker-fixes', { params: { path: { cluster } }, body })),

  listFitProfiles: (clusters: string[] = [], namespaces: string[] = []) =>
    unwrap(v2.GET('/fit-profiles', { params: { query: { cluster: clusters, namespace: namespaces } } })),

  getFitProfile: (cluster: string, namespace: string, name: string) =>
    unwrap(v2.GET('/clusters/{cluster}/namespaces/{namespace}/fit-profiles/{name}', { params: { path: { cluster, namespace, name } } })),

  listStrategies: () => unwrap(v2.GET('/strategies')),

  getStrategy: (name: string) => unwrap(v2.GET('/strategies/{name}', { params: { path: { name } } })),

  getSettings: () => unwrap(v2.GET('/settings')),

  /** What the pods cost in a window, grouped by namespace or controller, highest first. */
  getCosts: (window: string, groupBy: 'namespace' | 'controller', namespaces: string[] = []) =>
    unwrap(v2.GET('/costs', { params: { query: { window, groupBy, namespace: namespaces } } })),

  getCurrentCosts: () => unwrap(v2.GET('/costs/current')),

  getSavings: (clusters: string[] = []) => unwrap(v2.GET('/analytics/savings', { params: { query: { cluster: clusters } } })),

  getVerifiedSavings: async (clusters: string[] = []): Promise<VerifiedSavingsReport> =>
    normalizeVerifiedSavings(await unwrap(v2.GET('/analytics/verified-savings', { params: { query: { cluster: clusters } } }))),

  /** Total requests, limits and usage over time. */
  getFleet: async ({ clusters, namespaces, scope, window }: FleetQuery): Promise<FleetReport> =>
    normalizeFleet(await unwrap(v2.GET('/analytics/fleet', { params: { query: { cluster: clusters, namespace: namespaces, scope, window } } }))),

  /** One page of the alerts, the one that opened last first. */
  listAlerts: ({ clusters, ...filters }: AlertFilters, pageToken?: string, pageSize = 50) =>
    unwrap(v2.GET('/alerts', { params: { query: { ...filters, namespace: filters.namespace || undefined, cluster: clusters, pageSize, pageToken } } })),

  /** The alerts about a workload that were firing at some time in between. */
  listAlertsOf: (w: WorkloadRef, since: string, before: string, pageToken?: string) =>
    unwrap(v2.GET('/alerts', { params: { query: { ...recordedParams({ workload: w, since, before }), pageSize: PAGE, pageToken } } })),

  getAlert: (alert: string) => unwrap(v2.GET('/alerts/{alert}', { params: { path: { alert } } })),

  getAlertEvidence: (alert: string) => unwrap(v2.GET('/alerts/{alert}/evidence', { params: { path: { alert } } })),

  /** The server writes down who reads them, so only on request. */
  getAlertLogs: (alert: string) => unwrap(v2.GET('/alerts/{alert}/logs', { params: { path: { alert } } })),

  /** Opens the pull request of the fix, if it is still the one that was read. */
  proposeAlertFix: (alert: string, version: string) => unwrap(v2.POST('/alerts/{alert}/fix', { params: { path: { alert } }, body: { version } })),

  listIncidents: (filters: IncidentFilters, pageToken?: string) => unwrap(v2.GET('/incidents', { params: { query: { ...filters, pageSize: 50, pageToken } } })),

  listAlertRoutes: () => unwrap(v2.GET('/alert-routes')),

  getAlertRoute: (route: string) => unwrap(v2.GET('/alert-routes/{route}', { params: { path: { route } } })),

  /** Creates the route, or replaces `current` if nobody changed it since. */
  saveAlertRoute: (route: string, body: Schemas['AlertRouteInput'], current?: { revision: number }) => {
    const request = unwrap(v2.PUT('/alert-routes/{route}', { params: { path: { route }, ...ifUnchanged(current) }, body }));
    return current ? request : creating(request, `There is already a route ${route}`);
  },

  deleteAlertRoute: (route: string, current: { revision: number }) => done(v2.DELETE('/alert-routes/{route}', { params: { path: { route }, ...ifMatch(current) } })),

  /** Sends a message to every destination of the route. */
  testAlertRoute: (route: string) => unwrap(v2.POST('/alert-routes/{route}/test', { params: { path: { route } } })),

  /** The newest ones. */
  listMessages: () => unwrap(v2.GET('/messages')),

  listIntegrations: () => unwrap(v2.GET('/integrations')),

  getIntegration: (integration: string) => unwrap(v2.GET('/integrations/{integration}', { params: { path: { integration } } })),

  /** Only reads something there, so nobody gets a message. */
  testIntegration: (integration: string) => unwrap(v2.POST('/integrations/{integration}/test', { params: { path: { integration } } })),

  listClusterChanges: ({ types, ...filters }: RecordedFilters & { types?: Schemas['ClusterChangeType'][] }, pageToken?: string, pageSize = 100) =>
    unwrap(v2.GET('/cluster-changes', { params: { query: { ...recordedParams(filters), type: types, pageSize, pageToken } } })),

  listPromotions: (filters: RecordedFilters, pageToken?: string, pageSize = 100) => unwrap(v2.GET('/promotions', { params: { query: { ...recordedParams(filters), pageSize, pageToken } } })),

  listPromotionStages: (workload?: WorkloadRef, clusters: string[] = [], pageToken?: string) =>
    unwrap(
      v2.GET('/promotion-stages', {
        params: { query: { ...(workload ? { cluster: [workload.cluster], namespace: workload.namespace, kind: kindSelector(workload), name: workload.name } : { cluster: clusters }), pageSize: 100, pageToken } },
      }),
    ),
};
