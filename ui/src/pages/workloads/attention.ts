import type { AttentionItem, AttentionSource } from '@/areas/types';
import { changeRequestLabel } from '@/lib/fleet';
import { formatCount } from '@/lib/format';
import { workloadPath } from '@/lib/paths';
import { inClusters } from '@/lib/server';
import { workloadState, type WorkloadStateId } from '@/lib/workloadState';
import { pullRequestWarning } from '@/lib/v2/adapters';
import { apiV2 } from '@/lib/v2/api';
import type { Schemas } from '@/lib/v2/client';
import { listed } from '@/lib/words';

/** More workloads than this with the same problem are one line, or they would hide the rest. */
const SINGLE = 2;

const KINDS: Array<{ id: WorkloadStateId; tone: AttentionItem['tone']; one: (name: string) => string; many: (count: string) => string }> = [
  { id: 'memory', tone: 'bad', one: (name) => `${name} runs out of memory`, many: (count) => `${count} workloads run out of memory` },
  { id: 'failing', tone: 'warn', one: (name) => `${name} can't be analyzed`, many: (count) => `${count} workloads can't be analyzed` },
  { id: 'notReady', tone: 'warn', one: (name) => `${name} isn't ready`, many: (count) => `${count} workloads aren't ready` },
];

/** The same workload in several clusters is one thing to look at. */
function sameWorkload(workloads: Schemas['Workload'][]): Schemas['Workload'][][] {
  const found = new Map<string, Schemas['Workload'][]>();
  for (const w of workloads) {
    const key = [w.namespace, w.group, w.kind, w.name, w.component].join('\0');
    const known = found.get(key);
    if (known) known.push(w);
    else found.set(key, [w]);
  }
  return [...found.values()];
}

export function workloadItems(workloads: Schemas['Workload'][]): AttentionItem[] {
  const states = workloads.map((w) => ({ w, state: workloadState(w) }));
  return KINDS.flatMap(({ id, tone, one, many }): AttentionItem[] => {
    const found = sameWorkload(states.filter(({ state }) => state.id === id).map(({ w }) => w));
    if (found.length > SINGLE) {
      return [{ id, tone, title: many(formatCount(found.length)), text: `${listed(found.map(([w]) => w.name))}.`, action: { label: 'See them', to: `/workloads?state=${id}` } }];
    }
    return found.map((places) => {
      const [w] = places;
      const single = places.length === 1;
      return {
        id: `${id}/${w.namespace}/${w.kind}/${w.name}/${w.component ?? ''}`,
        tone,
        title: one(w.name),
        text: `${listed(places.map((p) => p.cluster))}, ${w.namespace}. ${single ? (workloadState(w).why ?? '') : `In ${formatCount(places.length)} clusters.`}`.trim(),
        action: single ? { label: 'Open the workload', to: workloadPath(w) } : { label: 'See them', to: `/workloads?${new URLSearchParams({ state: id, search: w.name })}` },
      };
    });
  });
}

/** Both sources ask at the same time, and with thousands of workloads the answer has many pages. */
const running = new Map<string, Promise<Schemas['Workload'][]>>();

function load(selected: string[]): Promise<Schemas['Workload'][]> {
  const key = JSON.stringify(selected);
  let found = running.get(key);
  if (!found) {
    found = apiV2
      .listWorkloads(selected.length > 0 ? { clusters: selected } : {})
      .then(({ items }) => items.filter((w) => inClusters(selected, w.cluster)))
      .finally(() => running.delete(key));
    running.set(key, found);
  }
  return found;
}

export const workloadAttention: AttentionSource = {
  id: 'workloads',
  what: 'the workloads',
  load: async (selected) => workloadItems(await load(selected)),
};

/** Open pull requests with values that may be too low: somebody could merge them. */
export function pullRequestItems(workloads: Schemas['Workload'][]): AttentionItem[] {
  const found = workloads.flatMap((w) => {
    const warning = pullRequestWarning(w);
    return warning ? [{ w, warning }] : [];
  });
  if (found.length > SINGLE) {
    const names = [...new Set(found.map(({ w }) => w.name))];
    return [{ id: 'pull-requests', tone: 'warn', title: `${formatCount(found.length)} open pull requests need a check before merging`, text: `Their values may be too low: ${listed(names)}.`, action: { label: 'See them', to: '/workloads?change=check' } }];
  }
  return found.map(({ w, warning }) => {
    const { provider = '', number } = w.pullRequest!;
    const path = workloadPath(w);
    return {
      id: `pull-request-${path}`,
      title: `${w.name}${w.component ? `/${w.component}` : ''} has an open pull request to check${number === undefined ? '' : `, ${changeRequestLabel({ provider, number })}`}`,
      text: `${w.cluster}, ${w.namespace}. ${warning}`,
      tone: 'warn',
      action: { label: 'Open the workload', to: path },
    };
  });
}

export const pullRequestAttention: AttentionSource = {
  id: 'pull-requests',
  what: 'the pull requests to check',
  load: async (selected) => pullRequestItems(await load(selected)),
};
