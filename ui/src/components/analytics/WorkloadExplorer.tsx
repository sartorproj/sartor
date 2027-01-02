import { useId, type ReactNode } from 'react';
import { AlertTriangle, ChevronLeft, ChevronRight, ChevronsLeft, ChevronsRight, RefreshCw } from 'lucide-react';
import { Link } from 'react-router';
import { formatCount, pluralCount } from '@/lib/format';
import { cn } from '@/lib/utils';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';
import { rangeText } from '@/lib/workloadDisplay';
import { matchesWorkloadFilters } from '@/lib/workloadFacets';
import { activeFilterCount, filtersOf, isFilterableValue, PAGE_SIZES, toggleValue, WORKLOAD_SORT_KEYS } from '@/lib/workloadQuery';
import { ApiProblem } from '../ApiProblem';
import { Panel } from '../Page';
import { PricingNote } from '../PricingNote';
import { RunningTimeNote } from '../RunningTimeNote';
import { Loading, State } from '../State';
import { Button } from '../ui/button';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '../ui/select';
import { ClusterBars } from './ClusterBars';
import { ConvertedTotals } from './ConvertedTotals';
import { SavingsHeadline } from './SavingsHeadline';
import { SavingsFitChart } from './SavingsFitChart';
import { SavingsMap } from './SavingsMap';
import type { WorkloadExplorer } from './useWorkloadExplorer';
import { WorkloadTable } from './WorkloadTable';

const SORT_LABELS: Record<string, string> = {
  workloadName: 'workload',
  cluster: 'cluster',
  workloadKind: 'kind',
  replicas: 'replicas',
  'cpu.totalRequestedCores': 'requested CPU',
  'cpu.netPercent': 'CPU change',
  'memory.totalRequestedGiB': 'requested memory',
  'memory.netPercent': 'memory change',
  'cpu.netCores': 'net cores',
  'memory.netGiB': 'net GiB',
  'cost.netPerMonth': 'possible a month',
};

function sortLabel(sort: string): string {
  return Object.hasOwn(SORT_LABELS, sort) ? SORT_LABELS[sort] : (WORKLOAD_SORT_KEYS as readonly string[]).includes(sort) ? sort : 'net cores';
}

function Footer({ explorer }: { explorer: WorkloadExplorer }) {
  const { report, state } = explorer;
  const rowsLabelId = useId();
  if (!report) return null;
  const count = report.workloads.length;
  const atStart = state.offset === 0;
  const atEnd = state.offset + state.limit >= report.available;
  const pages = Math.max(1, Math.ceil(report.available / state.limit));
  const pageNumber = Math.min(pages, Math.floor(state.offset / state.limit) + 1);
  return (
    <div className="flex shrink-0 flex-wrap items-center gap-3 border-t border-border bg-panel px-4 py-2 text-xs text-muted-foreground">
      <span className="font-mono tabular-nums">
        {rangeText(state.offset, count, report.available)} rows · sorted by {sortLabel(state.sort)} {state.order === 'asc' ? '↑' : '↓'}
        {report.available < report.total && ` · ${formatCount(report.total)} match, too many to list`}
      </span>
      {explorer.page.isFetching && <RefreshCw aria-label="Updating" className="h-3 w-3 animate-spin" />}
      <div className="ml-auto flex items-center gap-2">
        <div className="flex items-center gap-1.5">
          <span id={rowsLabelId}>Rows</span>
          <Select value={String(state.limit)} onValueChange={(v) => explorer.setLimit(Number(v))}>
            <SelectTrigger aria-labelledby={rowsLabelId} className="h-6 w-auto gap-1 rounded border-border px-1 font-mono text-xs text-foreground [&_svg]:h-3 [&_svg]:w-3">
              <SelectValue>{state.limit}</SelectValue>
            </SelectTrigger>
            <SelectContent className="min-w-[4rem]">
              {[...new Set([...PAGE_SIZES, state.limit])].sort((a, b) => a - b).map((n) => (
                <SelectItem key={n} value={String(n)} className="font-mono text-xs">
                  {n}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <span className="whitespace-nowrap font-mono tabular-nums">
          page {formatCount(pageNumber)} / {formatCount(pages)}
        </span>
        <div className="flex">
          <Button variant="ghost" size="icon" className="h-7 w-7 pointer-coarse:size-11" aria-label="First page" disabled={atStart} onClick={() => explorer.setOffset(0)}>
            <ChevronsLeft className="h-3.5 w-3.5" />
          </Button>
          <Button variant="ghost" size="icon" className="h-7 w-7 pointer-coarse:size-11" aria-label="Previous page" disabled={atStart} onClick={() => explorer.setOffset(state.offset - state.limit)}>
            <ChevronLeft className="h-3.5 w-3.5" />
          </Button>
          <Button variant="ghost" size="icon" className="h-7 w-7 pointer-coarse:size-11" aria-label="Next page" disabled={atEnd} onClick={() => explorer.setOffset(state.offset + state.limit)}>
            <ChevronRight className="h-3.5 w-3.5" />
          </Button>
          <Button variant="ghost" size="icon" className="h-7 w-7 pointer-coarse:size-11" aria-label="Last page" disabled={atEnd} onClick={() => explorer.setOffset(explorer.lastOffset)}>
            <ChevronsRight className="h-3.5 w-3.5" />
          </Button>
        </div>
      </div>
    </div>
  );
}

function TableArea({ explorer }: { explorer: WorkloadExplorer }) {
  const { page, report, state } = explorer;
  if (!report) {
    if (!page.error) return <Loading what="the workloads" rows={8} />;
    return (
      <div className="p-4">
        <ApiProblem error={page.error} what="the workloads" onRetry={page.refetch} />
      </div>
    );
  }
  if (explorer.pastEnd) {
    return (
      <State
        kind="noMatch"
        title="This page is past the last row"
        action={
          <Button variant="outline" onClick={() => explorer.setOffset(explorer.lastOffset)}>
            Go to the last page
          </Button>
        }
      >
        {formatCount(report.available)} workloads match, fewer than this page starts at ({formatCount(state.offset + 1)}).
      </State>
    );
  }
  if (report.workloads.length === 0) {
    const active = activeFilterCount({ ...state, clusters: [] });
    return active > 0 ? (
      <State
        kind="noMatch"
        title="No workload matches"
        action={
          <Button variant="outline" onClick={explorer.resetFilters}>
            Clear filters
          </Button>
        }
      >
        {pluralCount(active, 'filter')} {active === 1 ? 'hides' : 'hide'} all of them.
      </State>
    ) : (
      <State kind="empty" title="No workloads yet">
        The savings of a workload are here once Sartor follows and analyzed it.
      </State>
    );
  }
  return (
    <WorkloadTable
      rows={report.workloads}
      sort={state.sort}
      order={state.order}
      onSort={explorer.setSort}
      currency={report.pricing?.currency}
      expanded={explorer.expanded}
      onToggle={explorer.toggleExpanded}
      stale={page.isPlaceholderData}
    />
  );
}

function AttentionNote({ explorer }: { explorer: WorkloadExplorer }) {
  const [selected] = useSelectedClusters();
  const attention = explorer.derived?.attention;
  if (!attention || (attention.under === 0 && attention.conflicts === 0)) return null;
  const { state } = explorer;
  const parts: React.ReactNode[] = [];
  if (attention.under > 0) {
    parts.push(
      <button key="under" type="button" className="underline-offset-2 hover:underline" onClick={() => explorer.updateFilters({ directions: ['under'] })}>
        {formatCount(attention.under)} {attention.under === 1 ? 'needs' : 'need'} higher requests
      </button>,
    );
  }
  if (attention.conflicts > 0) {
    parts.push(
      <button key="conflicts" type="button" className="underline-offset-2 hover:underline" onClick={() => explorer.updateFilters({ conflicts: true })}>
        {formatCount(attention.conflicts)} {attention.conflicts === 1 ? 'has an autoscaler conflict' : 'have an autoscaler conflict'}
      </button>,
    );
  }
  const focused = state.directions.length === 1 && state.directions[0] === 'under';
  if (focused || state.conflicts === true) return null;
  return (
    <div className="flex items-center gap-2 border-b border-border px-4 py-2 text-13 text-warn">
      <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
      <span className="flex flex-wrap gap-x-1">
        Of these workloads,
        {parts.map((p, i) => (
          <span key={i}>
            {i > 0 && 'and '}
            {p}
          </span>
        ))}
        <span className="text-muted-foreground">
          (one can have both, or a more serious problem).{' '}
          <Link to={withClusters('/workloads?state=attention', selected)} className="text-primary underline underline-offset-2">
            All that need attention
          </Link>
        </span>
      </span>
    </div>
  );
}

/** The totals of all workloads that match, at today's prices. */
export function MatchingTotals({ explorer }: { explorer: WorkloadExplorer }) {
  const { report, page, state } = explorer;
  const filters = filtersOf(state);
  const fitRows = page.data?.rows.filter((r) => matchesWorkloadFilters(r, filters)) ?? [];
  // The list of the workloads says why.
  if (!report && explorer.page.error) return null;
  return (
    <Panel title="Still possible" note="If all recommendations of the workloads that match the filters are applied" flush className="overflow-hidden">
      <SavingsHeadline report={report} loading={!report} />
      <ConvertedTotals totals={explorer.convertedTotals} normal={report?.totals} currency={report?.pricing?.currency} />
      <div className="border-t border-border px-4 py-4">
        <SavingsFitChart rows={fitRows} loading={page.isLoading} />
      </div>
      <AttentionNote explorer={explorer} />
      <PricingNote pricing={report?.pricing} className="px-4 py-2.5" />
    </Panel>
  );
}

/** Where the savings are. A click narrows the filters. */
export function SavingsPlaces({ explorer }: { explorer: WorkloadExplorer }) {
  const { scan, derived, state } = explorer;
  const { showClusters } = useServer();
  return (
    <Panel className={cn('[&>div]:grid [&>div]:gap-6', showClusters && '[&>div]:lg:grid-cols-[minmax(0,1fr)_300px]')}>
      <SavingsMap
        groups={derived?.map.groups ?? []}
        level={derived?.map.level ?? 'namespace'}
        resource={explorer.resource}
        onResource={explorer.setResource}
        view={explorer.mapView}
        onView={explorer.setMapView}
        onDrill={explorer.drill}
        loading={scan.isLoading}
        error={explorer.scanError}
        partial={scan.data?.truncated}
      />
      {showClusters && (
        <ClusterBars
          clusters={derived?.clusters ?? []}
          selected={state.clusters}
          canFilter={(c) => isFilterableValue('cluster', c)}
          onToggle={(c) => explorer.updateFilters({ clusters: toggleValue(state.clusters, c) })}
          loading={scan.isLoading}
          error={explorer.scanError}
        />
      )}
    </Panel>
  );
}

export function WorkloadSavings({ explorer, note }: { explorer: WorkloadExplorer; note?: ReactNode }) {
  return (
    <Panel id="workloads" title="By workload" note={note} flush className="scroll-mt-4 overflow-hidden">
      <TableArea explorer={explorer} />
      <RunningTimeNote rows={explorer.report?.workloads ?? []} className="border-t border-border px-4 py-2.5 text-xs text-muted-foreground" />
      <Footer explorer={explorer} />
    </Panel>
  );
}
