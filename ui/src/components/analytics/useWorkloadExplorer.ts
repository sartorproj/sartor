import { useCallback, useEffect, useMemo, useState } from 'react';
import { useLocation, useNavigate, useSearchParams } from 'react-router';
import { keepPreviousData, useQuery } from '@tanstack/react-query';
import {
  attentionCounts,
  clusterBreakdown,
  savingsGroups,
  workloadFacets,
  type SavingsGroupView,
  type SavingsResource,
} from '@/lib/workloadFacets';
import {
  EMPTY_FILTERS,
  filtersOf,
  hasActiveFilters,
  lastPageOffset,
  parseWorkloadViewState,
  serializeWorkloadViewState,
  withFilters,
  withSort,
  WORKLOAD_PARAMS,
  type WorkloadFilters,
  type WorkloadViewState,
} from '@/lib/workloadQuery';
import { replaceParams } from '@/lib/params';
import { workloadReport } from '@/lib/workloadReport';
import { workloadsQuery } from '@/lib/v2/queries';
import type { SavingsMapView } from './SavingsMap';

interface NoticeState {
  workloadNotice?: string;
}

export function errorMessage(error: unknown): string {
  if (error instanceof Error && error.message) return error.message;
  return 'Request failed';
}

/** State, queries and derived views of the workload savings explorer; the view lives in the URL. */
export function useWorkloadExplorer() {
  const [searchParams, setSearchParams] = useSearchParams();
  const location = useLocation();
  const navigate = useNavigate();
  const paramsKey = searchParams.toString();
  const parsed = useMemo(() => parseWorkloadViewState(new URLSearchParams(paramsKey)), [paramsKey]);
  const state = parsed.state;
  const notice = (location.state as NoticeState | null)?.workloadNotice;

  const write = useCallback(
    (next: WorkloadViewState, options: { replace?: boolean; notice?: string } = {}) => {
      setSearchParams((current) => replaceParams(current, WORKLOAD_PARAMS, serializeWorkloadViewState(next)), { replace: options.replace, state: options.notice ? { workloadNotice: options.notice } : null });
    },
    [setSearchParams],
  );

  useEffect(() => {
    if (parsed.invalid.length === 0) return;
    const names = parsed.invalid.map((n) => `"${n}"`).join(', ');
    write(state, { replace: true, notice: `Ignored invalid ${parsed.invalid.length === 1 ? 'parameter' : 'parameters'} ${names} in the link.` });
  }, [parsed, state, write]);

  const dismissNotice = useCallback(() => {
    navigate({ search: location.search }, { replace: true, state: null });
  }, [navigate, location.search]);

  const scan = useQuery(workloadsQuery());
  const filters = filtersOf(state);
  // Rows that match can be among those the scan of all workloads left out.
  const narrowed = !!scan.data?.truncated && hasActiveFilters(filters);
  const narrowedScan = useQuery({ ...workloadsQuery(filters), enabled: narrowed || filters.convertible === true, placeholderData: keepPreviousData });
  const page = narrowed ? narrowedScan : scan;
  // Only the server knows these totals.
  const convertedTotals = filters.convertible && !narrowedScan.isPlaceholderData ? narrowedScan.data?.convertedTotals : undefined;
  const found = page.data;
  // The parsed state changes with the URL only.
  const report = useMemo(() => found && workloadReport(found, state), [found, state]);

  const updateFilters = useCallback((change: Partial<WorkloadFilters>) => write(withFilters(state, change)), [state, write]);
  const onSearch = useCallback((search: string) => write(withFilters(state, { search }), { replace: true }), [state, write]);
  /** The clusters stay: they are chosen for all pages. */
  const resetFilters = useCallback(() => write(withFilters(state, { ...EMPTY_FILTERS, clusters: state.clusters })), [state, write]);
  const setSort = useCallback((sort: string) => write(withSort(state, sort)), [state, write]);
  const setOffset = useCallback((offset: number) => write({ ...state, offset: Math.max(0, offset) }), [state, write]);
  const setLimit = useCallback((limit: number) => write({ ...state, limit, offset: Math.floor(state.offset / limit) * limit }), [state, write]);

  const drill = useCallback(
    (group: SavingsGroupView) => {
      const change: Partial<WorkloadFilters> = {};
      if (group.cluster !== undefined && group.cluster !== '') change.clusters = [group.cluster];
      if (group.namespace !== undefined && group.namespace !== '') change.namespaces = [group.namespace];
      if (Object.keys(change).length > 0) updateFilters(change);
    },
    [updateFilters],
  );

  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());
  const toggleExpanded = useCallback((key: string) => {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  }, []);

  const [resource, setResource] = useState<SavingsResource>('cpu');
  const [mapView, setMapView] = useState<SavingsMapView>('treemap');

  const rows = scan.data?.rows;
  const matching = found?.rows;
  const derived = useMemo(
    () =>
      rows &&
      matching && {
        facets: workloadFacets(rows, state),
        map: savingsGroups(matching, state, resource),
        clusters: clusterBreakdown(rows, state),
        attention: attentionCounts(matching, state),
      },
    [rows, matching, state, resource],
  );

  const pastEnd = !!report && report.workloads.length === 0 && report.available > 0 && state.offset > 0;

  return {
    state,
    notice,
    dismissNotice,
    page,
    report,
    convertedTotals,
    pastEnd,
    lastOffset: report ? lastPageOffset(report.available, state.limit) : 0,
    scan,
    scanError: scan.error && !scan.data ? errorMessage(scan.error) : undefined,
    derived,
    onSearch,
    updateFilters,
    resetFilters,
    setSort,
    setOffset,
    setLimit,
    drill,
    expanded,
    toggleExpanded,
    resource,
    setResource,
    mapView,
    setMapView,
  };
}

export type WorkloadExplorer = ReturnType<typeof useWorkloadExplorer>;
