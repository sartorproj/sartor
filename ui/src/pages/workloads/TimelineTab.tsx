import { memo, useEffect, useMemo, useState } from 'react';
import { useInfiniteQuery, useQueries, useQuery } from '@tanstack/react-query';
import { Link, useSearchParams } from 'react-router';
import type { TimelineSource } from '@/areas/types';
import { ChangeHistoryCard } from '@/components/detail/ChangeHistoryCard';
import { WarningList } from '@/components/detail/primitives';
import { errorMessage, usageQueryOptions } from '@/components/detail/usageQueries';
import { FilterBar } from '@/components/FilterBar';
import { Panel } from '@/components/Page';
import { State } from '@/components/State';
import { EventList, Timeline, type TimelineChart } from '@/components/Timeline';
import { Button } from '@/components/ui/button';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import { isInCluster } from '@/lib/applying';
import type { Tailoring, UsageSeries } from '@/lib/api';
import { changeHistory } from '@/lib/changeHistory';
import { waitText } from '@/lib/changePhase';
import { blocksOf } from '@/lib/effective';
import { gitOpsView, NO_OWNER } from '@/lib/gitops';
import { withClusters, workloadPath, type WorkloadRef } from '@/lib/paths';
import { safetyWarnings } from '@/lib/provisioning';
import type { Resource } from '@/lib/resourceUnits';
import { isJobKind } from '@/lib/runningTime';
import { useSelectedClusters, useServer } from '@/lib/server';
import { statusWarnings } from '@/lib/statusWarnings';
import type { SummaryWarning } from '@/lib/tailoringDetail';
import { eventTime, type TimelineRow } from '@/lib/timeline';
import { changeRecord } from '@/lib/v2/adapters';
import type { Schemas } from '@/lib/v2/client';
import { changesQuery, effectiveSettingsQuery, recentChangesQuery, waitingChangesQuery } from '@/lib/v2/queries';
import { changesRow, DEFAULT_PERIOD, limitSteps, memoryRow, PERIODS, planSources, scalingRow, sourceQuery, sourceRow, usageChart, type PlannedSource } from './timelineRows';
import type { WorkloadView } from './view';

const MINUTE = 60_000;
const EVENTS = 12;
const NO_TARGET: WorkloadRef = { cluster: '', namespace: '', kind: '', name: '' };

/** The end of the time shown, which moves on. */
function useMinute(): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), MINUTE);
    return () => clearInterval(timer);
  }, []);
  return now;
}

/** What somebody should know before reading on. The tab Sizing has all warnings about the numbers. */
function warningsOf({ tailoring, signals }: WorkloadView): SummaryWarning[] {
  const gitOps = gitOpsView(tailoring.status.gitOps)?.warnings.filter((w) => w.reason !== NO_OWNER) ?? [];
  const { prWarning } = tailoring.status;
  return [
    // First, because somebody may merge it now.
    ...(prWarning ? [{ key: 'pull-request', title: 'Check the open pull request before you merge it', detail: `: ${prWarning}`, severe: false }] : []),
    ...statusWarnings(tailoring),
    ...safetyWarnings(signals).filter((w) => w.severe),
    ...gitOps.map((w, i) => ({ key: `git-${w.reason}-${i}`, title: w.title, detail: w.message ? `: ${w.message}` : '', severe: false })),
  ];
}

/** Says when Sartor makes no change, or waits with one. The tab Settings has the reasons and what helps. */
function Writes({ workload, address }: { workload: WorkloadRef; address: WorkloadRef }) {
  const [selected] = useSelectedClusters();
  const { data } = useQuery(effectiveSettingsQuery(workload));
  const { data: waiting = [] } = useQuery(waitingChangesQuery(workload));
  if (!data || (data.writes.enabled && waiting.length === 0)) return null;
  const { enabled, blockedBy } = data.writes;
  const [first] = blocksOf(blockedBy, !!data.tailoring);
  const [change] = waiting;
  const inCluster = change ? isInCluster(change) : data.writes.applyWith === 'agent';
  const why = enabled ? change.waitingFor && waitText(change.waitingFor) : first && (first.why || first.message);
  return (
    <Panel flush>
      <State
        kind={enabled ? 'partial' : 'off'}
        title={enabled ? (inCluster ? 'A change waits' : 'A change waits for its pull request') : inCluster ? 'The agent applies no changes to this workload' : 'Sartor opens no pull requests for this workload'}
        action={
          <Button asChild variant="outline" size="sm">
            <Link to={withClusters(workloadPath(address, 'settings'), selected)}>{!enabled ? 'Reasons and what helps' : inCluster ? 'Changes without Git' : 'Pull requests'}</Link>
          </Button>
        }
      >
        {why}
      </State>
    </Panel>
  );
}

function Pick<T extends string>({ label, value, options, onChange }: { label: string; value: T; options: ReadonlyArray<{ value: T; label: string }>; onChange: (value: T) => void }) {
  return (
    <Select value={value} onValueChange={(v) => onChange(v as T)}>
      <SelectTrigger aria-label={label} className="w-auto min-w-28 max-w-60 gap-2 [&>span]:truncate">
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {options.map((o) => (
          <SelectItem key={o.value} value={o.value}>
            {o.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

const RESOURCES = [
  { value: 'memory', label: 'Memory' },
  { value: 'cpu', label: 'CPU' },
] as const satisfies ReadonlyArray<{ value: Resource; label: string }>;

/** Not drawn again when only the filters around them change: there can be thousands of events. */
const Drawing = memo(Timeline);
const Entries = memo(EventList);

/** The rows of other areas. One that fails or isn't set up says so, and changes nothing for the others. */
function useAreaRows(plan: PlannedSource[], workload: WorkloadRef, hours: number): TimelineRow[] {
  const results = useQueries({ queries: plan.map((p) => sourceQuery(p, workload, hours)) });
  // What `useQueries` returns is another array each time.
  const key = results.map((r) => `${r.dataUpdatedAt}/${r.errorUpdatedAt}/${r.status}`).join();
  // eslint-disable-next-line react-hooks/exhaustive-deps
  return useMemo(() => plan.map((p, i) => sourceRow(p, results[i])), [plan, key]);
}

function useChart({ data, changes, resource, container, several, current, analyzedAt }: { data?: UsageSeries; changes?: Schemas['Change'][]; resource: Resource; container?: string; several: boolean; current?: number; analyzedAt?: string }): TimelineChart | undefined {
  return useMemo(
    () => (container === undefined ? undefined : usageChart({ data, resource, container: several ? container || '(unnamed)' : undefined, limit: limitSteps(changes ?? [], container, resource, current, analyzedAt) })),
    [data, changes, resource, container, several, current, analyzedAt],
  );
}

/** What happened to the workload, on the same axis as its usage. Works without a `view`, for workloads that Sartor doesn't follow. */
export function TimelineTab({ workload, address, view, sources }: { workload: WorkloadRef; /** As it is in the address of the page. */ address: WorkloadRef; view?: WorkloadView; sources: TimelineSource[] }) {
  const server = useServer();
  const [params, setParams] = useSearchParams();
  const now = useMinute();
  const [kind, setKind] = useState('all');

  const period = PERIODS.find((p) => p.value === params.get('period')) ?? DEFAULT_PERIOD;
  const resource = RESOURCES.find((r) => r.value === params.get('resource'))?.value ?? 'memory';
  const names = view?.containers.map((c) => c.name) ?? [];
  const container = names.includes(params.get('container') ?? '') ? params.get('container')! : names[0];
  const set = (key: string, value: string, usual: string) =>
    setParams(
      (current) => {
        const next = new URLSearchParams(current);
        if (value === usual) next.delete(key);
        else next.set(key, value);
        return next;
      },
      { replace: true },
    );

  const recent = useQuery(recentChangesQuery(address));
  const history = useInfiniteQuery(changesQuery(address));
  const measured = container !== undefined;
  const usage = useQuery({ ...usageQueryOptions(view?.target ?? NO_TARGET, container ?? '', resource, 'max', `${period.hours}h`), enabled: measured && !!view });
  const plan = useMemo(() => planSources(sources, server), [sources, server]);
  const areaRows = useAreaRows(plan, workload, period.hours);

  const jobs = isJobKind(workload.kind);
  const signals = view?.signals;
  const rows = useMemo(
    () => [
      ...areaRows,
      changesRow({ changes: recent.data?.items, more: recent.data?.more, error: recent.error }),
      // The pods of jobs come and go with every run.
      ...(measured && !jobs ? [scalingRow({ data: usage.data, error: usage.error })] : []),
      ...(signals && signals.length > 0 ? [memoryRow(signals)] : []),
    ],
    [areaRows, recent.data, recent.error, usage.data, usage.error, measured, jobs, signals],
  );
  const sized = view?.containers.find((c) => c.name === container);
  const current = sized?.current[resource === 'cpu' ? 'cpuLimit' : 'memoryLimit'];
  const analyzedAt = view?.tailoring.status.lastAnalysis?.timestamp;
  const several = names.length > 1;
  const chart = useChart({ data: usage.data, changes: recent.data?.items, resource, container, several, current, analyzedAt });

  const to = now;
  const from = to - period.hours * 60 * MINUTE;
  const listed = useMemo(() => (kind === 'all' ? rows : rows.filter((r) => r.id === kind)), [rows, kind]);
  const warnings = view ? warningsOf(view) : [];
  const records = history.data?.pages.flatMap((page) => page.items).map(changeRecord) ?? [];
  const changes = changeHistory({ ...view?.tailoring, status: { changes: records } as unknown as Tailoring['status'] });
  const name = `${workload.name}${workload.component ? `/${workload.component}` : ''}`;

  return (
    <>
      {warnings.length > 0 && (
        <Panel id="attention" title="Needs attention">
          <WarningList warnings={warnings} className="text-13" />
        </Panel>
      )}
      <Writes workload={view?.target ?? address} address={address} />
      <FilterBar>
        <Pick label="Time" value={period.value} options={PERIODS} onChange={(v) => set('period', v, DEFAULT_PERIOD.value)} />
        {measured && <Pick label="Resource" value={resource} options={RESOURCES} onChange={(v) => set('resource', v, 'memory')} />}
        {several && <Pick label="Container" value={container} options={names.filter(Boolean).map((n) => ({ value: n, label: n }))} onChange={(v) => set('container', v, names[0])} />}
      </FilterBar>
      <Panel title="Timeline" note={`${eventTime(from)} to ${eventTime(to)}`} flush>
        {measured && !!usage.error && !usage.data && (
          <State
            kind="away"
            title="The usage can't be read"
            action={
              <Button variant="outline" size="sm" onClick={() => usage.refetch()}>
                Try again
              </Button>
            }
          >
            {errorMessage(usage.error)}
          </State>
        )}
        {usage.data?.points.length === 0 && (
          <State kind="notRecorded" title={`No ${resource === 'cpu' ? 'CPU' : 'memory'} samples in this time`}>
            {usage.data.reason}
          </State>
        )}
        <Drawing label={`Timeline of ${name}`} from={from} to={to} rows={rows} chart={usage.error && !usage.data ? undefined : chart} />
      </Panel>
      <Panel title="Events" note="Newest first" flush>
        <div className="px-4 pb-3">
          <Pick label="Kind of event" value={kind} options={[{ value: 'all', label: 'All events' }, ...rows.filter((r) => r.state === undefined).map((r) => ({ value: r.id, label: r.label }))]} onChange={setKind} />
        </div>
        <Entries key={`${kind}/${period.value}`} from={from} to={to} rows={listed} limit={EVENTS} />
      </Panel>
      {(changes.length > 0 || !!history.error) && (
        <ChangeHistoryCard
          changes={changes}
          kept={server.info?.database === 'ready' ? 'Changes of the last 400 days are kept.' : 'The last 10 are kept.'}
          onMore={history.hasNextPage ? () => history.fetchNextPage() : undefined}
          loadingMore={history.isFetchingNextPage}
          error={history.error ? errorMessage(history.error) : undefined}
        />
      )}
    </>
  );
}
