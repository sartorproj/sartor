import { EyeOff } from 'lucide-react';
import { pluralCount } from '@/lib/format';
import type { Schemas } from '@/lib/v2/client';
import { cn } from '@/lib/utils';

/** What totals are about, for those who don't see everything. The server sends nothing for the others. */
export function CoverageNote({ coverage, className }: { coverage?: Schemas['Coverage']; className?: string }) {
  if (!coverage) return null;
  return (
    <p className={cn('flex items-start gap-1.5 text-xs text-muted-foreground', className)}>
      <EyeOff aria-hidden className="mt-0.5 h-3.5 w-3.5 shrink-0" />
      {coverage.namespaces === 0
        ? 'There are no workloads here that you may see.'
        : `These totals only have what you may see: ${pluralCount(coverage.namespaces, 'namespace')} in ${pluralCount(coverage.clusters, 'cluster')}.`}
    </p>
  );
}
