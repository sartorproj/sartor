import { AlertTriangle, Info } from 'lucide-react';
import { RESOURCE_LABELS, type FitCell, type FitModel } from '@/lib/tailoringDetail';
import type { ScalingPointShift } from '@/lib/scaling';
import { cn } from '@/lib/utils';
import { Eyebrow } from '../ops';
import { CONTROLLER_CELL, CONTROLLER_TEXT } from './controllerStyles';

const EVIDENCE_CLASSES = {
  cpu: 'border-busiest/30 bg-busiest/10 text-busiest',
  memory: 'border-vpa/30 bg-vpa/10 text-vpa',
} as const;

function Cell({ cell, className }: { cell: FitCell; className?: string }) {
  return (
    <div className={cn('min-w-0 rounded-md border px-3 py-2', CONTROLLER_CELL[cell.tone], className)}>
      <div className="flex min-w-0 flex-wrap items-baseline gap-x-1.5 text-13 font-semibold">
        <span className={CONTROLLER_TEXT[cell.tone]}>{cell.controller}</span>
        {cell.unchanged && <span className="text-xs font-normal text-muted-foreground">unchanged</span>}
        {cell.extra && <span className="min-w-0 truncate font-mono text-xs font-normal text-muted-foreground" title={cell.extra}>{cell.extra}</span>}
      </div>
      {cell.detail && <div className="mt-0.5 text-xs text-muted-foreground [overflow-wrap:anywhere]">{cell.detail}</div>}
    </div>
  );
}

export const ADVICE_ONLY = 'Advice only · Sartor won’t change autoscalers';

function AdviceTag() {
  return <span className="inline-block whitespace-nowrap rounded border border-border px-1.5 py-0.5 text-xs text-muted-foreground">{ADVICE_ONLY}</span>;
}

/** Who adjusts CPU and memory today, and who the last analysis suggests: a before/after grid. */
export const NO_SUGGESTION_NOTE = 'The last analysis has no autoscaling suggestion.';

export function AutoscalingFitSection({
  model,
  conflicts,
  shift,
  loading,
  note = NO_SUGGESTION_NOTE,
}: {
  model: FitModel;
  conflicts: string[];
  shift?: ScalingPointShift;
  loading?: boolean;
  /** Shown in place of the suggestions when there are none. */
  note?: string;
}) {
  const pending = loading && !model.available;
  return (
    <section id="autoscaling" aria-labelledby="autoscaling-title" className="min-w-0 rounded-lg border border-border bg-card px-5 py-4">
      <div className="flex flex-col gap-4 lg:flex-row lg:items-stretch">
        <div className="shrink-0 lg:w-[130px]">
          <h2 id="autoscaling-title">
            <Eyebrow>Autoscaling fit</Eyebrow>
          </h2>
          <p className="mt-1 text-xs leading-4 text-muted-foreground">Who controls what</p>
        </div>

        <div className="grid min-w-0 flex-1 grid-cols-[minmax(0,1fr)_1rem_minmax(0,1fr)] items-center gap-x-3 gap-y-2 sm:grid-cols-[3.5rem_minmax(0,1fr)_1rem_minmax(0,1fr)]">
          <span className="hidden sm:block" />
          <span className="text-xs text-muted-foreground">Today</span>
          <span />
          <span className="text-xs text-muted-foreground">Suggested</span>
          {model.rows.map((row) => (
            <div key={row.resource} className="contents">
              <span className="col-span-3 -mb-1 text-xs text-muted-foreground sm:col-span-1 sm:mb-0 sm:text-right">{RESOURCE_LABELS[row.resource]}</span>
              <Cell cell={row.today} className={model.available ? undefined : 'col-span-3 sm:col-span-1'} />
              {row.suggested && (
                <>
                  <span aria-hidden className="text-center text-muted-foreground">
                    →
                  </span>
                  <Cell cell={row.suggested} />
                </>
              )}
              {!row.suggested &&
                (model.available ? (
                  <>
                    <span />
                    <div className="self-stretch rounded-md border border-dashed border-border px-3 py-2 text-xs text-muted-foreground">
                      No suggestion for {RESOURCE_LABELS[row.resource].toLowerCase()}
                    </div>
                  </>
                ) : null)}
            </div>
          ))}
          {!model.available && (
            // Two resource rows: the note fills the Suggested column beside them.
            <div
              role="status"
              className="col-span-3 self-stretch rounded-md border border-dashed border-border px-3 py-2 text-xs text-muted-foreground sm:col-span-2 sm:col-start-3 sm:row-span-2 sm:row-start-2"
            >
              {pending ? 'Loading suggestions…' : note}
            </div>
          )}
          <p className="col-span-3 mt-1 text-xs sm:col-span-4 text-muted-foreground [overflow-wrap:anywhere]">{model.replicas}</p>
        </div>

        <div className="flex min-w-0 flex-col justify-center gap-2 border-border lg:w-[32%] lg:border-l lg:pl-4">
          {model.available ? (
            <>
              <div className="text-13 font-medium text-good [overflow-wrap:anywhere]">{model.headline}</div>
              {model.evidence.length > 0 && (
                <ul aria-label="Evidence" className="flex flex-wrap gap-1.5">
                  {model.evidence.map((e, i) => (
                    <li key={i} className={cn('rounded-full border px-2 py-0.5 text-xs', EVIDENCE_CLASSES[e.resource])}>
                      {e.text}
                    </li>
                  ))}
                </ul>
              )}
              <div className="text-xs text-muted-foreground">
                {model.why && <span className="text-muted-foreground">Why: {model.why} </span>}
                <AdviceTag />
              </div>
            </>
          ) : (
            <div className="text-xs text-muted-foreground">
              {pending
                ? 'Loading suggestions…'
                : model.reported
                  ? 'Today’s owners come from the autoscalers Sartor detected.'
                  : 'This server does not report autoscalers, so today’s owners are unknown.'}
            </div>
          )}
        </div>
      </div>

      {(conflicts.length > 0 || shift) && (
        <ul className="mt-3 flex flex-col gap-1 border-t border-border pt-3 text-xs">
          {conflicts.map((c, i) => (
            <li key={i} className="flex items-start gap-2 text-warn">
              <AlertTriangle aria-hidden className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span className="min-w-0 [overflow-wrap:anywhere]">
                <b className="font-semibold">Autoscaler conflict: </b>
                <span className="text-muted-foreground">{c}</span>
              </span>
            </li>
          ))}
          {shift && (
            <li className={cn('flex items-start gap-2', shift.expected ? 'text-foreground' : 'text-warn')}>
              {shift.expected ? <Info aria-hidden className="mt-0.5 h-3.5 w-3.5 shrink-0" /> : <AlertTriangle aria-hidden className="mt-0.5 h-3.5 w-3.5 shrink-0" />}
              <span className="min-w-0 [overflow-wrap:anywhere]">
                <b className="font-semibold">Pods are added at a different usage: </b>
                <span className="text-muted-foreground">{shift.text}</span>
              </span>
            </li>
          )}
        </ul>
      )}
    </section>
  );
}
