import { isFiniteNumber } from './format';
import { sumSavings } from './workloadReport';
import { normalizeAmounts, type SavingsAmounts, type WorkloadScan } from './api';
import { agentState, type Agent } from './agent';
import type { Schemas } from './v2/client';

/** An analysis can be late because others run first. */
const LATE_MS = 60 * 60_000;

export interface ClusterView {
  name: string;
  /** Whether Sartor runs in it. */
  own: boolean;
  workloads: number;
  openPRs: number;
  /** Workloads whose last analysis failed. */
  failing: number;
  totals?: SavingsAmounts;
  lastAnalysis?: Date;
  /** Since when no analysis happened although one was due. */
  lateSince?: Date;
  /** Unset for clusters without an agent. */
  agent?: Agent;
  /** Problems come first. */
  problem: boolean;
}

function byCluster<T extends { cluster: string }>(values: T[] = []): Map<string, T[]> {
  const groups = new Map<string, T[]>();
  for (const v of values) {
    const group = groups.get(v.cluster);
    if (group) group.push(v);
    else groups.set(v.cluster, [v]);
  }
  return groups;
}

function newest(values: Array<string | null | undefined>): number | undefined {
  const times = values.map((v) => Date.parse(v ?? '')).filter(isFiniteNumber);
  return times.length > 0 ? times.reduce((a, b) => Math.max(a, b)) : undefined;
}

const severity = (c: ClusterView) => Math.min(c.agent ? agentState(c.agent).rank : 3, c.lateSince ? 0 : 3);

/** The clusters with what their workloads say about them, problems first. */
export function clusterViews(
  clusters: Schemas['Cluster'][],
  scan: Pick<WorkloadScan, 'items' | 'rows'> | undefined,
  now: number,
  savings?: Schemas['Savings'],
): ClusterView[] {
  const items = byCluster(scan?.items);
  const rows = byCluster(scan?.rows);
  const savingsByCluster = new Map(savings?.byCluster.map((g) => [g.cluster, normalizeAmounts(g)]));
  return clusters
    .map((c): ClusterView => {
      const workloads = items.get(c.name) ?? [];
      const active = workloads.filter((w) => !w.paused);
      const failing = active.filter((w) => (w.consecutiveFailures ?? 0) > 0).length;
      // When even the last planned analysis is overdue, nothing gets analyzed anymore.
      const due = newest(active.map((w) => w.nextAnalysis));
      const late = due !== undefined && now - due > LATE_MS;
      return {
        name: c.name,
        own: c.own,
        workloads: c.workloads,
        openPRs: c.openPullRequests,
        failing,
        totals: savings ? savingsByCluster.get(c.name) : scan && sumSavings(rows.get(c.name) ?? []),
        lastAnalysis: c.lastAnalysis ? new Date(c.lastAnalysis) : undefined,
        lateSince: late ? new Date(due) : undefined,
        agent: c.agent,
        problem: late || failing > 0 || (!!c.agent && (agentState(c.agent).rank < 2 || c.agent.problems.length > 0 || !!c.agent.metrics?.error)),
      };
    })
    .sort((a, b) => severity(a) - severity(b) || Number(b.problem) - Number(a.problem) || a.name.localeCompare(b.name));
}
