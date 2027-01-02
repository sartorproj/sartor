import { Link, useSearchParams } from 'react-router';
import { cn } from '@/lib/utils';
import { useSelectedClusters } from '@/lib/server';
import { formatCount } from '@/lib/format';
import { withParams } from '@/lib/params';
import { chipFromParam, paramFromChip, rowMatchesChip, WORKLOAD_CHIPS, type WorkloadChipId } from '@/pages/workloads/chipFilters';
import type { FollowedRow } from '@/pages/workloads/followedRows';
import { workloadsHref, type WorkloadBucket } from '@/pages/workloads/workloadBuckets';

const BUCKETS: { id: WorkloadBucket; label: string }[] = [
  { id: 'followed', label: 'Followed' },
  { id: 'not-followed', label: 'Not followed yet' },
  { id: 'left-out', label: 'Left out' },
];

function chipCount(rows: FollowedRow[], chip: WorkloadChipId): number {
  if (chip === 'all') return rows.length;
  if (chip === 'notFollowed') return 0;
  return rows.filter((r) => rowMatchesChip(r, chip)).length;
}

export function WorkloadChipBar({
  bucket,
  rows,
  notFollowedCount,
  leftOutCount,
  followedCount,
}: {
  bucket: WorkloadBucket;
  rows?: FollowedRow[];
  notFollowedCount?: number;
  leftOutCount?: number;
  followedCount?: number;
}) {
  const [params, setParams] = useSearchParams();
  const [selected] = useSelectedClusters();
  const activeChip = bucket === 'followed' ? chipFromParam(params.get('chip')) : 'all';

  const bucketCount = (id: WorkloadBucket) => {
    if (id === 'followed') return followedCount;
    if (id === 'not-followed') return notFollowedCount;
    return leftOutCount;
  };

  const setChip = (chip: WorkloadChipId) => {
    const param = paramFromChip(chip);
    setParams((current) => withParams(current, { chip: param || undefined, state: undefined }), { replace: true });
  };

  return (
    <div className="flex flex-col gap-2 border-b border-border">
      <ButtonRow aria-label="Workload lists">
        {BUCKETS.map(({ id, label }) => {
          const count = bucketCount(id);
          const active = bucket === id;
          return (
            <Link
              key={id}
              to={workloadsHref(id, selected)}
              aria-current={active ? 'page' : undefined}
              className={cn(
                'inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md px-3 text-sm font-medium transition-colors',
                active ? 'bg-accent text-foreground' : 'text-muted-foreground hover:bg-accent/60 hover:text-foreground',
              )}
            >
              {label}
              {count !== undefined && <span className="font-mono text-xs tabular-nums text-muted-foreground">{formatCount(count)}</span>}
            </Link>
          );
        })}
      </ButtonRow>
      {bucket === 'followed' && rows && (
        <ButtonRow aria-label="Workload states">
          {WORKLOAD_CHIPS.filter((c) => c.id !== 'notFollowed').map(({ id, label }) => {
            const count = chipCount(rows, id);
            const active = activeChip === id;
            const disabled = id !== 'all' && count === 0 && activeChip !== id;
            return (
              <button
                key={id}
                type="button"
                disabled={disabled}
                aria-pressed={active}
                onClick={() => setChip(id)}
                className={cn(
                  'inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md px-3 text-sm font-medium transition-colors disabled:opacity-40',
                  active ? 'bg-accent text-foreground' : 'text-muted-foreground hover:bg-accent/60 hover:text-foreground',
                )}
              >
                {label}
                {id !== 'all' && <span className="font-mono text-xs tabular-nums">{formatCount(count)}</span>}
              </button>
            );
          })}
          <Link
            to={workloadsHref('not-followed', selected)}
            className="inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md px-3 text-sm font-medium text-muted-foreground hover:bg-accent/60 hover:text-foreground"
          >
            Not followed
            {notFollowedCount !== undefined && <span className="font-mono text-xs tabular-nums">{formatCount(notFollowedCount)}</span>}
          </Link>
        </ButtonRow>
      )}
    </div>
  );
}

function ButtonRow({ children, ...props }: React.ComponentProps<'div'>) {
  return (
    <div {...props} className="flex gap-1 overflow-x-auto px-4 py-2 [-ms-overflow-style:none] [scrollbar-width:none] [&::-webkit-scrollbar]:hidden">
      {children}
    </div>
  );
}
