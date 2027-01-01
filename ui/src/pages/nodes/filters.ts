import { useSearchParams } from 'react-router';
import { formatCount, pluralCount } from '@/lib/format';

/** Filters in the address, so that a link shows the same. */
export function useFilters() {
  const [params, setParams] = useSearchParams();
  const set = (values: Record<string, string>) =>
    setParams((now) => {
      const next = new URLSearchParams(now);
      for (const [key, value] of Object.entries(values)) {
        if (value) next.set(key, value);
        else next.delete(key);
      }
      return next;
    });
  return { value: (key: string) => params.get(key) ?? '', set };
}

export interface PagedQuery {
  error: unknown;
  refetch: () => unknown;
  hasNextPage: boolean;
  fetchNextPage: () => unknown;
  isFetchingNextPage: boolean;
  data?: { pages: { total: number }[] };
}

/** "50 of 312 nodes" */
export const resultOf = (query: PagedQuery, rows: number | undefined, noun: string) =>
  rows === undefined ? undefined : `${formatCount(rows)} of ${pluralCount(query.data?.pages[0]?.total ?? rows, noun)}`;
