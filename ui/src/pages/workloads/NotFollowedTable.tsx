import { Fragment, useState, type ReactNode } from 'react';
import { ChevronRight } from 'lucide-react';
import { Pill } from '@/components/ops';
import { RunningTimeNote } from '@/components/RunningTimeNote';
import { Sizing } from '@/components/TailoringSizing';
import { Button } from '@/components/ui/button';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { containerSizes, type DiscoveryRow } from '@/lib/discovery';
import { changeTone, DASH, formatAmount, formatChangePercent, formatCount, TONE_TEXT, type Tone } from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import { replicasOrTime } from '@/lib/runningTime';
import { oomValue, throttlingValue, type SignalValue } from '@/lib/provisioning';
import { cn } from '@/lib/utils';

const PAGE = 100;

const NOT_COUNTED = { all: 'not counted', decreases: 'decreases not counted' };

/** Green for a counted decrease, amber for an increase, plain for what the totals leave out. */
const savingTone = (saved: number, row: DiscoveryRow): Tone => (saved > 0 && row.notCounted ? 'neutral' : changeTone(-saved));

function Requested({ row, requested, saved }: { row: DiscoveryRow; requested: number; saved: number }) {
  const change = requested > 0 ? (-saved / requested) * 100 : null;
  return (
    <div className="whitespace-nowrap text-right tabular-nums">
      <div>
        <span className="text-muted-foreground">{formatAmount(requested)} → </span>
        {formatAmount(requested - saved)}
      </div>
      <div className={cn('text-xs', TONE_TEXT[savingTone(saved, row)])}>{formatChangePercent(change)}</div>
    </div>
  );
}

function Block({ title, children, className }: { title: string; children: ReactNode; className?: string }) {
  return (
    <div className={cn('min-w-0', className)}>
      <h3 className="mb-1.5 text-xs font-medium text-muted-foreground">{title}</h3>
      {children}
    </div>
  );
}

function Signal({ label, value }: { label: string; value: SignalValue }) {
  return (
    <span className="whitespace-nowrap">
      {label} <span className={cn('font-mono', value.tone === 'neutral' ? 'text-foreground' : TONE_TEXT[value.tone])}>{value.text}</span>
    </span>
  );
}

function Details({ row }: { row: DiscoveryRow }) {
  const { workload, signals, confidence } = row;
  const notes = [workload.message, ...workload.notes].filter(Boolean);
  return (
    <div className="grid gap-x-8 gap-y-4 px-4 py-3 lg:grid-cols-2">
      <Block title="Per pod" className="space-y-3">
        {containerSizes(workload).map((c, i) => (
          <div key={c.name || i}>
            <div className="font-mono text-foreground [overflow-wrap:anywhere]">{c.name || '(unnamed)'}</div>
            <dl className="mt-1 grid grid-cols-[auto_1fr] gap-x-4 gap-y-0.5">
              {c.values.map((v) => (
                <Fragment key={v.field}>
                  <dt className="text-muted-foreground">{v.label}</dt>
                  <dd className="font-mono tabular-nums">
                    <span className="text-muted-foreground">{v.current} → </span>
                    {v.recommended}
                  </dd>
                </Fragment>
              ))}
            </dl>
          </div>
        ))}
      </Block>
      <div className="min-w-0 space-y-4">
        <Block title="OOM kills and throttling">
          <ul className="space-y-1 text-muted-foreground">
            {signals.map((s, i) => (
              <li key={s.name || i} className="flex flex-wrap gap-x-4">
                <span className="font-mono text-foreground [overflow-wrap:anywhere]">{s.name || '(unnamed)'}</span>
                <Signal label="OOM kills" value={oomValue(s)} />
                <Signal label="Throttling" value={throttlingValue(s)} />
              </li>
            ))}
          </ul>
        </Block>
        {confidence && (
          <Block title={`Confidence ${confidence.score} of 100`}>
            {row.notCounted && (
              <p className="mb-1 text-warn">
                {row.notCounted === 'all' ? 'This saving is' : 'What gets smaller is'} not part of the net savings, because Sartor does not lower requests automatically while the confidence is low.
              </p>
            )}
            {confidence.reasons.length === 0 ? (
              <p className="text-muted-foreground">Nothing lowered the score.</p>
            ) : (
              <ul className="space-y-1 text-muted-foreground">
                {confidence.reasons.map((r, i) => (
                  <li key={i} className="[overflow-wrap:anywhere]">
                    {r.title && <span className="font-medium text-foreground">{r.title}</span>}
                    {r.impact !== undefined && <span className="font-mono text-muted-foreground"> −{r.impact}</span>}
                    {r.message && ` ${r.message}`}
                  </li>
                ))}
              </ul>
            )}
          </Block>
        )}
        {notes.length > 0 && (
          <Block title="Notes">
            <ul className="space-y-1 text-muted-foreground">
              {notes.map((n, i) => (
                <li key={i} className="[overflow-wrap:anywhere]">
                  {n}
                </li>
              ))}
            </ul>
          </Block>
        )}
      </div>
    </div>
  );
}

function Saved({ row, currency }: { row: DiscoveryRow; currency?: string }) {
  const { cost } = row.workload;
  if (!cost) return <span className="text-muted-foreground">{DASH}</span>;
  return (
    <>
      <span className={cn('whitespace-nowrap font-medium tabular-nums', TONE_TEXT[savingTone(cost.netPerMonth, row)])}>{formatMoney(cost.netPerMonth, currency)}</span>
      {row.notCounted && <div className="text-xs text-warn">{NOT_COUNTED[row.notCounted]}</div>}
    </>
  );
}

function Row({ row, open, onToggle, priced, currency, showCluster }: { row: DiscoveryRow; open: boolean; onToggle: () => void; priced: boolean; currency?: string; showCluster: boolean }) {
  const { workload: w, confidence } = row;
  const replicas = replicasOrTime(w);
  return (
    <>
      <TableRow data-state={open ? 'selected' : undefined}>
        <TableCell className="w-full max-w-0 sm:max-w-none">
          <div className="flex min-w-0 items-start gap-1.5">
            <button
              type="button"
              aria-expanded={open}
              aria-label={`${open ? 'Hide' : 'Show'} details of ${w.namespace}/${w.name}`}
              onClick={onToggle}
              className="grid size-6 shrink-0 place-items-center rounded text-muted-foreground hover:bg-accent hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring pointer-coarse:-m-1.5 pointer-coarse:size-9"
            >
              <ChevronRight aria-hidden className={cn('size-4 transition-transform motion-reduce:transition-none', open && 'rotate-90')} />
            </button>
            <div className="min-w-0">
              <p className="truncate text-sm font-medium sm:max-w-72" title={w.name}>
                {w.name || DASH}
              </p>
              <p className="truncate text-muted-foreground sm:max-w-72">{[w.namespace, w.kind, w.component].filter(Boolean).join(' · ')}</p>
              {showCluster && <p className="truncate text-muted-foreground sm:hidden">{row.cluster}</p>}
            </div>
          </div>
        </TableCell>
        {showCluster && (
          <TableCell className="hidden sm:table-cell">
            <span className="block max-w-56 truncate text-muted-foreground" title={row.cluster}>
              {row.cluster}
            </span>
          </TableCell>
        )}
        <TableCell className="hidden whitespace-nowrap text-right tabular-nums lg:table-cell" title={replicas.title}>
          {replicas.text}
        </TableCell>
        <TableCell className="hidden md:table-cell">
          <Sizing summary={row.sizing} />
        </TableCell>
        <TableCell className="hidden whitespace-nowrap lg:table-cell">
          {confidence ? (
            <Pill tone={confidence.tone}>
              {confidence.label} <span className="tabular-nums">{confidence.score}</span>
            </Pill>
          ) : (
            <span className="text-muted-foreground">{DASH}</span>
          )}
          {!priced && row.notCounted && <div className="mt-1 text-xs text-warn">{NOT_COUNTED[row.notCounted]}</div>}
        </TableCell>
        <TableCell className={cn(priced && 'hidden md:table-cell')}>
          <Requested row={row} requested={w.requestedCpuCores} saved={w.cpuCores} />
        </TableCell>
        <TableCell className={cn('hidden', priced ? 'md:table-cell' : 'sm:table-cell')}>
          <Requested row={row} requested={w.requestedMemoryGiB} saved={w.memoryGiB} />
        </TableCell>
        {priced && (
          <TableCell className="text-right">
            <Saved row={row} currency={currency} />
          </TableCell>
        )}
      </TableRow>
      {open && (
        <TableRow className="hover:bg-transparent">
          <TableCell colSpan={8} className="bg-background/50 p-0">
            <Details row={row} />
          </TableCell>
        </TableRow>
      )}
    </>
  );
}

/** A row opens to the containers, signals, confidence and notes of its workload. */
export function NotFollowedTable({ rows, currencies, showCluster }: { rows: DiscoveryRow[]; /** Of the clusters that have prices. */ currencies: ReadonlyMap<string, string | undefined>; showCluster: boolean }) {
  const [limit, setLimit] = useState(PAGE);
  const [open, setOpen] = useState<ReadonlySet<string>>(new Set());
  const priced = currencies.size > 0;
  const rest = rows.length - limit;
  const shown = rows.slice(0, limit);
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
            <TableHead>Workload</TableHead>
            {showCluster && <TableHead className="hidden sm:table-cell">Cluster</TableHead>}
            <TableHead className="hidden text-right lg:table-cell">Replicas</TableHead>
            <TableHead className="hidden md:table-cell">Requests</TableHead>
            <TableHead className="hidden lg:table-cell">Confidence</TableHead>
            <TableHead className={cn('text-right', priced && 'hidden md:table-cell')}>CPU, cores</TableHead>
            <TableHead className={cn('hidden text-right', priced ? 'md:table-cell' : 'sm:table-cell')}>Memory, GiB</TableHead>
            {priced && <TableHead className="text-right">Possible a month</TableHead>}
          </TableRow>
        </TableHeader>
        <TableBody>
          {shown.map((row) => (
            <Row key={row.key} row={row} open={open.has(row.key)} onToggle={() => toggle(row.key)} priced={priced} currency={currencies.get(row.cluster)} showCluster={showCluster} />
          ))}
        </TableBody>
      </Table>
      <RunningTimeNote rows={shown.map((r) => r.workload)} className="border-t border-border px-4 py-2.5 text-xs text-muted-foreground" />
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
