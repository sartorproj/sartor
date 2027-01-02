import { cn } from '@/lib/utils';

/** CPU or memory: used (dark), requested (track), recommended (tick), per mockup workloads table. */
export function FitGauge({
  used,
  requested,
  recommended,
  className,
}: {
  /** Omit or undefined when use is unknown — do not pass 0 unless use is truly zero. */
  used?: number;
  requested: number;
  recommended: number;
  className?: string;
}) {
  const known = used !== undefined;
  const usedVal = known ? used : 0;
  const max = Math.max(known ? usedVal : 0, requested, recommended, 0.001);
  const pct = (v: number) => `${Math.min(100, (v / max) * 100)}%`;
  const label = known
    ? `Used ${usedVal}, requested ${requested}, recommended ${recommended}`
    : `Used amount unknown, requested ${requested}, recommended ${recommended}`;

  return (
    <div className={cn('relative h-1.5 min-w-[4.5rem] rounded-full bg-muted', className)} title={label}>
      <div className="absolute inset-y-0 left-0 rounded-full bg-chart-bar/70" style={{ width: pct(requested) }} />
      {known ? (
        <div className="absolute inset-y-0 left-0 rounded-full bg-primary/80" style={{ width: pct(usedVal) }} aria-hidden />
      ) : (
        <div
          className="absolute inset-y-0 left-0 w-full rounded-full border border-dashed border-muted-foreground/50 bg-transparent"
          role="img"
          aria-label="Used amount unknown"
        />
      )}
      <span className="sr-only">{label}</span>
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
        <span className="inline-block h-1.5 w-4 rounded-sm border border-dashed border-muted-foreground/60 bg-transparent" aria-hidden />
        Used unknown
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