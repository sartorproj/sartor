import { useMemo, type ReactNode } from 'react';
import { useSearchParams } from 'react-router';
import { ApiProblem } from '@/components/ApiProblem';
import { FilterBar } from '@/components/FilterBar';
import { FilterSelect } from '@/components/FilterSelect';
import { GPUSummary } from '@/components/gpu/GPUSummary';
import { GPUTables } from '@/components/gpu/GPUTables';
import { Page, Panel } from '@/components/Page';
import { SearchField } from '@/components/SearchField';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { EndpointUnavailableError } from '@/lib/api';
import { DISCOVERY_VIEWS, filterRows, type DiscoveryRow, type DiscoveryView } from '@/lib/discovery';
import { formatCount, pluralCount } from '@/lib/format';
import { withParams } from '@/lib/params';
import { FollowAction } from './FollowAction';
import { NotFollowedTable } from './NotFollowedTable';
import { MissingScans, ScanPanel } from './ScanPanel';
import { WorkloadChips } from './WorkloadChips';
import { useDiscovered, type Discovered } from './useDiscovered';

/** How a list of the scans looks until there is one. */
export function DiscoveryPage({ sentence, actions, children }: { sentence: (data: Discovered) => string; actions?: ReactNode; children: (data: Discovered, now: Date) => ReactNode }) {
  const { data, error, refetch, missing, truncated, updatedAt } = useDiscovered();
  let body;
  if (!data) {
    body = (
      <Panel flush>
        {error instanceof EndpointUnavailableError ? (
          <State kind="outdated" title="This Sartor server has no discovery">
            A newer version can scan every workload of the clusters. The workloads that Sartor follows are all here without it.
          </State>
        ) : error ? (
          <div className="p-4">
            <ApiProblem error={error} what="what the scans found" onRetry={refetch} />
          </div>
        ) : (
          <Loading what="what the scans found" rows={8} />
        )}
      </Panel>
    );
  } else {
    const now = new Date(updatedAt);
    const cut = truncated.workloads ?? truncated.skipped;
    const waiting = missing !== undefined || data.reports.length < data.scans.length;
    body = (
      <>
        {error != null && <ApiProblem error={error} what="the newest state of this list" onRetry={refetch} />}
        {(waiting || cut || truncated.followed) && (
          <Panel flush>
            <MissingScans scans={data.scans} missing={missing} now={now} />
            {cut && (
              <State kind="partial" title={`Only ${formatCount(cut.items.length)} of ${formatCount(cut.total)} workloads could be read`}>
                Select fewer clusters to see all of theirs.
              </State>
            )}
            {truncated.followed && (
              <State kind="partial" title="Some of these can already be followed">
                Sartor follows more workloads than this page can compare with.
              </State>
            )}
          </Panel>
        )}
        {data.reports.length > 0 && children(data, now)}
      </>
    );
  }
  return (
    <Page title="Workloads" sentence={data && data.reports.length > 0 ? sentence(data) : undefined} clusters="switch" actions={actions} tabs={<WorkloadChips />}>
      {body}
    </Page>
  );
}

const saving = ({ workload: { cost, cpuCores } }: DiscoveryRow, priced: boolean) => (priced ? (cost?.netPerMonth ?? -Infinity) : cpuCores);

/** The largest saving first. With several currencies the clusters stay apart, because their amounts don't compare. */
function sorted(rows: DiscoveryRow[], currencies: ReadonlyMap<string, string | undefined>): DiscoveryRow[] {
  if (new Set(currencies.values()).size > 1) return rows;
  return [...rows].sort((a, b) => saving(b, currencies.size > 0) - saving(a, currencies.size > 0));
}

export function NotFollowedList({ data, now }: { data: Discovered; now: Date }) {
  const [params, setParams] = useSearchParams();
  const { reports, scans, notFollowed } = data;
  const currencies = useMemo(() => new Map(reports.filter((r) => r.totals.cost).map((r) => [r.cluster, r.pricing?.currency])), [reports]);
  const rows = useMemo(() => sorted(notFollowed, currencies), [notFollowed, currencies]);
  const search = params.get('search')?.trim() ?? '';
  const namespace = params.get('namespace') ?? undefined;
  const show: DiscoveryView = DISCOVERY_VIEWS.find((v) => v.value === params.get('show'))?.value ?? 'all';
  const matching = useMemo(() => filterRows(rows, show, search).filter((r) => !namespace || r.workload.namespace === namespace), [rows, show, search, namespace]);
  const namespaces = [...new Set([...rows.map((r) => r.workload.namespace), ...(namespace ? [namespace] : [])])].sort();
  const set = (change: Record<string, string | undefined>) => setParams((current) => withParams(current, change), { replace: true });
  const clear = () => set({ search: undefined, namespace: undefined, show: undefined });
  const filtered = search !== '' || namespace !== undefined || show !== 'all';
  return (
    <>
      {rows.length > 0 && (
        <FilterBar onClear={filtered ? clear : undefined} result={filtered ? `${formatCount(matching.length)} of ${pluralCount(rows.length, 'workload')}` : undefined}>
          <SearchField label="Search workloads" value={search} onChange={(value) => set({ search: value })} />
          <FilterSelect label="Namespace" all="All namespaces" value={namespace} options={namespaces.map((n) => ({ value: n, label: `${n} (${formatCount(rows.filter((r) => r.workload.namespace === n).length)})` }))} onChange={(value) => set({ namespace: value })} />
          <FilterSelect
            label="Show"
            all="Everything found"
            value={show === 'all' ? undefined : show}
            options={DISCOVERY_VIEWS.filter((v) => v.value !== 'all')
              .map((v) => ({ value: v.value, label: v.label, count: rows.filter(v.matches).length }))
              .filter((v) => v.count > 0 || v.value === show)
              .map((v) => ({ value: v.value, label: `${v.label} (${formatCount(v.count)})` }))}
            onChange={(value) => set({ show: value })}
          />
        </FilterBar>
      )}
      <Panel flush className="overflow-hidden">
        {matching.length > 0 ? (
          <NotFollowedTable key={params.toString()} rows={matching} currencies={currencies} showCluster={scans.length > 1} />
        ) : rows.length > 0 ? (
          <State
            kind="noMatch"
            title="No workload matches"
            action={
              <Button variant="outline" onClick={clear}>
                Clear filters
              </Button>
            }
          >
            {pluralCount(rows.length, 'workload')} {rows.length === 1 ? 'is' : 'are'} hidden by the filters.
          </State>
        ) : (
          <State kind="empty" title="Nothing is left to follow">
            Sartor follows every workload that the scans could analyze. What they couldn&apos;t is under Left out.
          </State>
        )}
      </Panel>
      <ScanPanel reports={reports} scans={scans} now={now} />
      {reports.map(
        (report) =>
          report.gpu && (
            <div key={report.cluster} className="grid min-w-0 gap-4">
              <GPUSummary report={report.gpu} cluster={report.cluster} comparable={report.totals.cost !== undefined} />
              <GPUTables report={report.gpu} />
            </div>
          ),
      )}
    </>
  );
}

/** What runs in the clusters without a Tailoring or a policy that applies to it. */
export default function NotFollowed() {
  return (
    <DiscoveryPage
      actions={<FollowAction />}
      sentence={({ notFollowed }) => (notFollowed.length === 0 ? 'The scans found nothing that Sartor doesn’t follow.' : `The scans found ${pluralCount(notFollowed.length, 'workload')} that Sartor doesn’t follow. It never changes ${notFollowed.length === 1 ? 'it' : 'them'} until someone chooses ${notFollowed.length === 1 ? 'it' : 'them'}.`)}
    >
      {(data, now) => <NotFollowedList data={data} now={now} />}
    </DiscoveryPage>
  );
}
