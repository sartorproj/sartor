import { useMemo } from 'react';
import { formatSignedAmount } from '@/lib/format';
import { cn } from '@/lib/utils';
import type { WorkloadSavingsRow } from '@/lib/api';
import { Eyebrow, Skeleton } from '../ops';
import { fitPointsFromRows, type FitPoint } from './savingsFitPoints';

const WIDTH = 480;
const HEIGHT = 220;
const PAD = { l: 36, r: 12, t: 12, b: 28 };

function scale(domain: [number, number], range: [number, number], value: number): number {
  const [d0, d1] = domain;
  const [r0, r1] = range;
  if (d1 === d0) return (r0 + r1) / 2;
  return r0 + ((value - d0) / (d1 - d0)) * (r1 - r0);
}

function FitLegend() {
  return (
    <ul className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
      <li className="inline-flex items-center gap-1.5">
        <span className="inline-block size-2 rounded-full bg-link" aria-hidden />
        Workload
      </li>
      <li className="inline-flex items-center gap-1.5">
        <span className="inline-block size-0 border-x-[4px] border-b-[7px] border-x-transparent border-b-warn" aria-hidden />
        Requests below use
      </li>
      <li className="inline-flex items-center gap-1.5">
        <span className="h-3 w-8 rounded-sm bg-good/15 ring-1 ring-good/40" aria-hidden />
        Comfortable fit band
      </li>
      <li className="text-muted-foreground/80">Across: requested ÷ measured use per pod. Up: net CPU change if applied.</li>
    </ul>
  );
}

function Plot({ points }: { points: FitPoint[] }) {
  const innerW = WIDTH - PAD.l - PAD.r;
  const innerH = HEIGHT - PAD.t - PAD.b;
  const xs = points.map((p) => p.headroomRatio);
  const ys = points.map((p) => p.netCores);
  const xMax = Math.max(2, ...xs, 1.2);
  const yAbs = Math.max(0.25, ...ys.map(Math.abs));
  const bandLow = 1;
  const bandHigh = 1.5;

  return (
    <svg viewBox={`0 0 ${WIDTH} ${HEIGHT}`} role="img" aria-label="How well workload CPU requests fit measured use" className="h-auto w-full max-w-xl">
      <rect x={PAD.l} y={PAD.t} width={innerW} height={innerH} fill="transparent" />
      <rect
        x={scale([0, xMax], [PAD.l, PAD.l + innerW], bandLow)}
        y={PAD.t}
        width={Math.max(0, scale([0, xMax], [PAD.l, PAD.l + innerW], bandHigh) - scale([0, xMax], [PAD.l, PAD.l + innerW], bandLow))}
        height={innerH}
        className="fill-good/10 stroke-good/30"
        strokeWidth={1}
      />
      <line x1={PAD.l} x2={PAD.l + innerW} y1={PAD.t + innerH / 2} y2={PAD.t + innerH / 2} className="stroke-border" strokeWidth={1} strokeDasharray="4 3" />
      {points.map((p) => {
        const cx = scale([0, xMax], [PAD.l, PAD.l + innerW], p.headroomRatio);
        const cy = scale([-yAbs, yAbs], [PAD.t + innerH, PAD.t], p.netCores);
        const risk = p.direction === 'under';
        return risk ? (
          <polygon key={p.key} points={`${cx},${cy - 4} ${cx - 3.5},${cy + 3} ${cx + 3.5},${cy + 3}`} className="fill-warn" title={`${p.name}: ${formatSignedAmount(-p.netCores)} cores`} />
        ) : (
          <circle key={p.key} cx={cx} cy={cy} r={3} className="fill-link" title={`${p.name}: ${formatSignedAmount(-p.netCores)} cores`} />
        );
      })}
      <text x={PAD.l + innerW / 2} y={HEIGHT - 6} textAnchor="middle" className="fill-muted-foreground text-[10px]">
        Times measured use in the request
      </text>
    </svg>
  );
}

/** How well sizes fit: dots by headroom and possible CPU change. */
export function SavingsFitChart({ rows, loading }: { rows: WorkloadSavingsRow[]; loading?: boolean }) {
  const points = useMemo(() => fitPointsFromRows(rows), [rows]);
  return (
    <section aria-label="How well the sizes fit" className={cn('grid gap-2')}>
      <Eyebrow>How well the sizes fit</Eyebrow>
      {loading ? (
        <Skeleton className="h-[220px] max-w-xl" />
      ) : points.length === 0 ? (
        <p className="text-sm text-muted-foreground">No workloads with both measured use and a recommendation are in this view.</p>
      ) : (
        <>
          <Plot points={points} />
          <FitLegend />
          {rows.length > points.length && (
            <p className="text-xs text-muted-foreground">Largest {points.length} workloads by waste. High use is approximated from current per-pod use until the API exposes peak use here.</p>
          )}
        </>
      )}
    </section>
  );
}