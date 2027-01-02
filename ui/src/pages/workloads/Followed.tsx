import { Fragment, useMemo, type ReactNode } from 'react';
import { Link, useSearchParams } from 'react-router';
import { keepPreviousData, useQuery } from '@tanstack/react-query';
import { ApiProblem } from '@/components/ApiProblem';
import { ComingWorkloads } from '@/components/ComingWorkloads';
import { FilterBar } from '@/components/FilterBar';
import { FilterSelect } from '@/components/FilterSelect';
import { Page, Panel } from '@/components/Page';
import { SearchField } from '@/components/SearchField';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { formatCount, pluralCount } from '@/lib/format';
import { withParams } from '@/lib/params';
import { listed as listOf } from '@/lib/words';
import { inClusters, useSelectedClusters } from '@/lib/server';
import { EMPTY_FILTERS, hasActiveFilters } from '@/lib/workloadQuery';
import { withClusters } from '@/lib/paths';
import { ATTENTION_STATES, ATTENTION_TEXT } from '@/lib/workloadState';
import { workloadsQuery } from '@/lib/v2/queries';
import { defaultOrder, filterOptions, FILTERS, localFilters, matchingPlaces, parseFollowedView, placesOf, rowsOf, serverFilters, sortFollowed, type Place, type Sort } from './followedRows';
import { FollowedTable } from './FollowedTable';
import { NothingFollowed } from './NothingFollowed';
import { chipFromParam, rowMatchesChip } from './chipFilters';
import { WorkloadChips } from './WorkloadChips';
import { WorkloadDrawer } from '@/components/workloads/WorkloadDrawer';
import { FitGaugeLegend } from '@/components/workloads/FitGauge';

const VISIBLE = 2;

/** With how many need attention why, which adds up to all that do. */
function sentenceOf(places: Place[], selected: string[]): ReactNode {
  const clusters = new Set(places.map((p) => p.workload.cluster)).size;
  const attention = places.filter((p) => ATTENTION_STATES.includes(p.state.id)).length;
  const waiting = places.filter((p) => p.state.id === 'waiting').length;
  const reasons = ATTENTION_STATES.map((id) => ({ id, count: places.filter((p) => p.state.id === id).length })).filter(({ count }) => count > 0);
  return (
    <>
      {`Sartor follows ${pluralCount(places.length, 'workload')}${clusters > 1 ? ` in ${pluralCount(clusters, 'cluster')}` : ''}. `}
      {attention === 0 ? 'None needs attention.' : `${formatCount(attention)} ${attention === 1 ? 'needs' : 'need'} attention: `}
      {reasons.map(({ id, count }, i) => (
        <Fragment key={id}>
          {i > 0 && ', '}
          <Link to={withClusters(`/workloads?state=${id}`, selected)} className="text-link underline underline-offset-2">
            {formatCount(count)} {ATTENTION_TEXT[id]![count === 1 ? 'one' : 'many']}
          </Link>
        </Fragment>
      ))}
      {attention > 0 && '.'}
      {waiting > 0 && ` ${formatCount(waiting)} ${waiting === 1 ? "isn't" : "aren't"} analyzed yet.`}
    </>
  );
}

/** The workloads that a Tailoring or a policy applies to, each once with the clusters it runs in. */
export default function Followed() {
  const [params, setParams] = useSearchParams();
  const [selected] = useSelectedClusters();
  const view = useMemo(() => parseFollowedView(params), [params]);
  const all = useQuery(workloadsQuery());
  // What the list of all leaves out can still be found with the filters that the server knows.
  const search = { ...EMPTY_FILTERS, ...serverFilters(view), clusters: selected, search: view.search };
  const partial = all.data?.truncated === true;
  const narrowed = partial && hasActiveFilters(search);
  const found = useQuery({ ...workloadsQuery(search), enabled: narrowed, placeholderData: keepPreviousData });
  const scan = narrowed && found.data ? found.data : all.data;

  const places = useMemo(() => scan && placesOf(scan.items.filter((w) => inClusters(selected, w.cluster))), [scan, selected]);
  const matching = useMemo(() => places && matchingPlaces(places, view), [places, view]);
  const chip = useMemo(() => chipFromParam(params.get('chip')), [params]);
  const sorted = useMemo(() => matching && sortFollowed(rowsOf(matching), view.sort, view.order), [matching, view.sort, view.order]);
  const rows = useMemo(() => sorted && (chip === 'all' ? sorted : sorted.filter((r) => rowMatchesChip(r, chip))), [sorted, chip]);
  const listed = useMemo(() => (partial && all.data ? placesOf(all.data.items.filter((w) => inClusters(selected, w.cluster))) : places), [partial, all.data, selected, places]);
  const options = useMemo(() => filterOptions(listed ?? [], view, partial), [listed, view, partial]);

  const set = (change: Record<string, string | undefined>) => setParams((current) => withParams(current, change), { replace: true });
  const onSort = (sort: Sort) => {
    const order = view.sort === sort ? (view.order === 'asc' ? 'desc' : 'asc') : defaultOrder(sort);
    set({ sort: sort === 'name' && order === 'asc' ? undefined : sort, order: order === defaultOrder(sort) ? undefined : order });
  };

  const active = Object.keys(view.filters).length + Number(view.search !== '');
  const clear = () => set({ search: undefined, ...Object.fromEntries(FILTERS.map((f) => [f.name, undefined])) });
  const more = FILTERS.slice(VISIBLE).filter((f) => view.filters[f.name] !== undefined || options[f.name].length > (partial || f.name === 'convertible' ? 0 : 1));
  const select = (filter: (typeof FILTERS)[number], labelled: boolean) => (
    <FilterSelect key={filter.name} label={filter.label} all={filter.all} value={view.filters[filter.name]} options={options[filter.name]} onChange={(value) => set({ [filter.name]: value })} labelled={labelled} />
  );

  const local = localFilters(view);

  let body;
  if (!places || !matching || !rows) {
    body = (
      <Panel flush>{all.error ? <div className="p-4"><ApiProblem error={all.error} what="the workloads" onRetry={all.refetch} /></div> : <Loading what="the workloads" rows={8} />}</Panel>
    );
  } else if (places.length === 0 && active === 0) {
    body = <NothingFollowed />;
  } else {
    body = (
      <>
        <FilterBar
          more={more.length > 0 && more.map((f) => select(f, true))}
          moreActive={FILTERS.slice(VISIBLE).filter((f) => view.filters[f.name] !== undefined).length}
          onClear={active > 0 ? clear : undefined}
          result={active > 0 ? (partial ? pluralCount(matching.length, 'workload') : `${formatCount(matching.length)} of ${pluralCount(places.length, 'workload')}`) : undefined}
        >
          <SearchField label="Search workloads" value={view.search} onChange={(value) => set({ search: value })} />
          {FILTERS.slice(0, VISIBLE).map((f) => select(f, false))}
        </FilterBar>
        <Panel flush className="overflow-hidden">
          {scan?.truncated && (
            <State kind="partial" title={`Only ${formatCount(scan.items.length)} of ${formatCount(scan.total)} workloads are listed`} className="border-b border-border">
              {local.length > 0 ? `${listOf(local)} only ${local.length === 1 ? 'covers' : 'cover'} those. ` : ''}The search and the filters for the namespace, the autoscaler and the scaling target cover all.
            </State>
          )}
          {rows.length > 0 ? (
            <>
              <FollowedTable key={params.toString()} rows={rows} sort={view.sort} order={view.order} onSort={onSort} currency={scan?.pricing?.currency} />
              <footer className="border-t border-border px-4 py-2.5">
                <FitGaugeLegend />
              </footer>
            </>
          ) : (
            <State
              kind="noMatch"
              title="No workload matches"
              action={
                <Button variant="outline" onClick={clear}>
                  Clear filters
                </Button>
              }
            >
              {partial ? 'Another filter may find more.' : `${pluralCount(places.length, 'workload')} ${places.length === 1 ? 'is' : 'are'} hidden by the filters.`}
            </State>
          )}
        </Panel>
      </>
    );
  }

  // Of a part, only how many there are is certain.
  const whole = partial && selected.length === 0 && all.data ? `Sartor follows ${pluralCount(all.data.total, 'workload')}.` : undefined;
  const sentence = partial ? whole : places && places.length > 0 ? sentenceOf(places, selected) : undefined;
  return (
    <Page title="Workloads" sentence={sentence} clusters="switch" tabs={<WorkloadChips />}>
      <ComingWorkloads />
      {body}
      {rows && rows.length > 0 && <WorkloadDrawer rows={rows} />}
    </Page>
  );
}
