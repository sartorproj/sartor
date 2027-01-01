import type { NavCount } from '@/areas/navCounts';
import { formatCount } from '@/lib/format';
import { cn } from '@/lib/utils';

/** How much waits behind a link of the navigation. Screen readers get the whole number and what it counts. */
export function NavBadge({ counts, className }: { counts: NavCount[]; className?: string }) {
  if (counts.length === 0) return null;
  const sum = counts.reduce((n, { count }) => n + count, 0);
  return (
    <span className={cn('grid h-4.5 min-w-4.5 place-items-center rounded-full bg-primary px-1 text-xs font-semibold leading-none tabular-nums text-primary-foreground', className)}>
      <span aria-hidden>{sum > 99 ? '99+' : sum}</span>
      <span className="sr-only">{counts.map(({ count, what }) => `${formatCount(count)} ${what}`).join(', ')}</span>
    </span>
  );
}
