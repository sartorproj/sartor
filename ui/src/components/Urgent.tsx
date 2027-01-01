import type { ReactNode } from 'react';
import { TriangleAlert } from 'lucide-react';
import { cn } from '@/lib/utils';

/** The most important problem of a page, above everything else, with the one thing that helps. */
export function Urgent({ tone, title, action, children }: { tone: 'bad' | 'warn'; title: string; action?: ReactNode; children?: ReactNode }) {
  return (
    <div role="status" className={cn('flex flex-wrap items-center gap-x-4 gap-y-3 rounded-lg border bg-panel p-4', tone === 'bad' ? 'border-bad' : 'border-warn')}>
      <div className="flex min-w-0 flex-1 basis-72 items-start gap-3">
        <span className={cn('grid size-8 shrink-0 place-items-center rounded-md', tone === 'bad' ? 'bg-bad/10 text-bad' : 'bg-warn/10 text-warn')}>
          <TriangleAlert aria-hidden className="size-4" />
        </span>
        <div className="min-w-0">
          <p className="font-semibold [overflow-wrap:anywhere]">{title}</p>
          {children && <div className="mt-0.5 text-muted-foreground [overflow-wrap:anywhere]">{children}</div>}
        </div>
      </div>
      {action && <div className="flex flex-wrap gap-2">{action}</div>}
    </div>
  );
}
