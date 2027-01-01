import { useInfiniteQuery } from '@tanstack/react-query';
import { X } from 'lucide-react';
import { Choice } from '@/components/Choice';
import { FilterBar } from '@/components/FilterBar';
import { NodeTable } from '@/components/nodes/NodeTable';
import { Panel } from '@/components/Page';
import { State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { AUTOSCALER_FILTERS, OUTCOME_FILTERS, picked, type ClusterNodes } from '@/lib/consolidation';
import { useSelectedClusters, useServer } from '@/lib/server';
import type { NodeFilters } from '@/lib/v2/api';
import { nodesQuery } from '@/lib/v2/queries';
import { resultOf, useFilters } from './filters';
import { Paged, SearchField } from './list';
import { CurrencyNote, NodesFrame } from './NodesFrame';

const SORTS = [
  { value: '', label: 'Largest saving' },
  { value: 'price', label: 'Highest price' },
  { value: 'name', label: 'Name' },
];

function List({ clusters }: { clusters: ClusterNodes[] }) {
  const { showClusters } = useServer();
  const [selected] = useSelectedClusters();
  const { value, set } = useFilters();
  const sort = picked<NonNullable<NodeFilters['sort']>>(SORTS, value('sort'))?.[0];
  const filters: NodeFilters = {
    cluster: selected,
    autoscaler: picked(AUTOSCALER_FILTERS, value('autoscaler')),
    outcome: picked(OUTCOME_FILTERS, value('outcome')),
    blocker: value('blocker') || undefined,
    search: value('search') || undefined,
    sort,
    order: sort === 'name' ? 'asc' : undefined,
  };
  const query = useInfiniteQuery(nodesQuery(filters));
  const rows = query.data?.pages.flatMap((p) => p.items);
  const blocker = rows?.flatMap((n) => n.blockers).find((b) => b.id === filters.blocker);
  const filtered = !!(filters.autoscaler || filters.outcome || filters.search || filters.blocker);
  const clear = () => set({ autoscaler: '', outcome: '', search: '', blocker: '' });
  return (
    <>
      <FilterBar
        more={
          <>
            <Choice labelled label="Autoscaler" value={filters.autoscaler?.[0] ?? ''} options={AUTOSCALER_FILTERS} onChange={(v) => set({ autoscaler: v })} />
            <Choice labelled label="Sort by" value={sort ?? ''} options={SORTS} onChange={(v) => set({ sort: v })} />
          </>
        }
        moreActive={[filters.autoscaler, sort].filter(Boolean).length}
        onClear={filtered ? clear : undefined}
        result={resultOf(query, rows?.length, 'node')}
      >
        <SearchField key={value('search')} label="Node or pool" value={value('search')} onChange={(v) => set({ search: v })} />
        <Choice label="Can it go?" value={filters.outcome?.[0] ?? ''} options={OUTCOME_FILTERS} onChange={(v) => set({ outcome: v })} />
        {filters.blocker && (
          <Button variant="outline" className="min-w-0 max-w-full" onClick={() => set({ blocker: '' })}>
            <span className="truncate">Held by {blocker ? `${blocker.object.kind} ${blocker.object.name}` : 'one blocker'}</span>
            <X aria-hidden />
            <span className="sr-only">, show the nodes of all blockers</span>
          </Button>
        )}
      </FilterBar>
      <Paged
        query={query}
        noun="node"
        rows={rows?.length}
        empty={
          <Panel flush>
            {filtered ? (
              <State
                kind="noMatch"
                title="No nodes like this"
                action={
                  <Button variant="outline" onClick={clear}>
                    Clear filters
                  </Button>
                }
              >
                Choose others, or another name or cluster.
              </State>
            ) : (
              <State kind="empty" title="No nodes">
                The report has none. Nodes that the provider runs for single pods are left out.
              </State>
            )}
          </Panel>
        }
      >
        {sort !== 'name' && <CurrencyNote clusters={clusters} />}
        <NodeTable nodes={rows ?? []} showCluster={showClusters} />
      </Paged>
    </>
  );
}

export default function Nodes() {
  return <NodesFrame title="Nodes">{(clusters) => <List clusters={clusters} />}</NodesFrame>;
}
