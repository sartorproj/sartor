import { useInfiniteQuery, useQuery } from '@tanstack/react-query';
import { Navigate, useSearchParams } from 'react-router';
import { ComingWorkloads } from '@/components/ComingWorkloads';
import { Page } from '@/components/Page';
import { useSelectedClusters, useServer } from '@/lib/server';
import { allChangesQuery, savingsQuery } from '@/lib/v2/queries';
import { AttentionList } from './AttentionList';
import { besidesSteps, missingAtStart } from './firstStart';
import { GettingStarted } from './GettingStarted';
import { headline } from './headline';
import { LatestChanges } from './LatestChanges';
import { SavingsSummary } from './SavingsSummary';
import { startSentence } from './startSteps';
import { useAttention } from './useAttention';
import { useStart } from './useStart';

/** The totals over time were on this page, with these filters in the address. */
const MOVED = ['window', 'scope', 'namespace'];

export default function Home() {
  const { info } = useServer();
  const [params] = useSearchParams();
  const all = useAttention();
  const { data: savings } = useQuery(savingsQuery([]));
  const missing = missingAtStart(savings?.tailorings);
  const start = useStart(!!missing);
  const { data: changes } = useInfiniteQuery(allChangesQuery({ clusters: useSelectedClusters()[0] }));
  if (MOVED.some((name) => params.has(name))) return <Navigate to={{ pathname: '/savings', search: `?${params}` }} replace />;

  const attention = start.steps && missing ? { ...all, items: besidesSteps(all.items), loading: false } : all;
  const quiet = attention.items.length === 0 && attention.failed.length === 0;
  const head =
    start.steps && missing
      ? { title: 'Set up Sartor', sentence: quiet ? startSentence(start.steps) : 'Look at what needs attention first, then go on with the steps.' }
      : headline(attention, info?.problems?.length ?? 0);
  return (
    <Page {...head} clusters="switch">
      <ComingWorkloads />
      <AttentionList attention={attention} />
      <GettingStarted missing={missing} start={start} main={attention.items.length === 0} />
      {(!missing || !!changes?.pages[0].items.length) && (
        <div className="grid grid-cols-[minmax(0,1fr)] items-start gap-4 lg:grid-cols-2">
          <LatestChanges />
          <SavingsSummary />
        </div>
      )}
    </Page>
  );
}
