import { listConfidence } from '@/lib/confidence';
import { gitOpsTools, gitOpsView } from '@/lib/gitops';
import { provisioningBadge } from '@/lib/provisioning';
import { AUTOSCALER_FILTERS, normalizeAutoscalerKinds, type TailoringSummary } from '@/lib/api';
import type { SortOrder, WorkloadFilters } from '@/lib/workloadQuery';
import { ATTENTION_STATES, STATE_LABELS, workloadState, type WorkloadState, type WorkloadStateId } from '@/lib/workloadState';
import { workloadPath } from '@/lib/paths';
import { pullRequestWarning, workloadSummary } from '@/lib/v2/adapters';
import type { Schemas } from '@/lib/v2/client';

/** A workload in one cluster. */
export interface Place {
  key: string;
  workload: Schemas['Workload'];
  summary: TailoringSummary;
  state: WorkloadState;
  path: string;
}

/** The same workload in all clusters where it matches the filters. */
export interface FollowedRow {
  key: string;
  places: Place[];
  /** The most serious state of its places, and how many have it. */
  state: WorkloadState;
  inState: number;
  cpu?: Amount;
  memory?: Amount;
  perMonth?: number;
}

export interface Amount {
  requested: number;
  recommended: number;
  /** Typical use across replicas, when metrics exist. */
  used?: number;
}

const ATTENTION = 'attention';

const STATE_IDS = Object.keys(STATE_LABELS) as WorkloadStateId[];
const severity = (id: WorkloadStateId) => STATE_IDS.indexOf(id);

const NONE = 'none';
/** An open pull request with values that may be too low. */
const CHECK = 'check';

interface FilterDefinition {
  name: string;
  label: string;
  all: string;
  /** The value of a workload in the address, or several; undefined when it has none. */
  value: (place: Place) => string | string[] | undefined;
  text?: (value: string) => string;
  /** The server can look for these in all workloads, also in those that it didn't list. */
  onServer?: readonly string[];
}

const provided = (value: string | undefined) => value?.trim() || undefined;

/** Each is a parameter in the address with one value. The first two are always visible. */
export const FILTERS: FilterDefinition[] = [
  { name: 'namespace', label: 'Namespace', all: 'All namespaces', value: ({ workload }) => workload.namespace },
  { name: 'state', label: 'State', all: 'All states', value: ({ state }) => state.id, text: (value) => (value === ATTENTION ? 'Needs attention' : (STATE_LABELS[value as WorkloadStateId] ?? value)) },
  { name: 'sizing', label: 'Requests', all: 'All', value: ({ summary }) => provided(summary.provisioning), text: (value) => provisioningBadge(value)?.label ?? value },
  { name: 'confidence', label: 'Confidence', all: 'All', value: ({ summary }) => listConfidence(summary)?.label },
  { name: 'profile', label: 'Fit profile', all: 'All', value: ({ summary }) => provided(summary.fitProfile) ?? (summary.strategy ? `${summary.strategy} strategy` : undefined) },
  { name: 'managedBy', label: 'Followed by', all: 'All', value: ({ summary }) => summary.managedBy, text: (value) => (value === 'Policy' ? 'A policy' : value === 'Tailoring' ? 'A Tailoring' : value) },
  { name: 'change', label: 'Last change', all: 'All', value: ({ workload, summary }) => [provided(summary.prState) ?? NONE, ...(pullRequestWarning(workload) ? [CHECK] : [])], text: (value) => (value === NONE ? 'No change yet' : value === CHECK ? 'Check before merging' : value[0].toUpperCase() + value.slice(1)) },
  { name: 'deployedBy', label: 'Deployed by', all: 'All', value: ({ summary }) => gitOpsTools(gitOpsView(summary.gitOps)) },
  { name: 'kind', label: 'Kind', all: 'All', value: ({ workload }) => workload.kind },
  {
    name: 'autoscalerKind',
    label: 'Autoscaler',
    all: 'All',
    value: ({ workload }) => (workload.autoscalers?.length ? normalizeAutoscalerKinds(workload.autoscalers) : NONE),
    text: (value) => (value === NONE ? 'None found' : value),
    onServer: AUTOSCALER_FILTERS,
  },
  { name: 'convertible', label: 'Scaling target', all: 'All', value: ({ summary }) => (summary.convertible ? 'true' : undefined), text: () => 'Can be converted', onServer: ['true'] },
];

const SORTS = ['name', 'state', 'cpu', 'memory', 'saving'] as const;
export type Sort = (typeof SORTS)[number];

export interface FollowedView {
  search: string;
  /** Of each filter that is set. */
  filters: Record<string, string>;
  sort: Sort;
  order: SortOrder;
}

/** Text and states start with the first, amounts with the largest. */
export const defaultOrder = (sort: Sort): SortOrder => (sort === 'name' || sort === 'state' ? 'asc' : 'desc');

export function parseFollowedView(params: URLSearchParams): FollowedView {
  const filters: Record<string, string> = {};
  for (const { name } of FILTERS) {
    const value = params.get(name)?.trim();
    if (value) filters[name] = value;
  }
  const sort = SORTS.find((s) => s === params.get('sort')) ?? 'name';
  const order = params.get('order');
  return { search: params.get('search')?.trim() ?? '', filters, sort, order: order === 'asc' || order === 'desc' ? order : defaultOrder(sort) };
}

export const identityOf = (w: Pick<Schemas['WorkloadIdentity'], 'cluster' | 'namespace' | 'kind' | 'name'> & { group?: string; component?: string }): string =>
  [w.cluster, w.namespace, w.group ?? '', w.kind, w.name, w.component ?? ''].join('\0');

export const placesOf = (workloads: Schemas['Workload'][]): Place[] =>
  workloads.map((workload) => ({ key: identityOf(workload), workload, summary: workloadSummary(workload), state: workloadState(workload), path: workloadPath(workload) }));

const valuesOf = (place: Place, filter: FilterDefinition): string[] => [filter.value(place) ?? []].flat();

/** The filters that are set and that the server applies to all workloads, with its own names. */
export function serverFilters({ filters }: Pick<FollowedView, 'filters'>): Pick<WorkloadFilters, 'namespaces' | 'autoscalers' | 'convertible'> {
  return {
    namespaces: filters.namespace ? [filters.namespace] : [],
    autoscalers: AUTOSCALER_FILTERS.filter((k) => k === filters.autoscalerKind),
    convertible: filters.convertible === 'true' ? true : undefined,
  };
}

/** The labels of the filters that are set and only cover what is listed. */
export const localFilters = ({ filters }: Pick<FollowedView, 'filters'>): string[] =>
  FILTERS.filter((f) => filters[f.name] !== undefined && f.name !== 'namespace' && !f.onServer?.includes(filters[f.name])).map((f) => f.label);

const matchesFilter = (place: Place, filter: FilterDefinition, wanted: string) =>
  filter.name === 'state' && wanted === ATTENTION ? ATTENTION_STATES.includes(place.state.id) : valuesOf(place, filter).includes(wanted);

export function matchingPlaces(places: Place[], { search, filters }: Pick<FollowedView, 'search' | 'filters'>): Place[] {
  const words = search.toLowerCase().split(/\s+/).filter(Boolean);
  const active = FILTERS.filter((f) => filters[f.name] !== undefined);
  return places.filter((place) => {
    if (!active.every((f) => matchesFilter(place, f, filters[f.name]))) return false;
    if (words.length === 0) return true;
    const { workload: w, summary } = place;
    const text = [w.name, w.component, w.namespace, w.kind, w.cluster, summary.name, summary.namespace, summary.prNumber && `#${summary.prNumber}`].filter(Boolean).join(' ').toLowerCase();
    return words.every((word) => text.includes(word));
  });
}

export interface FilterOption {
  value: string;
  label: string;
}

/** What each filter can be set to, with how many workloads have it. A value from the address stays, also when none has it. When the list is only a part, there are no counts. */
export function filterOptions(places: Place[], view: FollowedView, partial = false): Record<string, FilterOption[]> {
  return Object.fromEntries(
    FILTERS.map((filter) => {
      const text = filter.text ?? ((value: string) => value);
      const counts = new Map<string, number>();
      for (const place of places) {
        for (const value of valuesOf(place, filter)) counts.set(value, (counts.get(value) ?? 0) + 1);
      }
      const values = [...counts.keys()].sort((a, b) => (filter.name === 'state' ? severity(a as WorkloadStateId) - severity(b as WorkloadStateId) : text(a).localeCompare(text(b))));
      if (filter.name === 'state') {
        const count = places.filter((p) => ATTENTION_STATES.includes(p.state.id)).length;
        if (count > 0) {
          counts.set(ATTENTION, count);
          values.unshift(ATTENTION);
        }
      }
      if (partial) values.push(...(filter.onServer ?? []).filter((v) => !counts.has(v)));
      const set = view.filters[filter.name];
      if (set !== undefined && !values.includes(set)) values.push(set);
      return [filter.name, values.map((value) => ({ value, label: partial ? text(value) : `${text(value)} (${counts.get(value) ?? 0})` }))];
    }),
  );
}

function sum(places: Place[], part: 'cpu' | 'memory'): Amount | undefined {
  let found = false;
  const total = { requested: 0, recommended: 0, used: 0 };
  let hasUsed = false;
  for (const { workload } of places) {
    if (!workload.savings.included) continue;
    const { cpu, memory } = workload.savings;
    const [requested, recommended, perPod] =
      part === 'cpu'
        ? [cpu?.totalRequestedCores, cpu?.totalRecommendedCores, cpu?.currentPerPodCores]
        : [memory?.totalRequestedGiB, memory?.totalRecommendedGiB, memory?.currentPerPodGiB];
    if (requested == null || recommended == null) continue;
    found = true;
    total.requested += requested;
    total.recommended += recommended;
    const replicas = workload.replicas ?? 1;
    if (perPod != null && replicas > 0) {
      hasUsed = true;
      total.used += perPod * replicas;
    }
  }
  return found ? { ...total, used: hasUsed ? total.used : undefined } : undefined;
}

export function rowsOf(places: Place[]): FollowedRow[] {
  const groups = new Map<string, Place[]>();
  for (const place of places) {
    const key = place.key.slice(place.key.indexOf('\0') + 1);
    const known = groups.get(key);
    if (known) known.push(place);
    else groups.set(key, [place]);
  }
  return [...groups].map(([key, found]) => {
    const own = [...found].sort((a, b) => a.workload.cluster.localeCompare(b.workload.cluster));
    const state = own.reduce((worst, p) => (severity(p.state.id) < severity(worst.id) ? p.state : worst), own[0].state);
    const costs = own.flatMap(({ workload: { savings } }) => (savings.included && savings.cost ? [savings.cost.netPerMonth] : []));
    return {
      key,
      places: own,
      state,
      inState: own.filter((p) => p.state.id === state.id).length,
      cpu: sum(own, 'cpu'),
      memory: sum(own, 'memory'),
      perMonth: costs.length > 0 ? costs.reduce((a, b) => a + b, 0) : undefined,
    };
  });
}

const net = (amount: Amount | undefined) => amount && amount.requested - amount.recommended;

function sortValue(row: FollowedRow, sort: Sort): string | number | undefined {
  switch (sort) {
    case 'name':
      return row.places[0].workload.name;
    case 'state':
      return severity(row.state.id);
    case 'cpu':
      return net(row.cpu);
    case 'memory':
      return net(row.memory);
    case 'saving':
      return row.perMonth;
  }
}

/** Rows without a value stay last in both directions. */
export function sortFollowed(rows: FollowedRow[], sort: Sort, order: SortOrder): FollowedRow[] {
  const direction = order === 'asc' ? 1 : -1;
  const byName = (a: FollowedRow, b: FollowedRow) => a.places[0].workload.name.localeCompare(b.places[0].workload.name) || a.key.localeCompare(b.key);
  return rows
    .map((row) => ({ row, value: sortValue(row, sort) }))
    .sort((a, b) => {
      if (a.value === undefined || b.value === undefined) return Number(a.value === undefined) - Number(b.value === undefined) || byName(a.row, b.row);
      const compared = typeof a.value === 'string' ? a.value.localeCompare(String(b.value)) : a.value - Number(b.value);
      return direction * compared || byName(a.row, b.row);
    })
    .map(({ row }) => row);
}
