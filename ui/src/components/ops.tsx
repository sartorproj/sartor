import type { HTMLAttributes, ReactNode } from 'react';
import { cn } from '@/lib/utils';
import type { Tone } from '@/lib/format';

const PILL_TONES: Record<Tone | 'hpa' | 'keda' | 'vpa', string> = {
  good: 'border-good/30 bg-good/10 text-good',
  warn: 'border-warn/30 bg-warn/10 text-warn',
  bad: 'border-bad/30 bg-bad/10 text-bad',
  info: 'border-info/30 bg-info/10 text-info',
  neutral: 'border-border bg-muted text-muted-foreground',
  hpa: 'border-hpa/30 bg-hpa/10 text-hpa',
  keda: 'border-keda/30 bg-keda/10 text-keda',
  vpa: 'border-vpa/30 bg-vpa/10 text-vpa',
};

export type PillTone = keyof typeof PILL_TONES;

/** A small tinted status badge. */
export function Pill({ tone = 'neutral', className, ...props }: HTMLAttributes<HTMLSpanElement> & { tone?: PillTone }) {
  return (
    <span
      className={cn(
        'inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded border px-1.5 py-0.5 text-xs font-medium leading-4 [&_svg]:size-3 [&_svg]:shrink-0',
        PILL_TONES[tone],
        className,
      )}
      {...props}
    />
  );
}

export interface Crumb {
  label: ReactNode;
  to?: string;
}

/** A small label above a value or a group. */
export function Eyebrow({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return <div className={cn('text-xs font-medium text-muted-foreground', className)} {...props} />;
}

export function Skeleton({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return <div aria-hidden className={cn('animate-pulse rounded bg-muted', className)} {...props} />;
}

/** One cell of a KPI strip: label, a large mono value with an optional delta, and a detail line. */
export function StatTile({
  label,
  value,
  delta,
  detail,
  title,
  loading,
  className,
}: {
  label: ReactNode;
  value: ReactNode;
  delta?: ReactNode;
  detail?: ReactNode;
  title?: string;
  loading?: boolean;
  className?: string;
}) {
  return (
    <div className={cn('min-w-0 flex-1 px-5 py-3', className)} title={title}>
      <Eyebrow className="truncate">{label}</Eyebrow>
      {loading ? (
        <>
          <Skeleton className="mt-2 h-6 w-24" />
          <Skeleton className="mt-1.5 h-3 w-32" />
        </>
      ) : (
        <>
          <div className="mt-1 flex items-baseline gap-2 whitespace-nowrap">
            <span className="truncate font-mono text-xl tabular-nums text-foreground">{value}</span>
            {delta}
          </div>
          {detail !== undefined && <div className="truncate whitespace-nowrap font-mono text-xs text-muted-foreground">{detail}</div>}
        </>
      )}
    </div>
  );
}

/** A horizontal strip of StatTiles separated by rules. */
export function StatStrip({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return (
    <div
      className={cn('flex flex-wrap divide-x divide-border border-b border-border bg-panel [&>*]:min-w-[11rem]', className)}
      {...props}
    />
  );
}
