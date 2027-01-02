import type { WorkloadDirection, WorkloadSavingsRow } from '@/lib/api';

export interface FitPoint {
  key: string;
  name: string;
  /** Requested divided by measured use per pod; higher means more headroom asked for. */
  headroomRatio: number;
  /** Net change in requested cores (negative frees). */
  netCores: number;
  direction: WorkloadDirection | null;
}

const MIN_USE = 0.001;

/** Points for the savings fit chart from workload rows (uses current per pod as stand-in for high use). */
export function fitPointsFromRows(rows: WorkloadSavingsRow[], limit = 400): FitPoint[] {
  const points: FitPoint[] = [];
  for (const row of rows) {
    if (!row.included || !row.cpu) continue;
    const use = row.cpu.currentPerPodCores;
    const requested = row.cpu.totalRequestedCores;
    const net = row.cpu.netCores;
    if (use == null || requested == null || net == null) continue;
    const headroomRatio = requested / Math.max(use, MIN_USE);
    points.push({
      key: `${row.cluster}/${row.namespace}/${row.tailoring}`,
      name: row.workloadName,
      headroomRatio,
      netCores: net,
      direction: row.direction,
    });
  }
  points.sort((a, b) => b.headroomRatio * Math.abs(b.netCores) - a.headroomRatio * Math.abs(a.netCores));
  return points.slice(0, limit);
}