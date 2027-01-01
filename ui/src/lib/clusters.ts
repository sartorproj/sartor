import { isFiniteNumber } from './format';
import { sumSavings } from './workloadReport';
import { normalizeAmounts, type SavingsAmounts, type WorkloadScan } from './api';
import { agentState, type Agent } from './agent';
import { workloadState } from './workloadState';
import type { Schemas } from './v2/client';

/** An analysis can be late because others run first. */
const LATE_MS = 60 * 60_000;
/** An analysis from before this says little about a cluster when no other is planned. */
const SILENT_MS = 7 * 24 * 60 * 60_000;

export interface ClusterView {
  name: string;
  /** Whether Sartor runs in it. */
  own: boolean;
  workloads: number;
  openPRs: number;
  /** Workloads that can't be analyzed, as the list of workloads counts them. */
  failing: number;
  /** Workloads that are no longer there. */
  gone: number;
  totals?: SavingsAmounts;
  lastAnalysis?: Date;
  /** Since when no analysis happened although one was due. */
  lateSince?: Date;
  /** Unset for clusters without an agent. */
  agent?: Agent;
  /** Nothing comes from it although nothing is known to be wrong: it never did, or stopped long ago. */
  silent?: 'never' | 'stopped';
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

/** The clusters with what their workloads say about them, problems first. withoutAgents means that the server can't say which of them have an agent. */
export function clusterViews(
  clusters: Schemas['Cluster'][],
  scan: Pick<WorkloadScan, 'items' | 'rows'> | undefined,
  now: number,
  savings?: Schemas['Savings'],
  withoutAgents = false,
): ClusterView[] {
  const items = byCluster(scan?.items);
  const rows = byCluster(scan?.rows);
  const savingsByCluster = new Map(savings?.byCluster.map((g) => [g.cluster, normalizeAmounts(g)]));
  return clusters
    .map((c): ClusterView => {
      const workloads = items.get(c.name) ?? [];
      const active = workloads.filter((w) => !w.paused);
      const states = workloads.map((w) => workloadState(w).id);
      const [failing, gone] = (['failing', 'gone'] as const).map((id) => states.filter((s) => s === id).length);
      // When even the last planned analysis is overdue, nothing gets analyzed anymore.
      const due = newest(active.map((w) => w.nextAnalysis));
      const late = due !== undefined && now - due > LATE_MS;
      const last = Date.parse(c.lastAnalysis ?? '');
      const expected = !withoutAgents && !c.own && !c.agent && !late && (workloads.length === 0 || active.length > 0);
      const silent = !expected ? undefined : !isFiniteNumber(last) ? 'never' : now - last > SILENT_MS && !(due !== undefined && due > now) ? 'stopped' : undefined;
      return {
        name: c.name,
        own: c.own,
        workloads: c.workloads,
        openPRs: c.openPullRequests,
        failing,
        gone,
        totals: savings ? savingsByCluster.get(c.name) : scan && sumSavings(rows.get(c.name) ?? []),
        lastAnalysis: c.lastAnalysis ? new Date(c.lastAnalysis) : undefined,
        lateSince: late ? new Date(due) : undefined,
        agent: c.agent,
        silent,
        problem: late || failing > 0 || gone > 0 || (!!c.agent && (agentState(c.agent).rank < 2 || c.agent.problems.length > 0 || !!c.agent.metrics?.error)),
      };
    })
    .sort((a, b) => severity(a) - severity(b) || Number(b.problem) - Number(a.problem) || Number(!!b.silent) - Number(!!a.silent) || a.name.localeCompare(b.name));
}
