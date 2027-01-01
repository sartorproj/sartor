import { useState } from 'react';
import { useInfiniteQuery } from '@tanstack/react-query';
import { RefreshCw } from 'lucide-react';
import { Filter } from '@/components/alerts/Filter';
import { ShowMore } from '@/components/alerts/ShowMore';
import { ApiProblem } from '@/components/ApiProblem';
import { FeatureState, useFeature } from '@/components/FeatureState';
import { Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { knowsFeature } from '@/lib/features';
import type { WorkloadRef } from '@/lib/paths';
import { changesWithGaps, PROMOTIONS_LIMITED } from '@/lib/recorded';
import { seesAllNamespaces } from '@/lib/rights';
import { useServer } from '@/lib/server';
import { eventTime } from '@/lib/timeline';
import type { RecordedFilters } from '@/lib/v2/api';
import { clusterChangesQuery, promotionsQuery, promotionStagesQuery } from '@/lib/v2/queries';
import { ClusterChangeRow, GapRow, PromotionRow, StageRow } from './ChangeRows';

const DAY = 24 * 3_600_000;
const PERIODS = [
  { value: '1', label: 'Last 24 hours' },
  { value: '7', label: 'Last 7 days' },
  { value: '30', label: 'Last 30 days' },
];

function Changes({ filters }: { filters: RecordedFilters }) {
  const { data, error, refetch, hasNextPage, fetchNextPage, isFetchingNextPage } = useInfiniteQuery(clusterChangesQuery(filters));
  const rows = data && changesWithGaps(data.pages.flatMap((p) => p.items), data.pages[0].gaps, hasNextPage);
  return (
    <Panel title="Changes in the cluster" note="Newest first" flush>
      {!rows ? (
        error ? <ApiProblem error={error} what="the recorded changes" onRetry={refetch} /> : <Loading what="the recorded changes" />
      ) : rows.length === 0 ? (
        <State kind="empty" title="Nothing was changed in this time">The agent was watching all the time.</State>
      ) : (
        <ul>
          {rows.map((r, i) => (r.change ? <ClusterChangeRow key={r.change.id} change={r.change} /> : <GapRow key={`gap/${i}`} gap={r.gap} />))}
        </ul>
      )}
      {rows && hasNextPage && <ShowMore shown={rows.length} loading={isFetchingNextPage} onClick={() => fetchNextPage()} />}
    </Panel>
  );
}

function Promotions({ filters }: { filters: RecordedFilters & { workload: WorkloadRef } }) {
  const { info } = useServer();
  const limited = !!info && !seesAllNamespaces(info, filters.workload.cluster);
  const { data, error, refetch, hasNextPage, fetchNextPage, isFetchingNextPage } = useInfiniteQuery(promotionsQuery(filters));
  const promotions = data?.pages.flatMap((p) => p.items);
  return (
    <Panel title="Promotions" note="By Kargo, newest first" flush>
      {!promotions ? (
        error ? <ApiProblem error={error} what="the promotions" onRetry={refetch} /> : <Loading what="the promotions" />
      ) : promotions.length === 0 ? (
        <State kind="empty" title="No promotion is known for this time">{limited ? PROMOTIONS_LIMITED : "Sartor can't always tell which workloads a promotion changes."}</State>
      ) : (
        <ul>
          {promotions.map((p) => (
            <PromotionRow key={p.id} promotion={p} />
          ))}
        </ul>
      )}
      {limited && !!promotions?.length && <p className="border-t border-border px-4 py-2.5 text-13 text-muted-foreground">{PROMOTIONS_LIMITED}</p>}
      {promotions && hasNextPage && <ShowMore shown={promotions.length} loading={isFetchingNextPage} onClick={() => fetchNextPage()} />}
    </Panel>
  );
}

/** Left out when Kargo brings nothing to this workload. */
function Stages({ workload }: { workload: WorkloadRef }) {
  const { data, error, refetch, hasNextPage, fetchNextPage, isFetchingNextPage } = useInfiniteQuery(promotionStagesQuery(workload));
  const stages = data?.pages.flatMap((p) => p.items) ?? [];
  if (!error && stages.length === 0) return null;
  return (
    <Panel title="Stages of Kargo" flush>
      {error && !data ? <ApiProblem error={error} what="the stages" onRetry={refetch} /> : <ul>{stages.map((s) => <StageRow key={[s.cluster, s.project, s.name].join('/')} stage={s} />)}</ul>}
      {hasNextPage && <ShowMore shown={stages.length} loading={isFetchingNextPage} onClick={() => fetchNextPage()} />}
    </Panel>
  );
}

/** What was recorded about a workload, with the times in which nobody was watching. */
export default function RecordedChanges({ workload }: { workload: WorkloadRef }) {
  const { info } = useServer();
  const changes = useFeature('clusterChanges');
  const promotions = useFeature('promotions');
  const [days, setDays] = useState('7');
  const [until, setUntil] = useState(() => Date.now());
  const filters = { workload, since: new Date(until - Number(days) * DAY).toISOString(), before: new Date(until).toISOString() };
  return (
    <>
      <div className="flex flex-wrap items-center gap-3">
        <Filter label="Time" value={days} options={PERIODS} onChange={setDays} />
        <Button variant="outline" onClick={() => setUntil(Date.now())}>
          <RefreshCw aria-hidden />
          Refresh
        </Button>
        <span className="text-13 text-muted-foreground">Until {eventTime(until)}. Changes are kept for 30 days.</span>
      </div>
      {promotions && <Stages workload={workload} />}
      {changes ? <Changes filters={filters} /> : knowsFeature(info, 'clusterChanges') && <Panel title="Changes in the cluster" flush><FeatureState feature="clusterChanges" what="Recorded changes" /></Panel>}
      {promotions && <Promotions filters={filters} />}
    </>
  );
}
