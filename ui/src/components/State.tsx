import { useEffect, useState, type ReactNode } from 'react';
import { CircleArrowUp, CloudOff, History, Inbox, Lock, Power, SearchX, TriangleAlert, type LucideIcon } from 'lucide-react';
import { cn } from '@/lib/utils';
import { Skeleton } from './ops';

/**
 * Why something is not there, or not all of it.
 *
 * - `empty`: nothing yet. Says what will be here, and the next step.
 * - `noMatch`: the filters hide everything. The filters stay visible.
 * - `partial`: the rest is shown. Says what is not included.
 * - `forbidden`: says which role is needed and who can give it.
 * - `away`: the server or a tool doesn't answer. What was loaded stays, with its time.
 * - `off`: not turned on or not set up. Says how, to those who can do it.
 * - `notRecorded`: nobody was watching. Never shown as "nothing happened".
 * - `outdated`: needs a newer server or agent. Says which version, and what works without.
 */
export type StateKind = 'empty' | 'noMatch' | 'partial' | 'forbidden' | 'away' | 'off' | 'notRecorded' | 'outdated';

const LOOK: Record<StateKind, { icon: LucideIcon; tone: string; role?: 'alert' | 'status' }> = {
  empty: { icon: Inbox, tone: 'bg-muted text-muted-foreground' },
  noMatch: { icon: SearchX, tone: 'bg-muted text-muted-foreground', role: 'status' },
  partial: { icon: TriangleAlert, tone: 'bg-warn/10 text-warn', role: 'status' },
  forbidden: { icon: Lock, tone: 'bg-muted text-muted-foreground' },
  away: { icon: CloudOff, tone: 'bg-bad/10 text-bad', role: 'alert' },
  off: { icon: Power, tone: 'bg-muted text-muted-foreground' },
  notRecorded: { icon: History, tone: 'bg-muted text-muted-foreground' },
  outdated: { icon: CircleArrowUp, tone: 'bg-muted text-muted-foreground' },
};

/** Goes where the missing content would be: into a `Panel`, or below the title of a `Page`. */
export function State({ kind, title, action, children, className }: { kind: StateKind; title: string; action?: ReactNode; children?: ReactNode; className?: string }) {
  const { icon: Icon, tone, role } = LOOK[kind];
  return (
    <div role={role} data-state-kind={kind} className={cn('flex items-start gap-3 p-4', className)}>
      <span className={cn('grid size-8 shrink-0 place-items-center rounded-md', tone)}>
        <Icon aria-hidden className="size-4" />
      </span>
      <div className="min-w-0 max-w-[70ch]">
        <p className="font-semibold">{title}</p>
        {children && <div className="mt-0.5 text-muted-foreground [overflow-wrap:anywhere]">{children}</div>}
        {action && <div className="mt-3 flex flex-wrap gap-2">{action}</div>}
      </div>
    </div>
  );
}

const WIDTHS = ['40%', '92%', '78%', '86%', '60%'];

/** The shape of what comes. It waits a moment, so that fast answers don't flicker. */
export function Loading({ what, rows = 5, delay = 200 }: { /** "the changes" */ what: string; rows?: number; delay?: number }) {
  const [visible, setVisible] = useState(delay === 0);
  useEffect(() => {
    if (delay === 0) return;
    const timer = setTimeout(() => setVisible(true), delay);
    return () => clearTimeout(timer);
  }, [delay]);
  return (
    <div role="status" className="grid gap-3.5 p-4">
      <span className="sr-only">Loading {what}</span>
      {Array.from({ length: rows }, (_, i) => (
        <Skeleton key={i} className={cn('h-3 motion-reduce:animate-none', !visible && 'invisible')} style={{ width: WIDTHS[i % WIDTHS.length] }} />
      ))}
    </div>
  );
}
