import { useQueries } from '@tanstack/react-query';
import { useSelectedClusters, useServer } from '@/lib/server';
import { retryUnlessFinal } from '@/lib/v2/client';
import type { NavArea } from './navigation';

const REFRESH_MS = 60_000;

/** What waits in an area. */
export interface NavCount {
  count: number;
  /** "waiting for your approval" */
  what: string;
}

export type NavCounts = Record<string, NavCount>;

/** Of the areas in the navigation, by id. An area is left out at 0, and as long as its number isn't known. */
export function useNavCounts(areas: NavArea[]): NavCounts {
  const server = useServer();
  const [selected] = useSelectedClusters();
  const sources = areas.flatMap(({ id, nav: { count } }) => (count && (count.shown?.(server) ?? true) ? [{ id, ...count }] : []));
  const answers = useQueries({
    queries: sources.map(({ id, load }) => ({
      queryKey: ['v2', 'nav-count', id, selected],
      queryFn: () => load(selected),
      refetchInterval: REFRESH_MS,
      retry: retryUnlessFinal,
    })),
  });
  return Object.fromEntries(
    sources.flatMap(({ id, what }, i) => {
      const { data, isError } = answers[i];
      return !isError && data && data > 0 ? [[id, { count: data, what }]] : [];
    }),
  );
}
