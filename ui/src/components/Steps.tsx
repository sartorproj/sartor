import type { ReactNode } from 'react';
import { Check, Circle, CircleDashed, LoaderCircle, TriangleAlert, type LucideIcon } from 'lucide-react';
import { cn } from '@/lib/utils';

/** `later` for what can be left out, and `waiting` for what needs the step before. */
export type StepState = 'done' | 'next' | 'running' | 'problem' | 'later' | 'waiting';

const LOOK: Record<StepState, { icon: LucideIcon; tone: string; word: string }> = {
  done: { icon: Check, tone: 'text-good', word: 'Done' },
  next: { icon: Circle, tone: 'text-primary', word: 'Next' },
  running: { icon: LoaderCircle, tone: 'text-primary', word: 'Running' },
  problem: { icon: TriangleAlert, tone: 'text-bad', word: 'Needs you' },
  later: { icon: CircleDashed, tone: 'text-muted-foreground', word: 'Optional' },
  waiting: { icon: CircleDashed, tone: 'text-muted-foreground', word: 'Not yet' },
};

export function StepWord({ state, word }: { state: StepState; word?: string }) {
  const { icon: Icon, tone, word: usual } = LOOK[state];
  return (
    <span className={cn('inline-flex items-center gap-1.5 whitespace-nowrap text-13 font-medium', tone)}>
      <Icon aria-hidden className={cn('size-4 shrink-0', state === 'running' && 'motion-safe:animate-spin')} />
      {word ?? usual}
    </span>
  );
}

/** One of several numbered steps on a page, each in a panel of its own. */
export function StepPanel({ number, title, state, word, children, flush }: { number: number; title: string; state?: StepState; /** Instead of the usual word for the state. */ word?: string; children?: ReactNode; flush?: boolean }) {
  return (
    <section aria-label={`Step ${number}: ${title}`} data-step-state={state} className="@container min-w-0 rounded-lg border border-border bg-panel">
      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-1 px-4 py-3">
        <h2 className={cn('text-sm font-semibold', state === 'waiting' && 'text-muted-foreground')}>
          {number}. {title}
        </h2>
        {state && <StepWord state={state} word={word} />}
      </div>
      {children && <div className={cn(!flush && 'px-4 pb-4')}>{children}</div>}
    </section>
  );
}
