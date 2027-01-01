import { Fragment, type ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { AlertTriangle, ArrowDown, ArrowUp, ChevronRight, ExternalLink } from 'lucide-react';
import type { Tailoring, WorkloadSavingsRow } from '@/lib/api';
import { clusterLabel } from '@/lib/analytics';
import { changeTone, DASH, formatAmount, formatChangePercent, formatSignedAmount, requestChangePercent, TONE_TEXT } from '@/lib/format';
import { useServer } from '@/lib/server';
import { autoscalerOverview } from '@/lib/scaling';
import { formatMoney } from '@/lib/pricing';
import { averagePods, averagePodsText, formatRunningTime, replicasOrTime } from '@/lib/runningTime';
import { cn } from '@/lib/utils';
import { workloadQuery } from '@/lib/v2/queries';
import type { SortOrder } from '@/lib/workloadQuery';
import { conflictCountLabel, excludedReasonText, netChange, workloadRowKey } from '@/lib/workloadDisplay';
import { AutoscalerKindBadges } from '../AutoscalerIndicator';
import { Eyebrow, Pill, Skeleton } from '../ops';
import { Scroller } from '../Scroller';
import { TailoringLink } from '../TailoringLink';

interface Column {
  label: string;
  sort?: string;
  align?: 'right';
  title?: string;
  className?: string;
}

const columns = (showClusters: boolean, priced: boolean): Column[] => [
  { label: 'Workload', sort: 'workloadName', className: 'min-w-[12rem]' },
  showClusters ? { label: 'Cluster / NS', sort: 'cluster' } : { label: 'Namespace', sort: 'workloadNamespace' },
  { label: 'Kind', sort: 'workloadKind' },
  { label: 'Replicas', sort: 'replicas', align: 'right' },
  { label: 'Scalers' },
  { label: 'CPU cores', sort: 'cpu.totalRequestedCores', align: 'right', title: 'Requested → recommended over all replicas' },
  { label: 'Δ CPU', sort: 'cpu.netPercent', align: 'right', title: 'Change of the CPU request' },
  { label: 'Mem GiB', sort: 'memory.totalRequestedGiB', align: 'right', title: 'Requested → recommended over all replicas' },
  { label: 'Δ Mem', sort: 'memory.netPercent', align: 'right', title: 'Change of the memory request' },
  { label: 'Δ cores', sort: 'cpu.netCores', align: 'right', title: 'Cores added (+) or freed (−) over all replicas' },
  ...(priced ? [{ label: 'A month', sort: 'cost.netPerMonth', align: 'right' as const, title: 'What is possible in a month: the price of the requests freed minus those added' }] : []),
];

function SortHeader({ column, sort, order, onSort }: { column: Column; sort: string; order: SortOrder; onSort: (sort: string) => void }) {
  const active = column.sort === sort;
  const base = cn(
    'h-9 whitespace-nowrap border-b border-border bg-panel px-3 text-xs font-medium text-muted-foreground',
    column.align === 'right' ? 'text-right' : 'text-left',
    column.className,
  );
  if (!column.sort) {
    return (
      <th scope="col" className={base} title={column.title}>
        {column.label}
      </th>
    );
  }
  const Icon = order === 'asc' ? ArrowUp : ArrowDown;
  return (
    <th scope="col" className={base} aria-sort={active ? (order === 'asc' ? 'ascending' : 'descending') : 'none'} title={column.title}>
      <button
        type="button"
        onClick={() => onSort(column.sort!)}
        className={cn('inline-flex items-center gap-1 hover:text-foreground', active && 'text-foreground', column.align === 'right' && 'flex-row-reverse')}
      >
        {column.label}
        <Icon className={cn('h-3 w-3', !active && 'invisible')} aria-hidden />
      </button>
    </th>
  );
}

function Pair({ from, to }: { from: number | null | undefined; to: number | null | undefined }) {
  return (
    <span className="whitespace-nowrap font-mono tabular-nums">
      <span className="text-muted-foreground">{formatAmount(from)}</span>
      <span className="px-1 text-muted-foreground">→</span>
      <span className="text-foreground">{formatAmount(to)}</span>
    </span>
  );
}

function Change({ netPercent }: { netPercent: number | null | undefined }) {
  const change = requestChangePercent(netPercent);
  return <span className={cn('whitespace-nowrap font-mono tabular-nums', TONE_TEXT[changeTone(change)])}>{formatChangePercent(change)}</span>;
}

function directionBar(row: WorkloadSavingsRow): string {
  switch (row.direction) {
    case 'over':
      return 'bg-good';
    case 'under':
      return 'bg-warn';
    case 'mixed':
      return 'bg-info';
    default:
      return 'bg-transparent';
  }
}

function workloadName(row: WorkloadSavingsRow): string {
  return row.workloadName || row.tailoring || DASH;
}

function DetailBlock({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div className="min-w-0 rounded-md border border-border bg-background/60 p-3">
      <Eyebrow className="mb-2">{title}</Eyebrow>
      {children}
    </div>
  );
}

function DetailRow({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex items-baseline justify-between gap-3 py-0.5 text-xs">
      <span className="shrink-0 text-muted-foreground">{label}</span>
      <span className="min-w-0 truncate text-right">{children}</span>
    </div>
  );
}

function AutoscalerDetail({ row }: { row: WorkloadSavingsRow }) {
  const query = useQuery({ ...workloadQuery(row.ref), staleTime: 5 * 60 * 1000, retry: false });
  const { autoscalerDetails: autoscalers, scaling } = query.data ?? {};
  const overview = query.data && autoscalerOverview({ autoscalers, scaling } as Partial<Tailoring['status']>);
  return (
    <DetailBlock title="Autoscalers">
      {row.autoscalerKinds.length === 0 ? (
        <p className="text-xs text-muted-foreground">No autoscaler targets this workload.</p>
      ) : (
        <div className="flex flex-wrap gap-1">
          <AutoscalerKindBadges kinds={row.autoscalerKinds} />
        </div>
      )}
      {overview && overview.names.length > 0 && <p className="mt-2 break-all font-mono text-xs text-muted-foreground">{overview.names.join(', ')}</p>}
      {row.convertible && <p className="mt-2 text-xs text-muted-foreground">A scaling target can be converted; open the workload for details.</p>}
      {row.autoscalerConflicts > 0 && (
        <div className="mt-2 space-y-1 text-xs text-warn">
          {query.isLoading && <Skeleton className="h-4" />}
          {overview && overview.conflicts.length > 0 ? (
            overview.conflicts.map((c, i) => (
              <p key={i} className="flex gap-1.5">
                <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" /> {c}
              </p>
            ))
          ) : (
            !query.isLoading && (
              <p className="flex gap-1.5">
                <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" /> {conflictCountLabel(row.autoscalerConflicts)}
              </p>
            )
          )}
        </div>
      )}
      {!!query.error && <p className="mt-2 text-xs text-muted-foreground">Could not load the details.</p>}
    </DetailBlock>
  );
}

function WorkloadDetail({ row, currency }: { row: WorkloadSavingsRow; currency?: string }) {
  const allPods = row.podSecondsPerDay === undefined ? 'All replicas' : 'On average';
  return (
    <div className="grid gap-3 px-4 py-3 md:grid-cols-2 xl:grid-cols-4">
      <DetailBlock title="CPU per pod">
        {row.cpu ? (
          <>
            <DetailRow label="Current → recommended">
              <Pair from={row.cpu.currentPerPodCores} to={row.cpu.recommendedPerPodCores} /> cores
            </DetailRow>
            <DetailRow label={allPods}>
              <Pair from={row.cpu.totalRequestedCores} to={row.cpu.totalRecommendedCores} /> cores
            </DetailRow>
            <DetailRow label="Freed · added">
              <span className="font-mono tabular-nums">
                {formatAmount(row.cpu.reclaimableCores)} · {formatAmount(row.cpu.increaseCores)}
              </span>
            </DetailRow>
          </>
        ) : (
          <p className="text-xs text-muted-foreground">{DASH}</p>
        )}
      </DetailBlock>
      <DetailBlock title="Memory per pod">
        {row.memory ? (
          <>
            <DetailRow label="Current → recommended">
              <Pair from={row.memory.currentPerPodGiB} to={row.memory.recommendedPerPodGiB} /> GiB
            </DetailRow>
            <DetailRow label={allPods}>
              <Pair from={row.memory.totalRequestedGiB} to={row.memory.totalRecommendedGiB} /> GiB
            </DetailRow>
            <DetailRow label="Freed · added">
              <span className="font-mono tabular-nums">
                {formatAmount(row.memory.reclaimableGiB)} · {formatAmount(row.memory.increaseGiB)}
              </span>
            </DetailRow>
          </>
        ) : (
          <p className="text-xs text-muted-foreground">{DASH}</p>
        )}
      </DetailBlock>
      <AutoscalerDetail row={row} />
      <DetailBlock title="Workload">
        <DetailRow label="Name">
          <span className="font-mono" title={`${row.namespace}/${row.tailoring}`}>{row.namespace || DASH}/{row.tailoring || DASH}</span>
        </DetailRow>
        <DetailRow label="Workload">
          <span className="font-mono" title={`${row.workloadKind} ${row.workloadNamespace}/${row.workloadName}`}>
            {row.workloadKind || DASH} {row.workloadNamespace || DASH}/{row.workloadName || DASH}
          </span>
        </DetailRow>
        {row.podSecondsPerDay !== undefined && (
          <>
            <DetailRow label="Running time / day">
              <span className="font-mono tabular-nums">{formatRunningTime(row.podSecondsPerDay)}</span>
            </DetailRow>
            <DetailRow label="Pods on average">
              <span className="font-mono tabular-nums" title={averagePodsText(row.podSecondsPerDay)}>
                {formatAmount(averagePods(row.podSecondsPerDay))}
              </span>
            </DetailRow>
          </>
        )}
        <DetailRow label="In totals">
          {row.included ? <span className="text-good">Included</span> : <span className="text-warn">{excludedReasonText(row)}</span>}
        </DetailRow>
        {row.cost && (
          <DetailRow label="Net savings / month">
            <span className={cn('font-mono tabular-nums', TONE_TEXT[changeTone(-row.cost.netPerMonth)])}>{formatMoney(row.cost.netPerMonth, currency)}</span>
          </DetailRow>
        )}
        {row.namespace && row.tailoring && (
          <TailoringLink of={row} className="mt-2 inline-flex items-center gap-1 text-xs text-primary hover:underline">
            Open the workload <ExternalLink className="h-3 w-3" />
          </TailoringLink>
        )}
      </DetailBlock>
    </div>
  );
}

export interface WorkloadTableProps {
  /** Of the cost figures; undefined when the price source reports none. */
  currency?: string;
  rows: WorkloadSavingsRow[];
  sort: string;
  order: SortOrder;
  onSort: (sort: string) => void;
  expanded: Set<string>;
  onToggle: (key: string) => void;
  /** Rows of the previous view are shown while the next page loads. */
  stale?: boolean;
}

/** The workload rows of the current page; rows expand to per-pod sizing, autoscalers and conflicts. */
export function WorkloadTable({ rows, sort, order, onSort, expanded, onToggle, stale, currency }: WorkloadTableProps) {
  const { showClusters } = useServer();
  const priced = rows.some((r) => r.cost);
  const shown = columns(showClusters, priced);
  const span = shown.length + 1;
  return (
    <Scroller>
    <table className={cn('w-full border-separate border-spacing-0 text-13 transition-opacity', stale && 'opacity-60')} aria-busy={stale || undefined}>
      <thead>
        <tr>
          <th scope="col" className="w-1 border-b border-border bg-panel p-0">
            <span className="sr-only">Direction</span>
          </th>
          {shown.map((c) => (
            <SortHeader key={c.label} column={c} sort={sort} order={order} onSort={onSort} />
          ))}
        </tr>
      </thead>
      <tbody>
        {rows.map((row, i) => {
          const key = workloadRowKey(row, i);
          const open = expanded.has(key);
          const name = workloadName(row);
          const ns = row.workloadNamespace || row.namespace;
          const replicas = replicasOrTime({ ...row, kind: row.workloadKind });
          const cell = 'border-b border-border/70 px-3 py-1.5 align-middle';
          return (
            <Fragment key={key}>
              <tr className={cn('group hover:bg-muted/50', open && 'bg-muted/40', !row.included && 'text-muted-foreground')}>
                <td className={cn('w-1 border-b border-border/70 p-0')}>
                  <span aria-hidden className={cn('block h-8 w-[3px]', directionBar(row))} />
                </td>
                <td className={cn(cell, 'max-w-[18rem]')}>
                  <div className="flex min-w-0 items-center gap-1.5">
                    <button
                      type="button"
                      aria-expanded={open}
                      aria-label={`${open ? 'Collapse' : 'Expand'} ${name}`}
                      onClick={() => onToggle(key)}
                      className="grid h-5 w-5 shrink-0 place-items-center rounded text-muted-foreground hover:bg-accent hover:text-foreground"
                    >
                      <ChevronRight className={cn('h-3.5 w-3.5 transition-transform', open && 'rotate-90')} />
                    </button>
                    {row.namespace && row.tailoring ? (
                      <TailoringLink of={row} title={`Tailoring ${row.namespace}/${row.tailoring}`} className="truncate font-medium text-foreground hover:text-primary hover:underline">
                        {name}
                      </TailoringLink>
                    ) : (
                      <span className="truncate font-medium">{name}</span>
                    )}
                    {row.autoscalerConflicts > 0 && (
                      <span role="img" aria-label={conflictCountLabel(row.autoscalerConflicts)} title={conflictCountLabel(row.autoscalerConflicts)} className="shrink-0 text-warn">
                        <AlertTriangle className="h-3.5 w-3.5" />
                      </span>
                    )}
                  </div>
                </td>
                <td className={cn(cell, 'max-w-[13rem]')}>
                  <span className="block truncate whitespace-nowrap font-mono text-xs text-muted-foreground" title={showClusters ? `${clusterLabel(row.cluster)} / ${ns || DASH}` : ns}>
                    {showClusters && (
                      <>
                        {clusterLabel(row.cluster)} <span className="text-muted-foreground">/</span>{' '}
                      </>
                    )}
                    {ns || DASH}
                  </span>
                </td>
                <td className={cn(cell, 'whitespace-nowrap text-xs text-muted-foreground')}>{row.workloadKind || DASH}</td>
                <td className={cn(cell, 'whitespace-nowrap text-right font-mono tabular-nums')} title={replicas.title}>
                  {replicas.text}
                </td>
                <td className={cn(cell, 'whitespace-nowrap')}>
                  <div className="flex gap-1">{row.autoscalerKinds.length > 0 ? <AutoscalerKindBadges kinds={row.autoscalerKinds} /> : <span className="text-muted-foreground">{DASH}</span>}</div>
                </td>
                {row.included ? (
                  <>
                    <td className={cn(cell, 'text-right')}>
                      <Pair from={row.cpu?.totalRequestedCores} to={row.cpu?.totalRecommendedCores} />
                    </td>
                    <td className={cn(cell, 'text-right')}>
                      <Change netPercent={row.cpu?.netPercent} />
                    </td>
                    <td className={cn(cell, 'text-right')}>
                      <Pair from={row.memory?.totalRequestedGiB} to={row.memory?.totalRecommendedGiB} />
                    </td>
                    <td className={cn(cell, 'text-right')}>
                      <Change netPercent={row.memory?.netPercent} />
                    </td>
                    <td className={cn(cell, 'whitespace-nowrap text-right font-mono font-medium tabular-nums', TONE_TEXT[changeTone(netChange(row.cpu?.netCores))])}>
                      {formatSignedAmount(netChange(row.cpu?.netCores))}
                    </td>
                    {priced && (
                      <td className={cn(cell, 'whitespace-nowrap text-right font-mono font-medium tabular-nums', row.cost && TONE_TEXT[changeTone(-row.cost.netPerMonth)])}>
                        {row.cost ? formatMoney(row.cost.netPerMonth, currency) : DASH}
                      </td>
                    )}
                  </>
                ) : (
                  <td colSpan={priced ? 6 : 5} className={cn(cell, 'text-right')}>
                    <Pill tone="neutral" title="Left out of the totals">
                      {row.excludedReason ? `Excluded · ${excludedReasonText(row)}` : 'Excluded'}
                    </Pill>
                  </td>
                )}
              </tr>
              {open && (
                <tr className="bg-muted/30">
                  <td colSpan={span} className="border-b border-border p-0">
                    <WorkloadDetail row={row} currency={currency} />
                  </td>
                </tr>
              )}
            </Fragment>
          );
        })}
      </tbody>
    </table>
    </Scroller>
  );
}
