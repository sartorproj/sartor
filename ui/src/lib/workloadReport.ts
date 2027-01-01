import { normalizeAmounts, type SavingsAmounts, type SavingsPricing, type WorkloadSavingsRow, type WorkloadScan } from './api';
import { percentOf } from './analytics';
import { isFiniteNumber } from './format';
import { matchesWorkloadFilters } from './workloadFacets';
import { hasActiveFilters, type SortOrder, type WorkloadViewState } from './workloadQuery';

export interface WorkloadSavingsReport {
  /** The rows of the page. */
  workloads: WorkloadSavingsRow[];
  /** Matching rows on all pages. */
  total: number;
  /** How many of them can be paged through; fewer when there are too many to read. */
  available: number;
  /** How many of them count in the totals; undefined when not all could be read. */
  included?: number;
  totals: SavingsAmounts;
  pricing?: SavingsPricing;
}

const AMOUNTS = {
  cpu: ['reclaimableCores', 'increaseCores', 'netCores', 'totalRequestedCores'],
  memory: ['reclaimableGiB', 'increaseGiB', 'netGiB', 'totalRequestedGiB'],
  cost: ['reclaimablePerHour', 'increasePerHour', 'netPerHour', 'reclaimablePerMonth', 'increasePerMonth', 'netPerMonth'],
} as const;

export function sumSavings(rows: WorkloadSavingsRow[]): SavingsAmounts {
  const included = rows.filter((r) => r.included);
  const sum = (part: keyof typeof AMOUNTS) =>
    Object.fromEntries(
      AMOUNTS[part].map((field) => [
        field,
        included.reduce((total, row) => {
          const value = (row[part] as Record<string, unknown> | null | undefined)?.[field];
          return isFiniteNumber(value) ? total + value : total;
        }, 0),
      ]),
    );
  const [cpu, memory] = [sum('cpu'), sum('memory')];
  return normalizeAmounts({
    cpu: { ...cpu, netPercent: percentOf(cpu.netCores, cpu.totalRequestedCores) },
    memory: { ...memory, netPercent: percentOf(memory.netGiB, memory.totalRequestedGiB) },
    cost: included.some((r) => r.cost) ? sum('cost') : undefined,
  });
}

function sortValue(row: WorkloadSavingsRow, sort: string): string | number | undefined {
  const [part, field] = sort.split('.');
  const value = field ? (row[part as 'cpu' | 'memory'] as Record<string, unknown> | null)?.[field] : row[part as keyof WorkloadSavingsRow];
  return typeof value === 'string' || isFiniteNumber(value) ? value : undefined;
}

const byPlace = (a: WorkloadSavingsRow, b: WorkloadSavingsRow) =>
  a.cluster.localeCompare(b.cluster) || a.namespace.localeCompare(b.namespace) || a.tailoring.localeCompare(b.tailoring);

/** Rows without a value come last in both directions. */
export function sortRows(rows: WorkloadSavingsRow[], sort: string, order: SortOrder): WorkloadSavingsRow[] {
  const direction = order === 'asc' ? 1 : -1;
  return rows
    .map((row) => ({ row, value: sortValue(row, sort) }))
    .sort((a, b) => {
      if (a.value === undefined || b.value === undefined) return Number(a.value === undefined) - Number(b.value === undefined) || byPlace(a.row, b.row);
      const compared = typeof a.value === 'string' ? a.value.localeCompare(String(b.value)) : a.value - Number(b.value);
      return direction * compared || byPlace(a.row, b.row);
    })
    .map(({ row }) => row);
}

/** One page of the rows that match, with the totals of all that match. */
export function workloadReport(scan: WorkloadScan, state: WorkloadViewState): WorkloadSavingsReport {
  const matching = hasActiveFilters(state) ? scan.rows.filter((r) => matchesWorkloadFilters(r, state)) : scan.rows;
  return {
    workloads: sortRows(matching, state.sort, state.order).slice(state.offset, state.offset + state.limit),
    // The server counted what couldn't be read here.
    ...(scan.truncated
      ? { total: scan.total, totals: scan.totals }
      : { total: matching.length, included: matching.filter((r) => r.included).length, totals: sumSavings(matching) }),
    available: matching.length,
    pricing: scan.pricing,
  };
}
