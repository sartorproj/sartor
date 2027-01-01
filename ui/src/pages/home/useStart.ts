import { useQuery } from '@tanstack/react-query';
import { useServer } from '@/lib/server';
import { isProblem } from '@/lib/v2/client';
import { clustersQuery, discoveryQuery, savingsQuery, settingsQuery } from '@/lib/v2/queries';
import { startSteps, type StartStep } from './startSteps';

export interface Start {
  /** Undefined until all of it is known. */
  steps?: StartStep[];
  failed: boolean;
}

const FAST_MS = 10_000;

/** What the steps of a new installation need to know. They change while somebody follows them, so it is asked often. */
export function useStart(shown: boolean): Start {
  const { info } = useServer();
  const looks = !!info && !info.missing.some((m) => m.feature === 'discovery');
  const clusters = useQuery({ ...clustersQuery(), enabled: shown, refetchInterval: FAST_MS });
  const settings = useQuery({ ...settingsQuery(), enabled: shown, refetchInterval: FAST_MS });
  const { data: savings } = useQuery({ ...savingsQuery([]), enabled: shown, refetchInterval: FAST_MS });
  const scans = useQuery({ ...discoveryQuery(), enabled: shown && looks, refetchInterval: FAST_MS });
  const noAtelier = isProblem(settings.error, 'atelier_not_found');
  const known = settings.data ?? (noAtelier ? null : undefined);
  // The scans are the slowest part, and an older server has none.
  const waits = looks && scans.isLoading;
  const steps = info && clusters.data && known !== undefined && !waits ? startSteps({ info, clusters: clusters.data.items, settings: known, scans: scans.data?.items, counts: savings?.tailorings }) : undefined;
  return { steps, failed: !!clusters.error || (!!settings.error && !noAtelier) };
}
