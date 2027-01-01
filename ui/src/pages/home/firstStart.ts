import type { Schemas } from '@/lib/v2/client';

/** What a new installation has to get next. */
export type Missing = 'workloads' | 'data';

/**
 * Until a policy or a Tailoring follows workloads and one of them is analyzed. Undefined also when that isn't
 * known: an installation that works must never look new because a request failed.
 */
export function missingAtStart(counts: Schemas['SavingsCounts'] | undefined): Missing | undefined {
  if (!counts) return undefined;
  if (counts.total === 0) return 'workloads';
  return counts.total === counts.skippedNoAnalysis ? 'data' : undefined;
}

/** What the steps say about the connections, so that the list of problems doesn't repeat it. */
const IN_STEPS = new Set(['none', 'metrics', 'git']);

export function besidesSteps<T extends { id: string; source: { id: string } }>(items: T[]): T[] {
  return items.filter(({ id, source }) => source.id !== 'connections' || !IN_STEPS.has(id));
}
