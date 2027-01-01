import { useQueries } from '@tanstack/react-query';
import { AREAS } from '@/areas';
import type { Area, AttentionItem, AttentionSource } from '@/areas/types';
import { useSelectedClusters, useServer } from '@/lib/server';
import { retryUnlessFinal } from '@/lib/v2/client';
import { GIT } from '../settings/attention';

const REFRESH_MS = 60_000;
/** A source that takes long, for example with thousands of workloads, is asked less often. */
const REST = 60;

const ORDER: Record<AttentionItem['tone'], number> = { bad: 0, warn: 1 };

const isFirst = ({ id, tone }: AttentionItem) => id === GIT && tone === 'bad';

/** Git that doesn't work, then the serious ones, and among those of a tone what has no beginning and then the newest. */
export function sortAttention<T extends AttentionItem>(items: T[]): T[] {
  return [...items].sort((a, b) => Number(isFirst(b)) - Number(isFirst(a)) || ORDER[a.tone] - ORDER[b.tone] || (b.since ?? Infinity) - (a.since ?? Infinity) || 0);
}

export interface Attention {
  items: Array<AttentionItem & { source: AttentionSource }>;
  /** What was asked, in words, and what of it gave no answer. */
  checked: string[];
  failed: string[];
  loading: boolean;
  retry: () => void;
}

export function useAttention(areas: Area[] = AREAS): Attention {
  const server = useServer();
  const [selected] = useSelectedClusters();
  const sources = areas.flatMap((area) => area.attention ?? []).filter((source) => source.shown?.(server) ?? true);
  const answers = useQueries({
    queries: sources.map((source) => ({
      queryKey: ['attention', source.id, selected],
      queryFn: async () => {
        const start = performance.now();
        const items = await source.load(selected);
        return { items, took: performance.now() - start };
      },
      refetchInterval: (query: { state: { data?: { took: number } } }) => Math.max(REFRESH_MS, (query.state.data?.took ?? 0) * REST),
      staleTime: 10_000,
      retry: retryUnlessFinal,
    })),
  });
  const failed = sources.filter((_, i) => answers[i].error);
  return {
    items: sortAttention(sources.flatMap((source, i) => (answers[i].data?.items ?? []).map((item) => ({ ...item, source })))),
    checked: sources.filter((_, i) => answers[i].data && !answers[i].error).map((s) => s.what),
    failed: failed.map((s) => s.what),
    loading: answers.some((a) => a.isPending),
    retry: () => answers.forEach((a) => a.error && void a.refetch()),
  };
}
