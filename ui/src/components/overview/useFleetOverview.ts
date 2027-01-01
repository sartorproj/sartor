import { useCallback, useMemo } from 'react';
import { useSearchParams } from 'react-router';
import { useQuery } from '@tanstack/react-query';
import type { FleetQuery, FleetReport } from '@/lib/api';
import { fleetQueryFor, fleetRefetchInterval, keepLoadedSteps, parseFleetView, serializeFleetView, type FleetViewState } from '@/lib/fleet';
import { replaceParams } from '@/lib/params';
import { apiV2 } from '@/lib/v2/api';
import { retryUnlessFinal } from '@/lib/v2/client';

export function useFleetReport(query: FleetQuery, enabled = true) {
  return useQuery({
    queryKey: ['v2', 'fleet', query],
    queryFn: () => apiV2.getFleet(query),
    enabled,
    refetchInterval: (q) => fleetRefetchInterval(q.state.data, q.state.dataUpdateCount),
    structuralSharing: (previous, next) => keepLoadedSteps(previous as FleetReport | undefined, next as FleetReport),
    retry: retryUnlessFinal,
  });
}

/** State and queries of the savings over time; the view lives in the URL. */
export function useFleetOverview() {
  const [searchParams, setSearchParams] = useSearchParams();
  const paramsKey = searchParams.toString();
  const view = useMemo(() => parseFleetView(new URLSearchParams(paramsKey)), [paramsKey]);

  const primary = useFleetReport(fleetQueryFor(view));
  const noTailorings =
    view.scope === undefined && view.clusters.length + view.namespaces.length === 0 && primary.data?.supported === true && primary.data.workloads === 0;
  const fallback = useFleetReport(fleetQueryFor(view, 'all'), noTailorings);
  const fleet = noTailorings ? fallback : primary;

  const update = useCallback(
    (change: Pick<Partial<FleetViewState>, 'window' | 'scope'>) => setSearchParams((current) => replaceParams(current, ['window', 'scope'], serializeFleetView({ ...view, ...change, clusters: [], namespaces: [] })), { replace: true }),
    [view, setSearchParams],
  );

  return {
    view,
    scope: noTailorings ? ('all' as const) : (view.scope ?? 'managed'),
    workloads: primary.data?.workloads,
    noTailorings,
    fleet,
    update,
  };
}
