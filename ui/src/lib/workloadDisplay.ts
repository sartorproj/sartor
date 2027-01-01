import type { WorkloadDirection, WorkloadSavingsRow } from './api';
import { clusterLabel } from './analytics';
import { formatCount, isFiniteNumber } from './format';
import { isJobKind } from './runningTime';
import type { WorkloadFilters } from './workloadQuery';

export const DIRECTION_LABELS: Record<WorkloadDirection, string> = {
  over: 'Over-provisioned',
  under: 'Under-provisioned',
  unchanged: 'Unchanged',
  mixed: 'Mixed',
};

export const EXCLUDED_REASON_TEXT: Record<string, string> = {
  noAnalysis: 'No analysis yet',
  targetNotFound: 'Workload or its pods not found',
  noReplicas: 'No replica count',
  noCurrentRequest: 'No current request',
};

/** Why a row is left out of the totals; unknown reasons from newer servers are shown as sent. */
export function excludedReasonText({ excludedReason: reason, workloadKind }: Pick<WorkloadSavingsRow, 'excludedReason' | 'workloadKind'>): string {
  if (!reason) return 'Excluded';
  if (reason === 'noReplicas' && isJobKind(workloadKind)) return 'No running time';
  return Object.hasOwn(EXCLUDED_REASON_TEXT, reason) ? EXCLUDED_REASON_TEXT[reason] : reason;
}

export function conflictCountLabel(count: number): string {
  return `${count === 1 ? 'Autoscaler conflict' : `${formatCount(count)} autoscaler conflicts`}; open the workload for details`;
}

/** Row keys stay unique even when malformed rows repeat names. */
export function workloadRowKey(row: WorkloadSavingsRow, index: number): string {
  return `${row.namespace}/${row.tailoring}/${row.cluster}/${index}`;
}

/** The server's net is positive when requests go down; the UI shows the change. */
export function netChange(net: number | null | undefined): number | null {
  return isFiniteNumber(net) ? (net === 0 ? 0 : -net) : null;
}

/** "51–100 of 171". */
export function rangeText(offset: number, count: number, total: number): string {
  if (count === 0) return `0 of ${formatCount(total)}`;
  return `${formatCount(offset + 1)}–${formatCount(offset + count)} of ${formatCount(total)}`;
}

/** The breadcrumb label of a view: the cluster / namespace it is narrowed to, or "Savings". */
export function viewLabel(f: WorkloadFilters): string {
  const cluster = f.clusters.length === 1 ? clusterLabel(f.clusters[0]) : undefined;
  const namespace = f.namespaces.length === 1 ? f.namespaces[0] : undefined;
  if (cluster && namespace) return `${cluster} / ${namespace}`;
  return cluster ?? namespace ?? 'Savings';
}
