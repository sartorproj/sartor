import type { AttentionItem, AttentionSource } from '@/areas/types';
import { formatCount } from '@/lib/format';
import { apiV2 } from '@/lib/v2/api';
import type { Schemas } from '@/lib/v2/client';
import { sinceDay } from '@/lib/changePhase';
import { listed, sentence } from '@/lib/words';

const DAYS = '7';
const SINGLE = 2;

export function regressionItems(changes: Schemas['Change'][], more = false): AttentionItem[] {
  const found = changes.filter((c) => c.phase === 'regressed');
  if (found.length > SINGLE) {
    return [{
      id: 'many',
      tone: 'bad',
      title: `${more ? 'More than ' : ''}${formatCount(found.length)} workloads run worse after a change`,
      text: `${listed([...new Set(found.map((c) => c.workload.name))])}, in the last ${DAYS} days.`,
      action: { label: 'See the changes', to: `/changes?phase=regressed&days=${DAYS}` },
    }];
  }
  return found.map((c) => {
    const since = Date.parse(c.rolledOutAt ?? c.mergedAt ?? c.createdAt);
    const why = typeof c.verification?.message === 'string' ? c.verification.message : 'It had less trouble before.';
    return {
      id: c.id,
      tone: 'bad',
      title: `${c.workload.name} runs worse after a change`,
      text: `${c.workload.cluster}, ${c.workload.namespace}. ${sentence(why)}`,
      since: Number.isNaN(since) ? undefined : since,
      action: { label: 'See the change', to: `/changes/${encodeURIComponent(c.id)}` },
    };
  });
}

/** What a change of Sartor made worse. */
export const regressionAttention: AttentionSource = {
  id: 'regressions',
  what: 'the changes',
  load: async (clusters) => {
    const { items, nextPageToken } = await apiV2.listAllChanges({ clusters, phases: ['regressed'], since: sinceDay(DAYS) });
    return regressionItems(items, !!nextPageToken);
  },
};
