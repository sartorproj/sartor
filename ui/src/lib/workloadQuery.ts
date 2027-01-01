import {
  AUTOSCALER_FILTERS,
  DEFAULT_WORKLOADS_LIMIT,
  MAX_WORKLOADS_LIMIT,
  WORKLOAD_DIRECTIONS,
  type AutoscalerFilter,
  type WorkloadDirection,
} from './api';

/** The workload explorer's filters, sort and page. They live in the page URL, so a view can be shared. */
export interface WorkloadFilters {
  clusters: string[];
  namespaces: string[];
  kinds: string[];
  directions: WorkloadDirection[];
  autoscalers: AutoscalerFilter[];
  conflicts?: boolean;
  included?: boolean;
  /** Whether a percentage target of an autoscaler can become a fixed value. */
  convertible?: boolean;
  search: string;
}

export type SortOrder = 'asc' | 'desc';

export interface WorkloadViewState extends WorkloadFilters {
  sort: string;
  order: SortOrder;
  limit: number;
  offset: number;
}

/** What the rows can be sorted by, as in the URL. */
export const WORKLOAD_SORT_KEYS = [
  'cluster',
  'namespace',
  'tailoring',
  'workloadKind',
  'workloadName',
  'workloadNamespace',
  'replicas',
  'cpu.currentPerPodCores',
  'cpu.recommendedPerPodCores',
  'cpu.totalRequestedCores',
  'cpu.totalRecommendedCores',
  'cpu.reclaimableCores',
  'cpu.increaseCores',
  'cpu.netCores',
  'cpu.netPercent',
  'memory.currentPerPodGiB',
  'memory.recommendedPerPodGiB',
  'memory.totalRequestedGiB',
  'memory.totalRecommendedGiB',
  'memory.reclaimableGiB',
  'memory.increaseGiB',
  'memory.netGiB',
  'memory.netPercent',
  'autoscalerConflicts',
  'cost.netPerMonth',
] as const;

/** The parameters of a view in the URL. Other parts of a page can have more. */
export const WORKLOAD_PARAMS = ['cluster', 'namespace', 'kind', 'direction', 'autoscalerKind', 'conflicts', 'included', 'convertible', 'search', 'sort', 'order', 'limit', 'offset'] as const;

const TEXT_SORT_KEYS = new Set(['cluster', 'namespace', 'tailoring', 'workloadKind', 'workloadName', 'workloadNamespace']);

/** Text columns start ascending, numbers descending (largest first). */
export function defaultOrderFor(sort: string): SortOrder {
  return TEXT_SORT_KEYS.has(sort) ? 'asc' : 'desc';
}

export const DEFAULT_SORT = 'cpu.netCores';
export const DEFAULT_ORDER: SortOrder = 'desc';
export const PAGE_SIZES = [25, 50, 100, 200, 500] as const;
export const MAX_SEARCH_LENGTH = 253;
const MAX_OFFSET = 2147483647;

export const EMPTY_FILTERS: WorkloadFilters = {
  clusters: [],
  namespaces: [],
  kinds: [],
  directions: [],
  autoscalers: [],
  search: '',
};

export const DEFAULT_VIEW_STATE: WorkloadViewState = {
  ...EMPTY_FILTERS,
  sort: DEFAULT_SORT,
  order: DEFAULT_ORDER,
  limit: DEFAULT_WORKLOADS_LIMIT,
  offset: 0,
};

const NAMESPACE_PATTERN = /^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/;
const KIND_PATTERN = /^[A-Za-z][A-Za-z0-9]{0,62}$/;
const INTEGER_PATTERN = /^\d+$/;

/** Whether a facet value can be a filter: the URL separates values with commas, and the server validates namespaces and kinds. */
export function isFilterableValue(key: 'cluster' | 'namespace' | 'kind', value: string): boolean {
  if (value !== value.trim() || value === '' || value.includes(',')) return false;
  if (key === 'namespace') return NAMESPACE_PATTERN.test(value);
  if (key === 'kind') return KIND_PATTERN.test(value);
  return true;
}

/** Every value of a list parameter, repeated or comma-separated, trimmed, empty ones dropped. */
function listValues(params: URLSearchParams, name: string): string[] {
  return params
    .getAll(name)
    .flatMap((v) => v.split(','))
    .map((v) => v.trim())
    .filter(Boolean);
}

function unique<T>(values: T[]): T[] {
  return [...new Set(values)];
}

function enumMatch<T extends string>(value: string, allowed: readonly T[]): T | undefined {
  return allowed.find((a) => a.toLowerCase() === value.toLowerCase());
}

function single(params: URLSearchParams, name: string): string | undefined {
  const values = params.getAll(name);
  return values.length === 0 ? undefined : values[values.length - 1];
}

export interface ParsedViewState {
  state: WorkloadViewState;
  /** Parameters whose values were dropped because the server would reject them. */
  invalid: string[];
}

/** Reads the view state from the URL, dropping values the server would reject. */
export function parseWorkloadViewState(params: URLSearchParams): ParsedViewState {
  const invalid = new Set<string>();
  const list = <T extends string>(name: string, check: (v: string) => T | undefined): T[] => {
    const out: T[] = [];
    for (const v of listValues(params, name)) {
      const ok = check(v);
      if (ok === undefined) invalid.add(name);
      else out.push(ok);
    }
    return unique(out);
  };
  const bool = (name: string): boolean | undefined => {
    const raw = single(params, name);
    if (raw === undefined || raw === '') return undefined;
    if (params.getAll(name).length > 1) invalid.add(name);
    const v = raw.trim().toLowerCase();
    if (v === 'true') return true;
    if (v === 'false') return false;
    invalid.add(name);
    return undefined;
  };
  const int = (name: string, lo: number, hi: number, fallback: number): number => {
    const raw = single(params, name);
    if (raw === undefined || raw === '') return fallback;
    if (params.getAll(name).length > 1) invalid.add(name);
    const v = raw.trim();
    const n = INTEGER_PATTERN.test(v) ? Number(v) : NaN;
    if (!Number.isSafeInteger(n) || n < lo || n > hi) {
      invalid.add(name);
      return fallback;
    }
    return n;
  };

  let search = single(params, 'search') ?? '';
  if (params.getAll('search').length > 1) invalid.add('search');
  if (search.length > MAX_SEARCH_LENGTH) {
    invalid.add('search');
    search = '';
  }

  let sort: string = DEFAULT_SORT;
  const rawSort = single(params, 'sort');
  if (rawSort !== undefined && rawSort !== '') {
    const match = enumMatch(rawSort.trim(), WORKLOAD_SORT_KEYS);
    if (match) sort = match;
    else invalid.add('sort');
  }
  let order: SortOrder = rawSort ? defaultOrderFor(sort) : DEFAULT_ORDER;
  const rawOrder = single(params, 'order');
  if (rawOrder !== undefined && rawOrder !== '') {
    const match = enumMatch(rawOrder.trim(), ['asc', 'desc'] as const);
    if (match) order = match;
    else invalid.add('order');
  }

  const state: WorkloadViewState = {
    clusters: list('cluster', (v) => v),
    namespaces: list('namespace', (v) => (NAMESPACE_PATTERN.test(v) ? v : undefined)),
    kinds: list('kind', (v) => (KIND_PATTERN.test(v) ? v : undefined)),
    directions: list('direction', (v) => enumMatch(v, WORKLOAD_DIRECTIONS)),
    autoscalers: list('autoscalerKind', (v) => enumMatch(v, AUTOSCALER_FILTERS)),
    conflicts: bool('conflicts'),
    included: bool('included'),
    convertible: bool('convertible'),
    search: search.trim(),
    sort,
    order,
    limit: int('limit', 1, MAX_WORKLOADS_LIMIT, DEFAULT_WORKLOADS_LIMIT),
    offset: int('offset', 0, MAX_OFFSET, 0),
  };
  return { state, invalid: [...invalid] };
}

function appendFilters(params: URLSearchParams, f: WorkloadFilters) {
  for (const v of f.clusters) params.append('cluster', v);
  for (const v of f.namespaces) params.append('namespace', v);
  for (const v of f.kinds) params.append('kind', v);
  for (const v of f.directions) params.append('direction', v);
  for (const v of f.autoscalers) params.append('autoscalerKind', v);
  if (f.conflicts !== undefined) params.set('conflicts', String(f.conflicts));
  if (f.included !== undefined) params.set('included', String(f.included));
  if (f.convertible !== undefined) params.set('convertible', String(f.convertible));
  const search = f.search.trim();
  if (search) params.set('search', search.slice(0, MAX_SEARCH_LENGTH));
}

/** The URL form of a view state; defaults are left out so links stay short. */
export function serializeWorkloadViewState(state: WorkloadViewState): URLSearchParams {
  const params = new URLSearchParams();
  appendFilters(params, state);
  const sortIsDefault = state.sort === DEFAULT_SORT && state.order === DEFAULT_ORDER;
  if (!sortIsDefault) {
    params.set('sort', state.sort);
    params.set('order', state.order);
  }
  if (state.limit !== DEFAULT_WORKLOADS_LIMIT) params.set('limit', String(state.limit));
  if (state.offset > 0) params.set('offset', String(state.offset));
  return params;
}

export function hasActiveFilters(f: WorkloadFilters): boolean {
  return (
    f.clusters.length + f.namespaces.length + f.kinds.length + f.directions.length + f.autoscalers.length > 0 ||
    f.conflicts !== undefined ||
    f.included !== undefined ||
    f.convertible !== undefined ||
    f.search.trim() !== ''
  );
}

export function activeFilterCount(f: WorkloadFilters): number {
  return (
    f.clusters.length +
    f.namespaces.length +
    f.kinds.length +
    f.directions.length +
    f.autoscalers.length +
    (f.conflicts !== undefined ? 1 : 0) +
    (f.included !== undefined ? 1 : 0) +
    (f.convertible !== undefined ? 1 : 0) +
    (f.search.trim() ? 1 : 0)
  );
}

/** Only the filters of a view, as a key for what depends on nothing else. */
export function filtersOf({ clusters, namespaces, kinds, directions, autoscalers, conflicts, included, convertible, search }: WorkloadFilters): WorkloadFilters {
  return { clusters, namespaces, kinds, directions, autoscalers, conflicts, included, convertible, search };
}

/** Applies a filter change and goes back to the first page. */
export function withFilters(state: WorkloadViewState, change: Partial<WorkloadFilters>): WorkloadViewState {
  return { ...state, ...change, offset: 0 };
}

export function toggleValue<T>(values: T[], value: T): T[] {
  return values.includes(value) ? values.filter((v) => v !== value) : [...values, value];
}

/** Clicking a column: the same column flips the order, another starts with its default order. */
export function withSort(state: WorkloadViewState, sort: string): WorkloadViewState {
  const order = state.sort === sort ? (state.order === 'asc' ? 'desc' : 'asc') : defaultOrderFor(sort);
  return { ...state, sort, order, offset: 0 };
}

/** Offset of the last page holding rows, 0 when there are none. */
export function lastPageOffset(total: number, limit: number): number {
  if (!(total > 0) || !(limit > 0)) return 0;
  return Math.floor((total - 1) / limit) * limit;
}
