import { useInfiniteQuery } from '@tanstack/react-query';
import { Choice } from '@/components/Choice';
import { FilterBar } from '@/components/FilterBar';
import { BlockerList } from '@/components/nodes/BlockerParts';
import { Panel } from '@/components/Page';
import { State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { AUTOSCALER_FILTERS, EFFECT_FILTERS, hiddenMatch, picked, type ClusterNodes } from '@/lib/consolidation';
import { useSelectedClusters, useServer } from '@/lib/server';
import type { BlockerFilters } from '@/lib/v2/api';
import { blockersQuery } from '@/lib/v2/queries';
import { resultOf, useFilters } from './filters';
import { Paged, SearchField } from './list';
import { CurrencyNote, NoBlockers, NodesFrame } from './NodesFrame';

const TIMES = [
  { value: '', label: 'There now' },
  { value: 'true', label: 'Gone in the last 30 days' },
];
const SORTS = [
  { value: '', label: 'Largest saving' },
  { value: 'nodes', label: 'Most nodes' },
  { value: 'since', label: 'Newest' },
];

function List({ clusters }: { clusters: ClusterNodes[] }) {
  const { showClusters } = useServer();
  const [selected] = useSelectedClusters();
  const { value, set } = useFilters();
  const filters: BlockerFilters = {
    cluster: selected,
    autoscaler: picked(AUTOSCALER_FILTERS, value('autoscaler')),
    effect: picked(EFFECT_FILTERS, value('effect')),
    search: value('search') || undefined,
    resolved: value('resolved') === 'true' || undefined,
    sort: picked<NonNullable<BlockerFilters['sort']>>(SORTS, value('sort'))?.[0],
  };
  const query = useInfiniteQuery(blockersQuery(filters));
  const rows = query.data?.pages.flatMap((p) => p.items);
  const filtered = !!(filters.autoscaler || filters.effect || filters.search);
  const clear = () => set({ autoscaler: '', effect: '', search: '' });
  return (
    <>
      <FilterBar
        more={
          <>
            <Choice labelled label="Autoscaler" value={filters.autoscaler?.[0] ?? ''} options={AUTOSCALER_FILTERS} onChange={(v) => set({ autoscaler: v })} />
            <Choice labelled label="Sort by" value={filters.sort ?? ''} options={SORTS} onChange={(v) => set({ sort: v })} />
          </>
        }
        moreActive={[filters.autoscaler, filters.sort].filter(Boolean).length}
        onClear={filtered ? clear : undefined}
        result={resultOf(query, rows?.length, 'blocker')}
      >
        <SearchField key={value('search')} label="Object or workload" value={value('search')} onChange={(v) => set({ search: v })} />
        <Choice label="When" value={filters.resolved ? 'true' : ''} options={TIMES} onChange={(v) => set({ resolved: v })} />
        <Choice label="Effect" value={filters.effect?.[0] ?? ''} options={EFFECT_FILTERS} onChange={(v) => set({ effect: v })} />
      </FilterBar>
      <Paged
        query={query}
        noun="blocker"
        rows={rows?.length}
        empty={
          filtered ? (
            <Panel flush>
              <State
                kind="noMatch"
                title="No blockers like this"
                action={
                  <Button variant="outline" onClick={clear}>
                    Clear filters
                  </Button>
                }
              >
                Choose another effect, autoscaler, name or cluster.
              </State>
            </Panel>
          ) : filters.resolved ? (
            <Panel flush>
              <State kind="empty" title="None has gone in the last 30 days">
                Blockers that are fixed, or whose nodes are gone, are here for 30 days.
              </State>
            </Panel>
          ) : (
            <NoBlockers clusters={clusters} />
          )
        }
      >
        {!filters.resolved && !filters.sort && <CurrencyNote clusters={clusters} />}
        {filters.resolved && <p className="text-13 text-muted-foreground">These are gone. The amounts are what was known when they were last seen, not what was saved.</p>}
        <Panel aria-label="Blockers" flush>
          <BlockerList blockers={rows ?? []} cluster={showClusters} hidden={(b) => hiddenMatch(b, value('search'))} />
        </Panel>
      </Paged>
    </>
  );
}

export default function Blockers() {
  return <NodesFrame title="Node blockers">{(clusters) => <List clusters={clusters} />}</NodesFrame>;
}
