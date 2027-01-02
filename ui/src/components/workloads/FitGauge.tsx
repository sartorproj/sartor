import { cn } from '@/lib/utils';

/** CPU or memory: used (dark), requested (track), recommended (tick), per mockup workloads table. */
export function FitGauge({
  used,
  requested,
  recommended,
  className,
}: {
  used: number;
  requested: number;
  recommended: number;
  className?: string;
}) {
  const max = Math.max(used, requested, recommended, 0.001);
  const pct = (v: number) => `${Math.min(100, (v / max) * 100)}%`;
  return (
    <div className={cn('relative h-1.5 min-w-[4.5rem] rounded-full bg-muted', className)} title={`Used ${used}, requested ${requested}, recommended ${recommended}`}>
      <div className="absolute inset-y-0 left-0 rounded-full bg-chart-bar/70" style={{ width: pct(requested) }} />
      <div className="absolute inset-y-0 left-0 rounded-full bg-primary/80" style={{ width: pct(used) }} />
      <div
        className="absolute top-1/2 z-10 h-3 w-px -translate-y-1/2 bg-foreground"
        style={{ left: pct(recommended) }}
        aria-hidden
      />
    </div>
  );
}

export function FitGaugeLegend() {
  return (
    <p className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
      <span className="inline-flex items-center gap-1.5">
        <span className="inline-block size-2 rounded-sm bg-primary/80" aria-hidden />
        Used
      </span>
      <span className="inline-flex items-center gap-1.5">
        <span className="inline-block h-1 w-4 rounded-full bg-chart-bar/70" aria-hidden />
        Requested
      </span>
      <span className="inline-flex items-center gap-1.5">
        <span className="inline-block h-3 w-px bg-foreground" aria-hidden />
        Recommended
      </span>
    </p>
  );
}