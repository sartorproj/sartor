import type { Schemas } from './v2/client';

const CONTROLLER = ['controllerRunning', 'controllerUnknown'];
const RECENT_MS = 60 * 60_000;

/**
 * How many workloads the server still has to add because of a policy, at least. A policy
 * also counts the workloads with a Tailoring, and policies overlap, so only the largest
 * one is certain. Zero when the difference may never go away: in a cluster with a
 * controller no workloads are added, and nowhere by a server that analyzes nothing.
 */
export function comingWorkloads(policies: Schemas['Policy'][], clusters: Schemas['Cluster'][], analyzed: number, now: number): number {
  const recent = clusters.some((c) => now - Date.parse(c.lastAnalysis ?? '') < RECENT_MS);
  if (!recent || clusters.some((c) => c.agent?.problems.some((p) => CONTROLLER.includes(p.code)))) return 0;
  return Math.max(0, ...policies.filter((p) => p.enabled).map((p) => (p.matching ?? 0) - analyzed));
}
