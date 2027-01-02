import type { MockFleet } from './fleet.ts';
import type { Schemas } from './types.ts';

/* Many clusters that each have something else, for everything that goes wrong only in a large installation. */

export const LONG_CLUSTER = 'example-cluster-with-an-extremely-long-name-in-a-region-far-far-away';
export const LONG_NAMESPACE = 'example-namespace-with-a-name-that-is-longer-than-any-dashboard-can-fit-easily';
/** Sixty-three characters, the longest name Kubernetes allows. */
export const LONG_WORKLOAD = 'example-workload-with-a-name-that-is-as-long-as-a-name-can-be-6';

/** The first is the own one. Two have no agent: one never reported, and one stopped long ago. */
export const TROUBLED = ['example-cluster-1', 'example-cluster-2', 'example-cluster-3', 'example-cluster-4', 'example-cluster-5', 'example-cluster-6', 'example-cluster-7', 'example-cluster-8', LONG_CLUSTER];
const NEVER = 'example-cluster-5';
const STOPPED = 'example-cluster-6';
const SILENT = [NEVER, STOPPED];
/** It grows in memory while its CPU goes down. */
const NEEDS_MEMORY = 'example-cluster-3';
const WITH_DELETED = 'example-cluster-4';
const WITHOUT_PROFILES = 'example-cluster-7';
const WITH_LARGE_QUERIES = 'example-cluster-8';

/** What a metrics backend sends when a query is over its limit. The server cuts most of it, older ones don't. */
export const TOO_LARGE = `metrics query failed: client_error: client error: 422: {"status":"error","errorType":"execution","error":"query exceeded the memory limit of 1073741824 bytes: ${'max by (container) (quantile_over_time(0.95, container_memory_working_set_bytes{namespace=\\"example-namespace\\"}[168h:1m])), '.repeat(12)}"}`;
/** The same from a backend that says nothing. */
export const REFUSED = 'metrics query failed: client_error: client error: 422';

/** The clusters that have the FitProfiles. */
export const hasProfiles = (cluster: string) => cluster !== WITHOUT_PROFILES;

const DELETED = ['ledger', 'checkout-api', 'cart'];
const SCALED_TO_ZERO = 'notifications';

function troubledWorkload(w: Schemas['Workload'], ago: (hours: number) => string): Schemas['Workload'] {
  if (w.cluster === WITHOUT_PROFILES) return { ...w, ...(w.tailoring && { fitProfileFound: false }) };
  if (w.cluster === LONG_CLUSTER && w.name === 'catalog')
    return {
      ...w,
      namespace: LONG_NAMESPACE,
      name: LONG_WORKLOAD,
      ...(w.tailoring && { tailoring: { ...w.tailoring, name: LONG_WORKLOAD } }),
    };
  if (w.cluster === WITH_DELETED && DELETED.includes(w.name)) {
    const notFound = { status: 'False', reason: 'TargetNotFound', message: `${w.kind} ${w.namespace}/${w.name} not found` };
    return { ...w, targetFound: false, ready: notFound, lastAnalysis: ago(21 * 24), consecutiveFailures: 12, savings: { included: false, excludedReason: 'targetNotFound' } };
  }
  if (w.cluster === WITH_DELETED && w.name === SCALED_TO_ZERO) {
    const noPods = { status: 'False', reason: 'TargetHasNoPods', message: `the workload has no pods: ${w.kind} ${w.namespace}/${w.name} has no Pending or Running pods` };
    return { ...w, targetFound: false, ready: noPods, consecutiveFailures: 2, savings: { included: false, excludedReason: 'targetNotFound' } };
  }
  if (w.cluster === WITH_LARGE_QUERIES && ['pricing-worker', 'auth'].includes(w.name)) {
    const failed = { status: 'False', reason: 'MetricsQueryFailed', message: w.name === 'auth' ? REFUSED : TOO_LARGE };
    return { ...w, analyzed: failed, ready: failed, consecutiveFailures: 4 };
  }
  if (w.cluster === NEEDS_MEMORY && w.savings.memory && w.savings.cpu) {
    const { memory, cpu } = w.savings;
    const more = memory.totalRequestedGiB! * 0.25;
    return {
      ...w,
      savings: {
        ...w.savings,
        cpu,
        memory: { ...memory, recommendedPerPodGiB: memory.currentPerPodGiB! * 1.25, totalRecommendedGiB: memory.totalRequestedGiB! + more, reclaimableGiB: 0, increaseGiB: more, netGiB: -more, netPercent: -25 },
      },
    };
  }
  return w;
}

export function troubled(fleet: MockFleet, ago: (hours: number) => string): MockFleet {
  const workloads = fleet.workloads.filter((w) => !SILENT.includes(w.cluster)).map((w) => troubledWorkload(w, ago));
  const clusters = fleet.clusters.map((c): Schemas['Cluster'] => {
    const { agent, lastAnalysis, ...rest } = c;
    if (c.name === NEVER) return { ...rest, workloads: 0, openPullRequests: 0 };
    if (c.name === STOPPED) return { ...rest, workloads: 0, openPullRequests: 0, lastAnalysis: ago(40 * 24) };
    if (c.name === WITH_LARGE_QUERIES) return { ...rest, lastAnalysis, agent: { ...agent!, metrics: { ...agent!.metrics!, error: TOO_LARGE } } };
    return c;
  });
  return { ...fleet, workloads, clusters };
}
