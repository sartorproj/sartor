import { clusterLabel } from '@/lib/analytics';
import { changeTone, formatAmount, formatChangePercent, formatCount, TONE_TEXT } from '@/lib/format';
import { cn } from '@/lib/utils';
import type { ClusterBreakdown } from '@/lib/workloadFacets';
import { Eyebrow, Skeleton } from '../ops';

export interface ClusterBarsProps {
  clusters: ClusterBreakdown[];
  selected: string[];
  /** Toggles the cluster filter; undefined for clusters that cannot be filtered on. */
  onToggle: (cluster: string) => void;
  canFilter: (cluster: string) => boolean;
  loading?: boolean;
  error?: string;
  className?: string;
}

function Bar({ requested, recommended }: { requested: number; recommended: number }) {
  const base = Math.max(requested, recommended);
  if (!(base > 0)) return <div className="h-1.5 rounded-full bg-muted" />;
  const kept = (Math.min(requested, recommended) / base) * 100;
  const change = 100 - kept;
  return (
    <div className="flex h-1.5 overflow-hidden rounded-full bg-muted">
      <div className="h-full bg-zinc-500/60" style={{ width: `${kept}%` }} />
      <div className={cn('h-full', recommended < requested ? 'bg-good' : 'bg-warn')} style={{ width: `${change}%` }} />
    </div>
  );
}

/** CPU and memory requests against recommendations per cluster; clicking a cluster filters on it. */
export function ClusterBars({ clusters, selected, onToggle, canFilter, loading, error, className }: ClusterBarsProps) {
  return (
    <section aria-label="Per-cluster requests" className={cn('min-w-0', className)}>
      <div className="mb-2 flex items-center gap-2 whitespace-nowrap" title="CPU requests per cluster: grey is kept, green freed, amber added">
        <Eyebrow>Per cluster</Eyebrow>
        <span className="truncate text-xs text-muted-foreground">CPU requests</span>
      </div>
      {loading ? (
        <div className="space-y-3">
          {Array.from({ length: 4 }, (_, i) => (
            <Skeleton key={i} className="h-8" />
          ))}
        </div>
      ) : error ? (
        <p className="text-xs text-muted-foreground">Unavailable: {error}</p>
      ) : clusters.length === 0 ? (
        <p className="text-xs text-muted-foreground">No included workloads.</p>
      ) : (
        <ul className="max-h-[168px] space-y-1 overflow-y-auto pr-1">
          {clusters.map((c) => {
            const change = c.cpuChangePercent;
            const active = selected.includes(c.cluster);
            const filterable = canFilter(c.cluster);
            const name = clusterLabel(c.cluster);
            return (
              <li key={c.cluster}>
                <button
                  type="button"
                  disabled={!filterable && !active}
                  aria-pressed={active}
                  onClick={() => onToggle(c.cluster)}
                  title={`${name}: ${formatAmount(c.requestedCores)} → ${formatAmount(c.recommendedCores)} cores, ${formatAmount(c.requestedGiB)} → ${formatAmount(c.recommendedGiB)} GiB, ${formatCount(c.workloads)} workloads`}
                  className={cn(
                    'w-full rounded px-1.5 py-1 text-left enabled:hover:bg-accent/50 disabled:cursor-default',
                    active && 'bg-accent/60 ring-1 ring-border',
                  )}
                >
                  <div className="flex items-baseline justify-between gap-2">
                    <span className={cn('truncate font-mono text-xs', active ? 'text-foreground' : 'text-muted-foreground', !c.cluster && 'italic')}>{name}</span>
                    <span className={cn('shrink-0 whitespace-nowrap font-mono text-xs tabular-nums', TONE_TEXT[changeTone(change)])}>{formatChangePercent(change)}</span>
                  </div>
                  <div className="mt-1">
                    <Bar requested={c.requestedCores} recommended={c.recommendedCores} />
                  </div>
                  <div className="mt-0.5 truncate whitespace-nowrap font-mono text-xs tabular-nums text-muted-foreground">
                    {formatAmount(c.requestedCores)} → {formatAmount(c.recommendedCores)} cores · {formatAmount(c.requestedGiB)} → {formatAmount(c.recommendedGiB)} GiB
                  </div>
                </button>
              </li>
            );
          })}
        </ul>
      )}
    </section>
  );
}
