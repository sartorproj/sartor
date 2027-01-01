import type { MetricsAggregation } from '@/lib/api';
import type { WorkloadRef } from '@/lib/paths';
import { apiV2 } from '@/lib/v2/api';
import { isProblem, retryUnlessFinal } from '@/lib/v2/client';
import type { Resource } from '@/lib/resourceUnits';

/** The analysis window; the summary warnings and the default chart share these queries. */
export const DEFAULT_USAGE_WINDOW = '168h';

export const USAGE_WINDOWS = [
  { value: '6h', label: '6 hours' },
  { value: '24h', label: '24 hours' },
  { value: '168h', label: '7 days' },
  { value: '336h', label: '14 days' },
] as const;

export function errorMessage(error: unknown): string {
  if (isProblem(error, 'agent_unavailable')) {
    return `${error.message || 'The agent of this cluster could not be reached'}. Try again if the server runs several replicas.`;
  }
  if (isProblem(error, 'metrics_unavailable')) {
    return `${error.message || 'The metrics backend could not be reached'}. Try again.`;
  }
  if (error instanceof Error && error.message) return error.message;
  return 'Request failed';
}

export function usageQueryOptions(
  target: WorkloadRef,
  container: string,
  resource: Resource,
  aggregation: MetricsAggregation,
  window: string = DEFAULT_USAGE_WINDOW,
) {
  return {
    queryKey: ['v2', 'usage', target, container, resource, aggregation, window],
    queryFn: () => apiV2.getMetrics(target, container, resource, window, aggregation),
    staleTime: 60_000,
    refetchInterval: 120_000,
    retry: retryUnlessFinal,
  } as const;
}
