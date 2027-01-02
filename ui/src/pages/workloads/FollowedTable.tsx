import { Fragment, useState } from 'react';
import { ArrowDown, ArrowUp, ChevronRight, ExternalLink } from 'lucide-react';
import { Link, useSearchParams } from 'react-router';
import { FitGauge } from '@/components/workloads/FitGauge';
import { openWorkloadDrawer } from '@/components/workloads/workloadDrawerParams';
import { TailoringAutoscalers } from '@/components/AutoscalerIndicator';
import { GitOpsCell } from '@/components/GitOps';
import { Facts } from '@/components/Page';
import { AnalysisCell } from '@/components/TailoringAnalysis';
import { ConfidenceCell, SizingCell } from '@/components/TailoringSizing';
import { Pill, type PillTone } from '@/components/ops';
import { Button } from '@/components/ui/button';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { webUrl } from '@/lib/changeHistory';
import { listConfidence } from '@/lib/confidence';
import { changeTone, DASH, formatAmount, formatCount, pluralCount, TONE_TEXT } from '@/lib/format';
import { gitOpsView, summaryChangeLabel } from '@/lib/gitops';
import { withClusters } from '@/lib/paths';
import { formatMoney } from '@/lib/pricing';
import { useSelectedClusters, useServer } from '@/lib/server';
import { cn } from '@/lib/utils';
import { excludedReasonText } from '@/lib/workloadDisplay';
import type { SortOrder } from '@/lib/workloadQuery';
import { isAbsent } from '@/lib/workloadState';
import { NO_FIT_PROFILE } from './view';
import { rowsOf, type Amount, type FollowedRow, type Place, type Sort } from './followedRows';

const PAGE = 100;

const CHANGE_TONES: Record<string, PillTone> = { open: 'info', merged: 'good', closed: 'neutral' };

function Change({ of: { summary } }: { of: Place }) {
  if (!summary.prState && !summary.prNumber) return <span className="text-muted-foreground">{DASH}</span>;
  const url = webUrl(summary.prUrl);
  const label = summaryChangeLabel(summary);
  return (
    <span className="inline-flex items-center gap-2 whitespace-nowrap">
      {summary.prState && <Pill tone={Object.hasOwn(CHANGE_TONES, summary.prState) ? CHANGE_TONES[summary.prState] : 'neutral'}>{summary.prState}</Pill>}
      {!!summary.prNumber &&
        (url ? (
          <a href={url} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 text-link hover:underline">
            {label}
            <ExternalLink aria-hidden className="size-3" />
          </a>
        ) : (
          <span className="text-muted-foreground">{label}</span>
        ))}
    </span>
  );
}

function Requests({ amount, unit }: { amount: Amount | undefined; unit: string }) {
  if (!amount) return <span className="text-muted-foreground">{DASH}</span>;
  const { requested, recommended, used = 0 } = amount;
  return (
    <p className="flex min-w-0 flex-col items-end gap-1">
      <FitGauge used={used} requested={requested} recommended={recommended} className="hidden w-full max-w-28 md:block" />
      <span className="whitespace-nowrap tabular-nums text-xs">
        <span className="text-muted-foreground">{formatAmount(requested)}</span>
        <span aria-hidden className="px-1 text-muted-foreground">
          →
        </span>
        <span className="sr-only"> to </span>
        <span className={TONE_TEXT[changeTone(recommended - requested)]}>{formatAmount(recommended)}</span> {unit}
      </span>
    </p>
  );
}

function Saving({ perMonth, currency }: { perMonth: number | undefined; currency?: string }) {
  if (perMonth === undefined) return <span className="text-muted-foreground">{DASH}</span>;
  return <span className={cn('whitespace-nowrap tabular-nums', TONE_TEXT[changeTone(-perMonth)])}>{formatMoney(perMonth, currency)}</span>;
}

/** Everything about the workload in one cluster that the row has no column for. */
function PlaceDetails({ place, currency, alone }: { place: Place; currency?: string; /** The row has its name already. */ alone: boolean }) {
  const [selected] = useSelectedClusters();
  const { workload: w, summary: t, state, path } = place;
  const [row] = rowsOf([place]);
  const elsewhere = t.namespace !== w.namespace || t.name !== w.name;
  return (
    <section aria-label={`${w.name} in ${w.cluster}`} className="grid gap-3 border-t border-border px-4 py-3 first:border-t-0">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <Link to={withClusters(path, selected)} className="font-semibold text-link hover:underline">
          {alone ? 'Open the workload' : w.cluster}
        </Link>
        <Pill tone={state.tone}>{state.label}</Pill>
        {state.why && <span className="min-w-0 text-muted-foreground [overflow-wrap:anywhere]">{state.why}</span>}
      </div>
      <Facts
        facts={[
          { label: 'CPU, all replicas', value: <Requests amount={row.cpu} unit="cores" /> },
          { label: 'Memory, all replicas', value: <Requests amount={row.memory} unit="GiB" /> },
          ...(w.savings.included ? [] : [{ label: 'In the savings', value: `No. ${excludedReasonText({ excludedReason: w.savings.excludedReason ?? null, workloadKind: w.kind })}` }]),
          ...(row.perMonth === undefined ? [] : [{ label: 'Possible a month', value: <Saving perMonth={row.perMonth} currency={currency} /> }]),
          { label: 'Last change', value: <Change of={place} /> },
          { label: 'Last analysis', value: <AnalysisCell tailoring={t} /> },
          ...(isAbsent(w) ? [] : [{ label: 'Requests', value: <SizingCell tailoring={t} /> }]),
          ...(listConfidence(t) ? [{ label: 'Confidence', value: <ConfidenceCell tailoring={t} /> }] : []),
          { label: 'Autoscalers', value: <TailoringAutoscalers summary={t} /> },
          { label: 'Deployed by', value: <GitOpsCell view={gitOpsView(t.gitOps)} /> },
          { label: 'Followed by', value: t.managedBy === 'Policy' ? 'A policy' : `Tailoring${elsewhere ? ` ${t.namespace}/${t.name}` : ''}` },
          {
            label: 'Fit profile',
            value: t.fitProfile || (t.strategy ? `${t.strategy} strategy` : DASH),
            note: w.fitProfileFound === false ? NO_FIT_PROFILE : t.profileMatchesActive === false && t.recommendedStrategy ? `${t.recommendedStrategy} would fit better` : undefined,
          },
          { label: 'Containers', value: formatCount(t.containerCount) },
        ]}
      />
      {!!t.otherTailorings?.length && (
        <p className="text-warn [overflow-wrap:anywhere]">
          {pluralCount(t.otherTailorings.length, 'other Tailoring')} for the same workload: {t.otherTailorings.map((o) => `${o.namespace}/${o.name}`).join(', ')}
        </p>
      )}
    </section>
  );
}

function clustersText(places: Place[]): string {
  const names = places.map((p) => p.workload.cluster);
  return names.length > 3 ? `${formatCount(names.length)} clusters` : names.join(', ');
}

function Row({
  row,
  open,
  onToggle,
  onOpenDrawer,
  currency,
  priced,
}: {
  row: FollowedRow;
  open: boolean;
  onToggle: () => void;
  onOpenDrawer: () => void;
  currency?: string;
  priced: boolean;
}) {
  const { showClusters } = useServer();
  const [selected] = useSelectedClusters();
  const { places, state } = row;
  const [{ workload: w, path }] = places;
  const single = places.length === 1;
  const changed = places.filter((p) => p.summary.prState || p.summary.prNumber);
  const newest = [...changed].sort((a, b) => (b.summary.prNumber ?? 0) - (a.summary.prNumber ?? 0))[0];
  return (
    <Fragment>
      <TableRow
        data-state={open ? 'selected' : undefined}
        className="cursor-pointer lg:data-[state=selected]:bg-accent/40"
        onClick={(e) => {
          if (window.matchMedia('(min-width: 1024px)').matches && (e.target as HTMLElement).closest('a,button,input') === null) onOpenDrawer();
        }}
      >
        <TableCell className="w-full max-w-0 sm:max-w-none">
          <div className="flex min-w-0 items-start gap-1.5">
            <button
              type="button"
              aria-expanded={open}
              aria-label={`${open ? 'Hide' : 'Show'} details of ${w.namespace}/${w.name}`}
              onClick={(e) => {
                e.stopPropagation();
                onToggle();
              }}
              className="grid size-6 shrink-0 place-items-center rounded text-muted-foreground hover:bg-accent hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring pointer-coarse:-m-1.5 pointer-coarse:size-9 lg:hidden"
            >
              <ChevronRight aria-hidden className={cn('size-4 transition-transform motion-reduce:transition-none', open && 'rotate-90')} />
            </button>
            <div className="min-w-0">
              {single ? (
                <Link
                  to={withClusters(path, selected)}
                  onClick={(e) => e.stopPropagation()}
                  className="block truncate text-sm font-medium text-link hover:underline sm:max-w-72"
                  title={w.name}
                >
                  {w.name}
                </Link>
              ) : (
                <button type="button" onClick={onOpenDrawer} className="block max-w-full truncate text-left text-sm font-medium text-link hover:underline sm:max-w-72" title={w.name}>
                  {w.name}
                </button>
              )}
              <p className="truncate text-muted-foreground sm:max-w-72">{[w.namespace, w.kind, w.component].filter(Boolean).join(' · ')}</p>
              {showClusters && <p className="truncate text-muted-foreground sm:hidden">{clustersText(places)}</p>}
            </div>
          </div>
        </TableCell>
        {showClusters && (
          <TableCell className="hidden sm:table-cell">
            <span className="block max-w-56 truncate text-muted-foreground" title={places.map((p) => p.workload.cluster).join(', ')}>
              {clustersText(places)}
            </span>
          </TableCell>
        )}
        <TableCell>
          <Pill tone={state.tone} title={state.why}>
            {state.label}
          </Pill>
          {row.inState < places.length && (
            <p className="mt-0.5 whitespace-nowrap text-xs text-muted-foreground">
              in {formatCount(row.inState)} of {formatCount(places.length)}
            </p>
          )}
        </TableCell>
        <TableCell className="hidden text-right md:table-cell">
          <Requests amount={row.cpu} unit="cores" />
        </TableCell>
        <TableCell className="hidden text-right md:table-cell">
          <Requests amount={row.memory} unit="GiB" />
        </TableCell>
        {priced && (
          <TableCell className="hidden text-right font-medium sm:table-cell">
            <Saving perMonth={row.perMonth} currency={currency} />
          </TableCell>
        )}
        <TableCell className="hidden lg:table-cell">
          {newest ? <Change of={newest} /> : <span className="text-muted-foreground">{DASH}</span>}
          {changed.length > 1 && <p className="mt-0.5 text-xs text-muted-foreground">and {formatCount(changed.length - 1)} in other clusters</p>}
        </TableCell>
      </TableRow>
      {open && (
        <TableRow className="hover:bg-transparent">
          <TableCell colSpan={7} className="bg-background/50 p-0">
            {places.map((place) => (
              <PlaceDetails key={place.key} place={place} currency={currency} alone={single} />
            ))}
          </TableCell>
        </TableRow>
      )}
    </Fragment>
  );
}

function SortHead({ of, label, sort, order, onSort, className }: { of: Sort; label: string; sort: Sort; order: SortOrder; onSort: (sort: Sort) => void; className?: string }) {
  const active = sort === of;
  const Icon = order === 'asc' ? ArrowUp : ArrowDown;
  return (
    <TableHead className={className} aria-sort={active ? (order === 'asc' ? 'ascending' : 'descending') : 'none'}>
      <button type="button" onClick={() => onSort(of)} className={cn('inline-flex h-7 items-center gap-1 rounded hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring', active && 'text-foreground')}>
        {label}
        <Icon aria-hidden className={cn('size-3', !active && 'invisible')} />
      </button>
    </TableHead>
  );
}

export function FollowedTable({ rows, sort, order, onSort, currency }: { rows: FollowedRow[]; sort: Sort; order: SortOrder; onSort: (sort: Sort) => void; currency?: string }) {
  const { showClusters } = useServer();
  const [, setParams] = useSearchParams();
  const [open, setOpen] = useState<ReadonlySet<string>>(new Set());
  const [limit, setLimit] = useState(PAGE);
  const priced = rows.some((r) => r.perMonth !== undefined);
  const head = { sort, order, onSort };
  const rest = rows.length - limit;
  const toggle = (key: string) =>
    setOpen((before) => {
      const next = new Set(before);
      if (!next.delete(key)) next.add(key);
      return next;
    });
  return (
    <>
      <Table>
        <TableHeader>
          <TableRow>
            <SortHead {...head} of="name" label="Workload" />
            {showClusters && <TableHead className="hidden sm:table-cell">Clusters</TableHead>}
            <SortHead {...head} of="state" label="State" />
            <SortHead {...head} of="cpu" label="CPU requests" className="hidden text-right md:table-cell" />
            <SortHead {...head} of="memory" label="Memory requests" className="hidden text-right md:table-cell" />
            {priced && <SortHead {...head} of="saving" label="Possible a month" className="hidden text-right sm:table-cell" />}
            <TableHead className="hidden lg:table-cell">Last change</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.slice(0, limit).map((row) => (
            <Row
              key={row.key}
              row={row}
              open={open.has(row.key)}
              onToggle={() => toggle(row.key)}
              onOpenDrawer={() => openWorkloadDrawer(row.key, setParams)}
              currency={currency}
              priced={priced}
            />
          ))}
        </TableBody>
      </Table>
      {rest > 0 && (
        <div className="border-t border-border p-2">
          <Button variant="ghost" onClick={() => setLimit((n) => n + PAGE)}>
            Show {formatCount(Math.min(rest, PAGE))} more of {formatCount(rest)}
          </Button>
        </div>
      )}
    </>
  );
}
