import { Scroller } from '@/components/Scroller';
import type { ScalingTargetsView, TargetView } from '@/lib/scalingTargets';
import { RESOURCE_LABELS } from '@/lib/tailoringDetail';
import { pluralCount } from '@/lib/format';
import { cn } from '@/lib/utils';
import { Eyebrow, Pill } from '../ops';
import { InlineNote, Section } from './primitives';

const th = 'px-3 pb-2 text-left text-xs font-medium text-muted-foreground';
const td = 'px-3 py-2 align-baseline';
const mono = 'whitespace-nowrap font-mono tabular-nums';

function Target({ target: t }: { target: TargetView }) {
  return (
    <li className="flex min-w-0 flex-col gap-1.5 py-3 first:pt-0 last:pb-0 sm:flex-row sm:gap-6">
      <div className="min-w-0 sm:w-[15rem] sm:shrink-0">
        <div className="text-13 font-medium text-foreground">
          {RESOURCE_LABELS[t.resource] ?? t.resource}
          {t.container && (
            <span className="font-normal text-muted-foreground">
              {' of container '}
              <span className="font-mono [overflow-wrap:anywhere]">{t.container}</span>
            </span>
          )}
        </div>
        <div className="mt-0.5 text-xs text-muted-foreground [overflow-wrap:anywhere]">{t.autoscaler}</div>
      </div>
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1">
          <span className="font-mono text-sm tabular-nums">
            <span className={t.after ? 'text-muted-foreground' : 'text-foreground'}>{t.before}</span>
            {t.base && <span className="text-xs text-muted-foreground"> {t.base}</span>}
            {t.after && (
              <>
                <span aria-hidden className="px-1.5 text-muted-foreground">
                  →
                </span>
                <span className="sr-only"> to </span>
                <span className="text-foreground">{t.after}</span>
              </>
            )}
          </span>
          <Pill tone={t.state.tone}>{t.state.label}</Pill>
        </div>
        {t.reason && <p className="mt-1 text-13 text-muted-foreground [overflow-wrap:anywhere]">{t.reason}</p>}
      </div>
    </li>
  );
}

function Saving({ label, value, good, note }: { label: string; value: string; good: boolean; note?: string }) {
  return (
    <div>
      <dt className="text-xs text-muted-foreground">{label}</dt>
      <dd className={cn('font-mono text-base tabular-nums', good ? 'text-good' : 'text-foreground')}>{value}</dd>
      {note && <dd className="text-xs text-muted-foreground">{note}</dd>}
    </div>
  );
}

function Savings({ view: { savings, cost, replicas } }: { view: ScalingTargetsView }) {
  const instead = (recommended?: string) => recommended && `instead of ${recommended} with the recommendation`;
  const more = savings.some((s) => s.extra) || cost?.extra !== undefined;
  const compared = savings.some((s) => s.recommended !== undefined);
  return (
    <div className="shrink-0 lg:w-[17rem] lg:border-l lg:border-border lg:pl-6">
      <Eyebrow>Requests with the conversion</Eyebrow>
      {more && <p className="mt-1 text-13 text-foreground">Converting requests more than the recommendation. In return, pods aren’t added earlier than now.</p>}
      <dl className="mt-1.5 flex flex-col gap-2">
        {savings.map((s) => (
          <Saving key={s.resource} label={RESOURCE_LABELS[s.resource]} value={s.converted} good={s.lower && !s.extra} note={s.extra ? `${s.recommended} with the recommendation, so ${s.extra}` : instead(s.recommended)} />
        ))}
        {cost &&
          (cost.extra ? (
            <Saving label="Cost a month, CPU and memory" value={cost.extra} good={false} note="compared with the recommendation" />
          ) : (
            <Saving label="Net savings a month, CPU and memory" value={cost.converted} good={false} note={instead(cost.recommended)} />
          ))}
      </dl>
      {replicas !== undefined && (
        <p className="mt-2 text-xs text-muted-foreground">
          Requests compared with now, for {pluralCount(replicas, 'pod')} together.{compared && ' This replaces the recommendation and isn’t added to it.'}
        </p>
      )}
      {more && (
        <p className="mt-1.5 text-xs text-muted-foreground">
          The recommendation keeps the percentage, so pods are then added earlier. What these pods request isn’t counted here.
        </p>
      )}
    </div>
  );
}

/** The CPU and memory targets of the autoscalers, and what replacing percentages with fixed values would allow. */
export function ScalingTargetsCard({ view }: { view: ScalingTargetsView }) {
  const { targets, values, savings, note } = view;
  const containers = new Set(values.map((v) => v.container)).size > 1;
  return (
    <Section
      id="scaling-targets"
      title="Scaling targets"
      description="A percentage target refers to the request, so a lower request makes the autoscaler add pods earlier. With a fixed value, pods are added at practically the same usage as now."
    >
      <div className="flex flex-col gap-5 lg:flex-row lg:gap-6">
        <ul aria-label="Scaling targets" className="min-w-0 flex-1 divide-y divide-border">
          {targets.map((t) => (
            <Target key={t.key} target={t} />
          ))}
        </ul>
        {savings.length > 0 && <Savings view={view} />}
      </div>
      {values.length > 0 && (
        <Scroller className="-mx-3 mt-4 border-t border-border pt-3">
          <table className="w-full min-w-[30rem] text-13">
            <thead>
              <tr>
                {containers && <th className={th}>Container</th>}
                <th className={th}>Resource</th>
                <th className={th}>Now</th>
                <th className={th}>Recommended</th>
                <th className={th}>With the conversion</th>
              </tr>
            </thead>
            <tbody>
              {values.map((v) => (
                <tr key={v.key} className="border-t border-border">
                  {containers && <td className={cn(td, 'max-w-[14rem] truncate font-mono text-xs')} title={v.container}>{v.container}</td>}
                  <td className={cn(td, 'whitespace-nowrap text-muted-foreground')}>{v.label}</td>
                  <td className={cn(td, mono, 'text-muted-foreground')}>{v.current}</td>
                  <td className={cn(td, mono, 'text-muted-foreground')}>{v.recommended}</td>
                  <td className={cn(td, mono, 'text-foreground')}>{v.converted}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </Scroller>
      )}
      {note && <InlineNote className="mt-4">{note}</InlineNote>}
    </Section>
  );
}
