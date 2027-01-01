import { useQuery } from '@tanstack/react-query';
import { placeOf, type Place } from '@/lib/applying';
import type { Schemas } from '@/lib/v2/client';
import { applyingQuery } from '@/lib/v2/queries';

/** What the state of the cluster says about a change that its agent applies. Nothing once that is over. */
export function usePlace(change?: Schemas['Change']): { place?: Place; loading: boolean } {
  const asks = !!change?.applied && !change.applied.over;
  const { data, isLoading } = useQuery({ ...applyingQuery(change?.workload.cluster ?? ''), enabled: asks });
  return { place: asks && data ? placeOf(data, change.workload.namespace, change.id) : undefined, loading: isLoading };
}
