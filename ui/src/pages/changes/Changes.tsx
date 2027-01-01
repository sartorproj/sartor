import { useState } from 'react';
import { useInfiniteQuery } from '@tanstack/react-query';
import { ExternalLink } from 'lucide-react';
import { Link, useNavigate, useSearchParams } from 'react-router';
import { PhasePill } from '@/components/changes/PhasePill';
import { Choice } from '@/components/Choice';
import { DataTable, type TableColumn } from '@/components/DataTable';
import { errorMessage } from '@/components/detail/usageQueries';
import { FilterBar } from '@/components/FilterBar';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import type { Tailoring } from '@/lib/api';
import { isInCluster, liveText } from '@/lib/applying';
import { approvalState, isPullRequest, keepsApprovals } from '@/lib/approval';
import { changeHistory, triggerSummary, type ChangeView } from '@/lib/changeHistory';
import { CHANGE_AGES, CHANGE_FILTERS, changePhase, phaseCounts, sinceDay, waitLabel } from '@/lib/changePhase';
import { formatCount, pluralCount } from '@/lib/format';
import { withClusters, workloadPath } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';
import { usePendingApprovals } from '@/lib/usePendingApprovals';
import { changeRecord } from '@/lib/v2/adapters';
import { isFinal, isUnavailable, type Schemas } from '@/lib/v2/client';
import { allChangesQuery } from '@/lib/v2/queries';

type ChangeRow = Schemas['Change'] & { view: ChangeView; workloadName: string; cluster: string; phaseLabel: string };

const rowOf = (c: Schemas['Change']): ChangeRow => ({
  ...c,
  view: changeHistory({ status: { changes: [changeRecord(c)] } } as unknown as Pick<Tailoring, 'status'>)[0],
  workloadName: `${c.workload.namespace}/${c.workload.name}`,
  cluster: c.workload.cluster,
  phaseLabel: changePhase(c.phase, isInCluster(c)).label,
});

const matches = (c: ChangeRow, words: string) =>
  [c.workloadName, c.workload.kind, c.workload.component, c.cluster, c.phaseLabel, c.view.title, c.view.total, c.view.trigger && triggerSummary(c.view.trigger)].some((text) =>
    text?.toString().toLowerCase().includes(words),
  );

const detailPath = (c: Schemas['Change']) => `/changes/${encodeURIComponent(c.id)}`;

function useColumns(): TableColumn<ChangeRow>[] {
  const { showClusters } = useServer();
  const [selected] = useSelectedClusters();
  return [
    {
      key: 'workloadName',
      label: 'Workload',
      sortable: true,
      render: (c) => (
        <div className="max-w-40 sm:max-w-72">
          <Link to={withClusters(workloadPath(c.workload), selected)} onClick={(e) => e.stopPropagation()} className="block truncate font-medium text-foreground hover:underline" title={c.workloadName}>
            {c.workloadName}
          </Link>
          <div className="truncate text-xs text-muted-foreground">{[c.workload.kind, c.workload.component].filter(Boolean).join(' · ')}</div>
        </div>
      ),
    },
    {
      key: 'phaseLabel',
      label: 'State',
      sortable: true,
      render: (c) => (
        <div className="flex max-w-80 flex-col items-start gap-1">
          <PhasePill phase={c.phase} inCluster={isInCluster(c)} />
          {c.phase === 'applying' && liveText(c.applied) && <span className="text-xs text-muted-foreground">{liveText(c.applied)}</span>}
          {c.approval?.state === 'approved' && c.phase === 'proposed' && <Pill tone="good">{approvalState('approved').label}</Pill>}
          {c.waitingFor && (
            <span className="line-clamp-2 min-w-28 text-xs text-muted-foreground [overflow-wrap:anywhere]" title={c.waitingFor.message}>
              {waitLabel(c.waitingFor.code) ?? c.waitingFor.message}
            </span>
          )}
        </div>
      ),
    },
    ...(showClusters
      ? [
          {
            key: 'cluster',
            label: 'Cluster',
            sortable: true,
            className: 'hidden md:table-cell',
            render: (c: ChangeRow) => (
              <span className="block max-w-48 truncate text-muted-foreground" title={c.cluster}>
                {c.cluster}
              </span>
            ),
          },
        ]
      : []),
    {
      key: 'number',
      label: 'Pull request',
      sortable: true,
      render: (c) =>
        c.view.url ? (
          <a href={c.view.url} target="_blank" rel="noopener noreferrer" onClick={(e) => e.stopPropagation()} className="inline-flex items-center gap-1 whitespace-nowrap text-primary hover:underline">
            {c.view.title} <ExternalLink aria-hidden className="size-3" />
            <span className="sr-only"> (opens in a new tab)</span>
          </a>
        ) : (
          <span className="whitespace-nowrap text-muted-foreground">{isInCluster(c) || c.number !== undefined ? c.view.title : c.approval && !isPullRequest(c.approval) ? c.approval.applyWith : c.phase === 'withdrawn' || c.phase === 'rejected' ? 'None' : 'None yet'}</span>
        ),
    },
    { key: 'total', label: 'What changes', className: 'hidden lg:table-cell', render: (c) => <span className="block min-w-48 text-muted-foreground">{c.view.total ?? (c.view.trigger ? triggerSummary(c.view.trigger) : 'See the details')}</span> },
    {
      key: 'createdAt',
      label: 'Created',
      sortable: true,
      render: (c) => (
        <Link
          to={detailPath(c)}
          onClick={(e) => e.stopPropagation()}
          className="whitespace-nowrap text-primary hover:underline"
          title={new Date(c.createdAt).toLocaleString()}
          aria-label={`Details of the change of ${c.workloadName}, created ${new Date(c.createdAt).toLocaleString()}`}
        >
          {new Date(c.createdAt).toLocaleDateString()}
        </Link>
      ),
    },
  ];
}

const STATES = CHANGE_FILTERS.map((f) => (f.value ? f : { ...f, label: 'Any state' }));

/** Asks the server, so it applies when the reader is done with typing. */
function NamespaceFilter({ value, onChange }: { value: string; onChange: (value: string) => void }) {
  const [typed, setTyped] = useState(value);
  const apply = () => typed.trim() !== value && onChange(typed.trim());
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault();
        apply();
      }}
      className="grid gap-1"
    >
      <label htmlFor="changes-namespace" className="text-13 font-medium">
        Namespace
      </label>
      <Input id="changes-namespace" value={typed} onChange={(e) => setTyped(e.target.value)} onBlur={apply} aria-describedby="changes-namespace-help" />
      <p id="changes-namespace-help" className="text-xs text-muted-foreground">
        The whole name, then Enter
      </p>
    </form>
  );
}

export default function Changes() {
  const navigate = useNavigate();
  const { info, signIn } = useServer();
  const pending = usePendingApprovals();
  const [selected] = useSelectedClusters();
  const [params, setParams] = useSearchParams();
  const namespace = params.get('namespace') ?? '';
  const search = params.get('q') ?? '';
  const filter = STATES.find((f) => f.value === (params.get('phase') ?? '')) ?? STATES[0];
  // Older servers refuse what they don't know.
  const states = STATES.filter((f) => f === filter || keepsApprovals(info, signIn) || !(f.approval || f.value === 'rejected'));
  const age = CHANGE_AGES.find((a) => a.value === (params.get('days') ?? '')) ?? CHANGE_AGES[0];
  const columns = useColumns();
  const { data, error, refetch, hasNextPage, fetchNextPage, isFetchingNextPage } = useInfiniteQuery(allChangesQuery({ clusters: selected, namespace, phases: filter.phases, approval: filter.approval, since: sinceDay(age.value) }));

  const set = (values: Record<string, string>, replace = false) =>
    setParams(
      (now) => {
        const next = new URLSearchParams(now);
        for (const [key, value] of Object.entries(values)) {
          if (value) next.set(key, value);
          else next.delete(key);
        }
        return next;
      },
      { replace },
    );

  const rows = data?.pages.flatMap((p) => p.items).filter((c) => (!filter.approval || filter.approval.some((state) => state === c.approval?.state)) && (!filter.phases || filter.phases.includes('all') || filter.phases.includes(c.phase))).map(rowOf);
  const words = search.trim().toLowerCase();
  const found = words ? rows?.filter((c) => matches(c, words)) : rows;
  const { total, phases } = data?.pages[0] ?? {};
  const filtered = !!filter.value || !!age.value || !!namespace || !!words;
  const counts = phases && phaseCounts(phases);
  const sentence = total ? `${pluralCount(total, 'change')}${counts ? `: ${counts}` : ''}.` : 'What Sartor changes, and what became of it.';
  const clear = () => set({ q: '', phase: '', days: '', namespace: '' });

  return (
    <Page title="Changes" sentence={sentence} clusters="switch">
      <FilterBar
        more={<NamespaceFilter key={namespace} value={namespace} onChange={(v) => set({ namespace: v })} />}
        moreActive={namespace ? 1 : 0}
        onClear={filtered ? clear : undefined}
        result={rows && `${formatCount(found!.length)} of ${pluralCount(total ?? rows.length, 'change')}`}
      >
        <Input type="search" aria-label="Search the loaded changes" placeholder="Search the loaded changes" value={search} onChange={(e) => set({ q: e.target.value }, true)} className="w-full sm:w-64" />
        <Choice label="State" value={filter.value} options={states} onChange={(v) => set({ phase: v })} />
        <Choice label="Created" value={age.value} options={CHANGE_AGES} onChange={(v) => set({ days: v })} />
      </FilterBar>
      {pending > 0 && filter.value !== 'approval' && (
        <p role="status" className="rounded-lg border border-warn/30 bg-warn/10 px-4 py-2.5 text-warn">
          {pluralCount(pending, 'change')} {pending === 1 ? 'waits' : 'wait'} for an approval.{' '}
          <Link to="/changes?phase=approval" className="underline underline-offset-2">
            Show {pending === 1 ? 'it' : 'them'}
          </Link>
        </p>
      )}
      {rows && !!error && !isUnavailable(error) && (
        <Panel flush>
          <State kind="away" title="The latest changes can't be loaded">
            {errorMessage(error)}
          </State>
        </Panel>
      )}
      {!found ? (
        <Panel flush>
          {error ? (
            <State
              kind={isUnavailable(error) ? 'outdated' : 'away'}
              title={isUnavailable(error) ? "This server can't list the changes of all workloads" : "The changes can't be loaded"}
              action={!isFinal(error) && <Button onClick={() => refetch()}>Try again</Button>}
            >
              {isUnavailable(error) ? 'It needs a newer version of Sartor. The page of each workload shows its own changes.' : errorMessage(error)}
            </State>
          ) : (
            <Loading what="the changes" />
          )}
        </Panel>
      ) : found.length === 0 ? (
        <Panel flush>
          {filtered || selected.length > 0 ? (
            <State kind="noMatch" title="No changes like this" action={filtered && <Button variant="outline" onClick={clear}>Clear filters</Button>}>
              {words && hasNextPage ? 'Only the loaded changes are searched. Load older ones below.' : 'Choose other changes, another time, namespace or cluster.'}
            </State>
          ) : (
            <State kind="empty" title="No changes yet">
              Changes appear here once Sartor has a recommendation that it writes to Git or that an agent applies.
            </State>
          )}
        </Panel>
      ) : (
        <DataTable data={found} columns={columns} searchable={false} onRowClick={(c) => navigate(detailPath(c))} />
      )}
      {rows && (
        <div className="flex flex-wrap items-center gap-3">
          {hasNextPage && (
            <Button variant="outline" disabled={isFetchingNextPage} onClick={() => fetchNextPage()}>
              {isFetchingNextPage ? 'Loading…' : 'Load older changes'}
            </Button>
          )}
          <p className="text-xs text-muted-foreground">{info?.database === 'none' ? 'Without a database only the last changes of each Tailoring are kept.' : 'Changes of the last 400 days are kept.'}</p>
        </div>
      )}
    </Page>
  );
}
