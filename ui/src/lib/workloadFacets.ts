import { AUTOSCALER_FILTERS, WORKLOAD_DIRECTIONS, type AutoscalerFilter, type WorkloadDirection, type WorkloadSavingsRow } from './api';
import { isFiniteNumber } from './format';
import type { WorkloadFilters } from './workloadQuery';

export type FacetKey = 'cluster' | 'namespace' | 'kind' | 'direction' | 'autoscaler' | 'conflicts' | 'included' | 'convertible' | 'search';

/**
 * Whether a row passes the filters, as the server decides it: values within a
 * filter are ORed, filters are ANDed. `ignore` leaves one filter out, which is
 * how a facet counts its own values.
 */
export function matchesWorkloadFilters(row: WorkloadSavingsRow, f: WorkloadFilters, ignore?: FacetKey): boolean {
  if (ignore !== 'cluster' && f.clusters.length > 0 && !f.clusters.includes(row.cluster)) return false;
  if (ignore !== 'namespace' && f.namespaces.length > 0 && !f.namespaces.includes(row.workloadNamespace)) return false;
  if (ignore !== 'kind' && f.kinds.length > 0) {
    const kind = row.workloadKind.toLowerCase();
    if (!f.kinds.some((k) => k.toLowerCase() === kind)) return false;
  }
  if (ignore !== 'direction' && f.directions.length > 0 && (row.direction === null || !f.directions.includes(row.direction))) return false;
  if (ignore !== 'conflicts' && f.conflicts !== undefined && row.autoscalerConflicts > 0 !== f.conflicts) return false;
  if (ignore !== 'included' && f.included !== undefined && row.included !== f.included) return false;
  if (ignore !== 'convertible' && f.convertible !== undefined && (row.convertible === true) !== f.convertible) return false;
  if (ignore !== 'autoscaler' && f.autoscalers.length > 0) {
    const none = row.autoscalerKinds.length === 0 && f.autoscalers.includes('none');
    if (!none && !row.autoscalerKinds.some((k) => (f.autoscalers as string[]).includes(k))) return false;
  }
  if (ignore !== 'search') {
    const q = f.search.trim().toLowerCase();
    if (q && !row.tailoring.toLowerCase().includes(q) && !row.workloadName.toLowerCase().includes(q)) return false;
  }
  return true;
}

export interface FacetValue<T extends string = string> {
  value: T;
  count: number;
}

export interface WorkloadFacets {
  clusters: FacetValue[];
  namespaces: FacetValue[];
  kinds: FacetValue[];
  directions: FacetValue<WorkloadDirection>[];
  autoscalers: FacetValue<AutoscalerFilter>[];
  conflicts: { yes: number; no: number };
  included: { yes: number; no: number };
  convertible: { yes: number; no: number };
}

function tally(rows: WorkloadSavingsRow[], f: WorkloadFilters, facet: FacetKey, keys: (r: WorkloadSavingsRow) => string[]) {
  const counts = new Map<string, number>();
  for (const row of rows) {
    if (!matchesWorkloadFilters(row, f, facet)) continue;
    for (const key of keys(row)) counts.set(key, (counts.get(key) ?? 0) + 1);
  }
  return counts;
}

/** Most rows first, then by name; selected values are kept even when nothing matches. */
function sortedValues(counts: Map<string, number>, selected: string[]): FacetValue[] {
  for (const s of selected) if (!counts.has(s)) counts.set(s, 0);
  return [...counts.entries()]
    .map(([value, count]) => ({ value, count }))
    .sort((a, b) => b.count - a.count || a.value.localeCompare(b.value));
}

/** For every facet value, the rows that would match if it were the facet's only selection. */
export function workloadFacets(rows: WorkloadSavingsRow[], f: WorkloadFilters): WorkloadFacets {
  const kindCounts = new Map<string, number>();
  const kindNames = new Map<string, string>();
  for (const row of rows) {
    if (!row.workloadKind || !matchesWorkloadFilters(row, f, 'kind')) continue;
    const key = row.workloadKind.toLowerCase();
    if (!kindNames.has(key)) kindNames.set(key, row.workloadKind);
    kindCounts.set(key, (kindCounts.get(key) ?? 0) + 1);
  }
  const kinds = new Map<string, number>();
  for (const [key, n] of kindCounts) kinds.set(kindNames.get(key) ?? key, n);
  for (const k of f.kinds) if (![...kinds.keys()].some((name) => name.toLowerCase() === k.toLowerCase())) kinds.set(k, 0);

  const directions = tally(rows, f, 'direction', (r) => (r.direction ? [r.direction] : []));
  const autoscalers = tally(rows, f, 'autoscaler', (r) => (r.autoscalerKinds.length === 0 ? ['none'] : r.autoscalerKinds));
  const conflicts = tally(rows, f, 'conflicts', (r) => [r.autoscalerConflicts > 0 ? 'yes' : 'no']);
  const included = tally(rows, f, 'included', (r) => [r.included ? 'yes' : 'no']);
  const convertible = tally(rows, f, 'convertible', (r) => [r.convertible ? 'yes' : 'no']);

  return {
    clusters: sortedValues(tally(rows, f, 'cluster', (r) => [r.cluster]), f.clusters),
    namespaces: sortedValues(
      tally(rows, f, 'namespace', (r) => (r.workloadNamespace ? [r.workloadNamespace] : [])),
      f.namespaces,
    ),
    kinds: sortedValues(kinds, []),
    directions: WORKLOAD_DIRECTIONS.map((value) => ({ value, count: directions.get(value) ?? 0 })),
    autoscalers: AUTOSCALER_FILTERS.map((value) => ({ value, count: autoscalers.get(value) ?? 0 })),
    conflicts: { yes: conflicts.get('yes') ?? 0, no: conflicts.get('no') ?? 0 },
    included: { yes: included.get('yes') ?? 0, no: included.get('no') ?? 0 },
    convertible: { yes: convertible.get('yes') ?? 0, no: convertible.get('no') ?? 0 },
  };
}

export type SavingsResource = 'cpu' | 'memory';

export interface SavingsGroupView {
  key: string;
  label: string;
  /** Set for cluster / namespace groups so a click can drill down. */
  cluster?: string;
  namespace?: string;
  /** Set for workload groups. */
  row?: WorkloadSavingsRow;
  requested: number;
  recommended: number;
  /** requested - recommended: positive frees requests. */
  net: number;
  conflicts: number;
  workloads: number;
}

function amounts(row: WorkloadSavingsRow, resource: SavingsResource) {
  if (resource === 'cpu') {
    const c = row.cpu;
    return c ? { requested: c.totalRequestedCores, recommended: c.totalRecommendedCores, net: c.netCores } : undefined;
  }
  const m = row.memory;
  return m ? { requested: m.totalRequestedGiB, recommended: m.totalRecommendedGiB, net: m.netGiB } : undefined;
}

const num = (v: number | null | undefined) => (isFiniteNumber(v) ? v : 0);

export type GroupLevel = 'namespace' | 'workload';

/** Workloads when the view is down to one namespace of one cluster, cluster / namespace otherwise. */
export function groupLevel(rows: WorkloadSavingsRow[]): GroupLevel {
  const places = new Set(rows.map((r) => `${r.cluster}\u0000${r.workloadNamespace}`));
  return places.size === 1 && rows.length > 0 ? 'workload' : 'namespace';
}

/**
 * Where the requests change in the filtered rows, largest absolute net first.
 * Excluded rows and rows without a change are left out.
 */
export function savingsGroups(rows: WorkloadSavingsRow[], f: WorkloadFilters, resource: SavingsResource): { level: GroupLevel; groups: SavingsGroupView[] } {
  const matching = rows.filter((r) => r.included && matchesWorkloadFilters(r, f));
  const level = groupLevel(matching);
  const singleCluster = new Set(matching.map((r) => r.cluster)).size <= 1;
  const groups = new Map<string, SavingsGroupView>();
  for (const row of matching) {
    const a = amounts(row, resource);
    if (!a) continue;
    const key = level === 'workload' ? `${row.cluster}/${row.namespace}/${row.tailoring}` : `${row.cluster}\u0000${row.workloadNamespace}`;
    let g = groups.get(key);
    if (!g) {
      g =
        level === 'workload'
          ? { key, label: row.workloadName || row.tailoring || '(unnamed)', row, requested: 0, recommended: 0, net: 0, conflicts: 0, workloads: 0 }
          : {
              key,
              label: singleCluster ? row.workloadNamespace || '(no namespace)' : `${row.cluster || '(default)'} / ${row.workloadNamespace || '(no namespace)'}`,
              cluster: row.cluster,
              namespace: row.workloadNamespace,
              requested: 0,
              recommended: 0,
              net: 0,
              conflicts: 0,
              workloads: 0,
            };
      groups.set(key, g);
    }
    g.requested += num(a.requested);
    g.recommended += num(a.recommended);
    g.net += num(a.net);
    g.conflicts += row.autoscalerConflicts > 0 ? 1 : 0;
    g.workloads += 1;
  }
  if (level === 'workload') distinguish([...groups.values()]);
  return {
    level,
    groups: [...groups.values()].filter((g) => g.net !== 0 && Number.isFinite(g.net)).sort((a, b) => Math.abs(b.net) - Math.abs(a.net) || a.label.localeCompare(b.label)),
  };
}

/** Workloads of different kinds can have the same name, and two Tailorings can be for the same workload. */
function distinguish(groups: SavingsGroupView[]) {
  for (const more of [(g: SavingsGroupView) => g.row?.workloadKind, (g: SavingsGroupView) => g.row?.tailoring]) {
    const counts = new Map<string, number>();
    for (const { label } of groups) counts.set(label, (counts.get(label) ?? 0) + 1);
    for (const g of groups) if (counts.get(g.label)! > 1 && more(g)) g.label = `${g.label} (${more(g)})`;
  }
}

export interface ClusterBreakdown {
  cluster: string;
  requestedCores: number;
  recommendedCores: number;
  netCores: number;
  requestedGiB: number;
  recommendedGiB: number;
  netGiB: number;
  /** Request change of CPU in percent, null when nothing is requested. */
  cpuChangePercent: number | null;
  workloads: number;
}

/** Per cluster totals of the included rows that pass every filter but the cluster one, largest first. */
export function clusterBreakdown(rows: WorkloadSavingsRow[], f: WorkloadFilters): ClusterBreakdown[] {
  const clusters = new Map<string, ClusterBreakdown>();
  for (const row of rows) {
    if (!row.included || !matchesWorkloadFilters(row, f, 'cluster')) continue;
    let c = clusters.get(row.cluster);
    if (!c) {
      c = { cluster: row.cluster, requestedCores: 0, recommendedCores: 0, netCores: 0, requestedGiB: 0, recommendedGiB: 0, netGiB: 0, cpuChangePercent: null, workloads: 0 };
      clusters.set(row.cluster, c);
    }
    c.requestedCores += num(row.cpu?.totalRequestedCores);
    c.recommendedCores += num(row.cpu?.totalRecommendedCores);
    c.netCores += num(row.cpu?.netCores);
    c.requestedGiB += num(row.memory?.totalRequestedGiB);
    c.recommendedGiB += num(row.memory?.totalRecommendedGiB);
    c.netGiB += num(row.memory?.netGiB);
    c.workloads += 1;
  }
  for (const c of clusters.values()) {
    c.cpuChangePercent = c.requestedCores > 0 && Number.isFinite(c.netCores) ? (-c.netCores / c.requestedCores) * 100 : null;
  }
  return [...clusters.values()].sort((a, b) => b.requestedCores - a.requestedCores || a.cluster.localeCompare(b.cluster));
}

/** Workloads needing a look in the filtered view: requests that grow, and autoscaler conflicts. */
export function attentionCounts(rows: WorkloadSavingsRow[], f: WorkloadFilters): { under: number; conflicts: number } {
  let under = 0;
  let conflicts = 0;
  for (const row of rows) {
    if (!matchesWorkloadFilters(row, f)) continue;
    if (row.direction === 'under') under += 1;
    if (row.autoscalerConflicts > 0) conflicts += 1;
  }
  return { under, conflicts };
}

/**
 * Names without the words that all of them start with, for places too narrow for the full name. Cut at the
 * end, `example-cluster-1` and `example-cluster-2` would look the same.
 */
export function shortNames(names: string[]): Map<string, string> {
  const all = [...new Set(names)];
  const short = new Map(all.map((name) => [name, name]));
  if (all.length < 2) return short;
  const [first, ...rest] = all;
  let shared = 0;
  for (let i = 0; i < first.length && rest.every((name) => name[i] === first[i]); i++) if ('-._/'.includes(first[i])) shared = i + 1;
  // One of them can be all of what the others start with.
  if (shared > 0 && all.every((name) => name.length > shared)) for (const name of all) short.set(name, `…${name.slice(shared)}`);
  return short;
}
