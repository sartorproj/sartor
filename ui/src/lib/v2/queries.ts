import { infiniteQueryOptions, queryOptions, skipToken } from '@tanstack/react-query';
import { agentIsAsked } from '../applying';
import { isMoving } from '../draining';
import type { WorkloadRef } from '../paths';
import type { WorkloadFilters } from '../workloadQuery';
import { apiV2, type AlertFilters, type AuditFilters, type BlockerFilters, type ChangeFilters, type IncidentFilters, type NodeFilters, type RecordedFilters } from './api';
import { isMissing, ProblemError, retryUnlessFinal, type Schemas } from './client';

const REFRESH_MS = 30_000;
const AGENT_MS = 3_000;
/** Reading all workloads takes one request for every 1,000, so many of them are read less often. */
const REFRESH_MS_PER_WORKLOAD = 100;

/** All workloads, shared by the pages. */
export const workloadsQuery = (filters: Partial<WorkloadFilters> = {}) =>
  queryOptions({
    queryKey: ['v2', 'workloads', filters],
    queryFn: () => apiV2.listWorkloads(filters),
    refetchInterval: (query) => Math.max(REFRESH_MS, (query.state.data?.items.length ?? 0) * REFRESH_MS_PER_WORKLOAD),
    staleTime: 10_000,
    retry: retryUnlessFinal,
  });

const SERVER_MS = 60_000;
const SERVER_RETRY_MS = 10_000;

export const serverInfoQuery = () =>
  queryOptions({
    queryKey: ['v2', 'server-info'],
    queryFn: apiV2.getServerInfo,
    refetchInterval: (query) => (query.state.error ? SERVER_RETRY_MS : SERVER_MS),
    retry: false,
  });

/** Whether somebody has to sign in, and who has. Another tab can change it. */
export const sessionQuery = () =>
  queryOptions({
    queryKey: ['v2', 'session'],
    queryFn: apiV2.getSession,
    refetchInterval: (query) => (query.state.error ? SERVER_RETRY_MS : SERVER_MS),
    refetchOnWindowFocus: 'always',
    retry: false,
  });

export const personalTokensQuery = () => queryOptions({ queryKey: ['v2', 'personal-tokens'], queryFn: apiV2.listPersonalTokens, retry: retryUnlessFinal });

export const usersQuery = (search: string) =>
  infiniteQueryOptions({
    queryKey: ['v2', 'users', search],
    queryFn: ({ pageParam }) => apiV2.listUsers(search, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextPageToken,
    retry: retryUnlessFinal,
  });

export const groupsQuery = (search: string) =>
  infiniteQueryOptions({
    queryKey: ['v2', 'groups', search],
    queryFn: ({ pageParam }) => apiV2.listGroups(search, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextPageToken,
    // The identity provider sends them on its own, and after a restore of the database one waits for that.
    refetchInterval: SERVER_MS,
    retry: retryUnlessFinal,
  });

export const scimProvidersQuery = () =>
  queryOptions({ queryKey: ['v2', 'scim-providers'], queryFn: apiV2.listScimProviders, refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const clustersQuery = () =>
  queryOptions({ queryKey: ['v2', 'clusters'], queryFn: apiV2.listClusters, refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const savingsQuery = (clusters: string[] = []) =>
  queryOptions({ queryKey: ['v2', 'savings', clusters], queryFn: () => apiV2.getSavings(clusters), refetchInterval: SERVER_MS, retry: retryUnlessFinal });

/** What merged changes saved, and what became of each. */
export const verifiedSavingsQuery = (clusters: string[] = []) =>
  queryOptions({ queryKey: ['v2', 'verified-savings', clusters], queryFn: () => apiV2.getVerifiedSavings(clusters), refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const workloadQuery = (w: WorkloadRef | undefined) =>
  queryOptions({ queryKey: ['v2', 'workload', w], queryFn: w ? () => apiV2.getWorkload(w) : skipToken, retry: retryUnlessFinal });

export const recommendationQuery = (w: WorkloadRef) =>
  queryOptions({ queryKey: ['v2', 'recommendation', w], queryFn: () => apiV2.getRecommendation(w), retry: retryUnlessFinal });

/** The server makes a new forecast once an hour. */
const FORECAST_MS = 5 * 60_000;

export const scalingForecastQuery = (w: WorkloadRef) =>
  queryOptions({ queryKey: ['v2', 'scaling-forecast', w], queryFn: () => apiV2.getScalingForecast(w), refetchInterval: FORECAST_MS, retry: retryUnlessFinal });

export const changesQuery = (w: WorkloadRef) =>
  infiniteQueryOptions({
    queryKey: ['v2', 'changes', w],
    queryFn: ({ pageParam }) => apiV2.listChanges(w, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextPageToken,
    retry: retryUnlessFinal,
  });

/** For the timeline, which shows all that happened in its time at once. */
export const recentChangesQuery = (w: WorkloadRef) =>
  queryOptions({ queryKey: ['v2', 'changes-recent', w], queryFn: () => apiV2.listRecentChanges(w), refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const waitingChangesQuery = (w: WorkloadRef) =>
  queryOptions({ queryKey: ['v2', 'changes-waiting', w], queryFn: () => apiV2.listWaitingChanges(w), refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const allChangesQuery = (filters: ChangeFilters) =>
  infiniteQueryOptions({
    queryKey: ['v2', 'changes-all', filters],
    queryFn: ({ pageParam }) => apiV2.listAllChanges(filters, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextPageToken,
    refetchInterval: SERVER_MS,
    retry: retryUnlessFinal,
  });

/** An approved change is written, or asked for again, within seconds. */
const APPROVED_MS = 3_000;

/** Somebody waits for an undo until the agent has it. An error comes again with the next try. */
const undoMs = (applied: Schemas['ChangeApplied'] | undefined) =>
  !applied?.undo || applied.over ? SERVER_MS : applied.undo.sentAt || applied.undo.error ? REFRESH_MS : AGENT_MS;

export const changeQuery = (id: string) =>
  queryOptions({
    queryKey: ['v2', 'change', id],
    queryFn: () => apiV2.getChange(id),
    refetchInterval: ({ state }) => (state.error ? SERVER_MS : state.data?.approval?.state === 'approved' ? APPROVED_MS : undoMs(state.data?.applied)),
    retry: retryUnlessFinal,
  });

export const pendingApprovalsQuery = () =>
  queryOptions({ queryKey: ['v2', 'pending-approvals'], queryFn: apiV2.countPendingApprovals, refetchInterval: SERVER_MS, retry: retryUnlessFinal });

/** What the agent of a cluster applies without Git, and what holds it up. */
export const applyingQuery = (cluster: string) =>
  queryOptions({
    queryKey: ['v2', 'applying', cluster], queryFn: () => apiV2.getApplying(cluster), retry: retryUnlessFinal,
    refetchInterval: ({ state }) => (state.data && agentIsAsked(state.data) ? AGENT_MS : REFRESH_MS),
  });

export const policiesQuery = () =>
  queryOptions({ queryKey: ['v2', 'policies'], queryFn: apiV2.listPolicies, refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const policyPresetsQuery = () =>
  queryOptions({ queryKey: ['v2', 'policy-presets'], queryFn: apiV2.listPolicyPresets, staleTime: Infinity, retry: retryUnlessFinal });

export const policyQuery = (name: string) =>
  queryOptions({ queryKey: ['v2', 'policy', name], queryFn: () => apiV2.getPolicy(name), retry: retryUnlessFinal });

export const accessRulesQuery = () =>
  queryOptions({ queryKey: ['v2', 'access-rules'], queryFn: apiV2.listAccessRules, refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const accessRuleQuery = (name: string) =>
  queryOptions({ queryKey: ['v2', 'access-rule', name], queryFn: () => apiV2.getAccessRule(name), retry: retryUnlessFinal });

export const apiKeysQuery = () => queryOptions({ queryKey: ['v2', 'api-keys'], queryFn: apiV2.listApiKeys, refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const auditEventsQuery = (filters: AuditFilters) =>
  infiniteQueryOptions({
    queryKey: ['v2', 'audit-events', filters],
    queryFn: ({ pageParam }) => apiV2.listAuditEvents(filters, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextPageToken,
    // A refresh reads all loaded pages again, so it stops once somebody goes back in time.
    refetchInterval: (query) => ((query.state.data?.pages.length ?? 0) > 1 ? false : SERVER_MS),
    retry: retryUnlessFinal,
  });

export const overridesQuery = (clusters: string[] = []) =>
  infiniteQueryOptions({
    queryKey: ['v2', 'overrides', clusters],
    queryFn: ({ pageParam }) => apiV2.listOverrides(clusters, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextPageToken,
    refetchInterval: SERVER_MS,
    retry: retryUnlessFinal,
  });

export const effectiveSettingsQuery = (w: WorkloadRef) =>
  queryOptions({ queryKey: ['v2', 'effective-settings', w], queryFn: () => apiV2.getEffectiveSettings(w), refetchInterval: SERVER_MS, retry: retryUnlessFinal });

/** Null when the workload has no override. */
export const overrideQuery = (w: WorkloadRef) =>
  queryOptions({
    queryKey: ['v2', 'override', w],
    queryFn: async (): Promise<Schemas['Override'] | null> => {
      try {
        return await apiV2.getOverride(w);
      } catch (error) {
        if (isMissing(error)) return null;
        throw error;
      }
    },
    retry: retryUnlessFinal,
  });

const DISCOVERY_PENDING_MS = 10_000;
const REFRESH_30S_MS = 30_000;

export const discoveryQuery = (clusters: string[] = []) =>
  queryOptions({
    queryKey: ['v2', 'discovery', clusters],
    queryFn: () => apiV2.getDiscovery(clusters),
    refetchInterval: (query) => (query.state.data?.items.some((item) => item.state === 'pending') ? DISCOVERY_PENDING_MS : SERVER_MS),
    staleTime: 10_000,
    retry: retryUnlessFinal,
  });

/** Those without a Tailoring; a policy can still apply to them. */
export const discoveredWorkloadsQuery = (clusters: string[] = []) =>
  queryOptions({
    queryKey: ['v2', 'discovery-workloads', clusters],
    queryFn: () => apiV2.listDiscoveredWorkloads({ clusters, managed: false }),
    refetchInterval: SERVER_MS,
    staleTime: 10_000,
    retry: retryUnlessFinal,
  });

export const skippedWorkloadsQuery = (clusters: string[] = []) =>
  queryOptions({
    queryKey: ['v2', 'discovery-skipped', clusters],
    queryFn: () => apiV2.listSkippedWorkloads(clusters),
    refetchInterval: SERVER_MS,
    staleTime: 10_000,
    retry: retryUnlessFinal,
  });

export const consolidationQuery = (clusters: string[] = []) =>
  queryOptions({
    queryKey: ['v2', 'consolidation', clusters],
    queryFn: () => apiV2.getConsolidation(clusters),
    refetchInterval: (query) => (query.state.data?.items.some((item) => item.state === 'pending') ? DISCOVERY_PENDING_MS : SERVER_MS),
    retry: retryUnlessFinal,
  });

export const blockersQuery = (filters: BlockerFilters) =>
  infiniteQueryOptions({
    queryKey: ['v2', 'consolidation-blockers', filters],
    queryFn: ({ pageParam }) => apiV2.listBlockers(filters, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextPageToken,
    refetchInterval: SERVER_MS,
    retry: retryUnlessFinal,
  });

export const workloadBlockersQuery = (w: WorkloadRef) =>
  queryOptions({ queryKey: ['v2', 'workload-blockers', w], queryFn: () => apiV2.listWorkloadBlockers(w), refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const nodesQuery = (filters: NodeFilters) =>
  infiniteQueryOptions({
    queryKey: ['v2', 'consolidation-nodes', filters],
    queryFn: ({ pageParam }) => apiV2.listNodes(filters, pageParam),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextPageToken,
    refetchInterval: SERVER_MS,
    retry: retryUnlessFinal,
  });

export const drainingQuery = (cluster: string) =>
  queryOptions({
    queryKey: ['v2', 'draining', cluster],
    queryFn: () => apiV2.getDraining(cluster),
    refetchInterval: (query) => (query.state.data && isMoving(query.state.data) ? AGENT_MS : REFRESH_MS),
    retry: retryUnlessFinal,
  });

export const fitProfilesQuery = (clusters: string[] = []) =>
  queryOptions({
    queryKey: ['v2', 'fit-profiles', clusters],
    queryFn: () => apiV2.listFitProfiles(clusters),
    refetchInterval: REFRESH_30S_MS,
    retry: retryUnlessFinal,
  });

export const fitProfileQuery = (ref: { cluster: string; namespace: string; name: string } | undefined) =>
  queryOptions({
    queryKey: ['v2', 'fit-profile', ref],
    queryFn: ref ? () => apiV2.getFitProfile(ref.cluster, ref.namespace, ref.name) : skipToken,
    retry: retryUnlessFinal,
  });

export const strategiesQuery = () =>
  queryOptions({ queryKey: ['v2', 'strategies'], queryFn: apiV2.listStrategies, refetchInterval: REFRESH_30S_MS, retry: retryUnlessFinal });

export const strategyQuery = (name: string | undefined) =>
  queryOptions({
    queryKey: ['v2', 'strategy', name],
    queryFn: name ? () => apiV2.getStrategy(name) : skipToken,
    retry: retryUnlessFinal,
  });

export const costsQuery = (window: string, groupBy: 'namespace' | 'controller', namespaces: string[] = []) =>
  queryOptions({
    queryKey: ['v2', 'costs', window, groupBy, namespaces],
    queryFn: () => apiV2.getCosts(window, groupBy, namespaces),
    refetchInterval: SERVER_MS,
    retry: retryUnlessFinal,
  });

export const currentCostsQuery = () =>
  queryOptions({
    queryKey: ['v2', 'costs-current'],
    queryFn: apiV2.getCurrentCosts,
    refetchInterval: REFRESH_30S_MS,
    retry: retryUnlessFinal,
  });

export const settingsQuery = () =>
  queryOptions({ queryKey: ['v2', 'settings'], queryFn: apiV2.getSettings, refetchInterval: REFRESH_30S_MS, retry: retryUnlessFinal });

const paged = {
  initialPageParam: undefined as string | undefined,
  getNextPageParam: (last: { nextPageToken?: string }) => last.nextPageToken,
  retry: retryUnlessFinal,
};

export const alertsQuery = (filters: AlertFilters) =>
  infiniteQueryOptions({
    ...paged,
    queryKey: ['v2', 'alerts', filters],
    queryFn: ({ pageParam }) => apiV2.listAlerts(filters, pageParam),
    // Every loaded page is read again, so whoever scrolled far gets news when the page is opened again.
    refetchInterval: (query) => ((query.state.data?.pages.length ?? 0) > 3 ? false : REFRESH_MS),
  });

export const alertQuery = (id: string) => queryOptions({ queryKey: ['v2', 'alert', id], queryFn: () => apiV2.getAlert(id), refetchInterval: REFRESH_MS, retry: retryUnlessFinal });

const EVIDENCE_PENDING_MS = 5_000;
const MESSAGE_MS = 2_000;

type About = Pick<Schemas['AlertDetail'], 'id' | 'generation' | 'cluster' | 'workload'>;

/** An alert can turn out to be about another workload while it fires. */
export const aboutKey = ({ cluster, workload: w }: Pick<About, 'cluster' | 'workload'>): string =>
  JSON.stringify(w ? [w.cluster, w.namespace, w.group, w.kind, w.name] : [cluster]);

/** When the alert fires again or is about another workload, there is new evidence. */
export const alertEvidenceQuery = (alert: About) =>
  queryOptions({
    queryKey: ['v2', 'alert-evidence', alert.id, alert.generation, aboutKey(alert)],
    queryFn: () => apiV2.getAlertEvidence(alert.id),
    // What comes late is added in the hour after the start.
    refetchInterval: (query) => (query.state.data?.complete ? SERVER_MS : EVIDENCE_PENDING_MS),
    retry: retryUnlessFinal,
  });

/** Read once on request, because each reading is recorded, and forgotten when the page is left. */
export const alertLogsQuery = (alert: About) =>
  queryOptions({
    queryKey: ['v2', 'alert-logs', alert.id, alert.generation, aboutKey(alert)],
    queryFn: async ({ client, signal }) => {
      const logs = await apiV2.getAlertLogs(alert.id);
      // The answer doesn't name its workload, and the alert can have moved since the page read it.
      const now = await apiV2.getAlert(alert.id);
      // Signing out clears the cache, and nothing may come back into it.
      signal.throwIfAborted();
      client.setQueryData(alertQuery(alert.id).queryKey, now);
      if (now.generation !== alert.generation || aboutKey(now) !== aboutKey(alert)) throw new ProblemError('The alert is about something else by now', 409);
      return logs;
    },
    enabled: false,
    staleTime: Infinity,
    gcTime: 0,
    retry: false,
    refetchOnReconnect: false,
  });

export const incidentsQuery = (filters: IncidentFilters) =>
  infiniteQueryOptions({ ...paged, queryKey: ['v2', 'incidents', filters], queryFn: ({ pageParam }) => apiV2.listIncidents(filters, pageParam), refetchInterval: SERVER_MS });

/** What became of messages that were just written, until none of them waits any more. */
export const testMessagesQuery = (sent: Schemas['Message'][]) =>
  queryOptions({
    queryKey: ['v2', 'messages', sent.map((m) => m.id)],
    queryFn: async () => {
      const { items } = await apiV2.listMessages();
      return sent.map((m) => items.find((i) => i.id === m.id) ?? m);
    },
    enabled: (query) => (query.state.data ?? sent).some((m) => m.state === 'pending'),
    refetchInterval: MESSAGE_MS,
    retry: false,
  });

export const alertRoutesQuery = () => queryOptions({ queryKey: ['v2', 'alert-routes'], queryFn: apiV2.listAlertRoutes, refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const alertRouteQuery = (name: string) => queryOptions({ queryKey: ['v2', 'alert-route', name], queryFn: () => apiV2.getAlertRoute(name), retry: retryUnlessFinal });

export const integrationsQuery = () => queryOptions({ queryKey: ['v2', 'integrations'], queryFn: apiV2.listIntegrations, refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const integrationQuery = (id: string) => queryOptions({ queryKey: ['v2', 'integration', id], queryFn: () => apiV2.getIntegration(id), refetchInterval: SERVER_MS, retry: retryUnlessFinal });

export const clusterChangesQuery = (filters: RecordedFilters & { types?: Schemas['ClusterChangeType'][] }) =>
  infiniteQueryOptions({ ...paged, queryKey: ['v2', 'cluster-changes', filters], queryFn: ({ pageParam }) => apiV2.listClusterChanges(filters, pageParam) });

export const promotionsQuery = (filters: RecordedFilters) =>
  infiniteQueryOptions({ ...paged, queryKey: ['v2', 'promotions', filters], queryFn: ({ pageParam }) => apiV2.listPromotions(filters, pageParam) });

export const promotionStagesQuery = (workload?: WorkloadRef, clusters: string[] = []) =>
  infiniteQueryOptions({ ...paged, queryKey: ['v2', 'promotion-stages', workload, clusters], queryFn: ({ pageParam }) => apiV2.listPromotionStages(workload, clusters, pageParam), refetchInterval: SERVER_MS });
