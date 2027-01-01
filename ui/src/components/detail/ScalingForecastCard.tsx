import type { ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { OpenPullRequest } from '@/lib/forecastTrigger';
import { isFiniteNumber } from '@/lib/format';
import type { WorkloadRef } from '@/lib/paths';
import { badMinutesText, checkRows, dayText, extraText, forecastFootnote, forecastState, forecastTiles, NOTHING_SCALES, overLimitText, percent, reasonText } from '@/lib/scalingForecast';
import { isUnavailable, type Schemas } from '@/lib/v2/client';
import { scalingForecastQuery } from '@/lib/v2/queries';
import { cn } from '@/lib/utils';
import { Pill } from '../ops';
import { Button } from '../ui/button';
import { ForecastTrigger } from './ForecastTrigger';
import { InlineNote, Section } from './primitives';
import { ChecksChart, LoadChart } from './ScalingForecastCharts';
import { errorMessage } from './usageQueries';

const th = 'px-3 pb-2 text-left text-xs font-medium text-muted-foreground';
const td = 'whitespace-nowrap px-3 py-1.5 align-baseline';

function Part({ title, text, children }: { title: string; text: string; children: ReactNode }) {
  return (
    <div className="mt-5 border-t border-border pt-4">
      <h3 className="text-13 font-semibold">{title}</h3>
      <p className="mb-3 mt-0.5 text-xs text-muted-foreground">{text}</p>
      {children}
    </div>
  );
}

function ChecksTable({ checks }: { checks: Schemas['ScalingForecastSeries']['checks'] }) {
  return (
    <details className="mt-3">
      <summary className="cursor-pointer text-13 text-muted-foreground hover:text-foreground">All checks</summary>
      <div tabIndex={0} role="group" aria-label="All checks" className="-mx-3 mt-3 max-h-80 overflow-auto">
        <table className="w-full min-w-[40rem] text-13">
          <thead>
            <tr>
              {['Day (UTC)', 'Result', 'Error / limit', 'Too few pods', 'Extra pod hours / limit', 'Why'].map((h) => (
                <th key={h} className={th}>
                  {h}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {checks.map((c) => {
              const state = forecastState(c.state);
              return (
                <tr key={c.day} className="border-t border-border">
                  <td className={td}>{dayText(c.day)}</td>
                  <td className={td}>
                    <Pill tone={state.tone}>{state.label}</Pill>
                  </td>
                  <td className={cn(td, 'font-mono tabular-nums')}>{isFiniteNumber(c.errorPercent) ? `${percent(c.errorPercent)} / ${c.limits.maxErrorPercent}%` : '—'}</td>
                  <td className={cn(td, 'font-mono tabular-nums')}>{c.replay ? badMinutesText(c.replay) : '—'}</td>
                  <td className={cn(td, 'font-mono tabular-nums')}>{c.replay ? `${extraText(c.replay)} / ${c.limits.maxExtraPodHoursPercent}%` : '—'}</td>
                  <td className="min-w-[14rem] px-3 py-1.5 align-baseline text-muted-foreground [overflow-wrap:anywhere]">{c.reasons.map(reasonText).join(' ') || overLimitText(c)}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </details>
  );
}

function Series({ target }: { target: WorkloadRef }) {
  const { data, error, isPending, refetch, dataUpdatedAt } = useQuery(scalingForecastQuery(target));
  if (isPending) return <div role="status" aria-label="Loading the forecast" className="mt-5 h-[200px] animate-pulse rounded-md bg-muted/60" />;
  if (!data) {
    if (isUnavailable(error)) return null;
    return (
      <p role="alert" className="mt-5 flex flex-wrap items-center gap-3 text-13 text-bad [overflow-wrap:anywhere]">
        Could not load the forecast: {errorMessage(error)}
        <Button variant="outline" size="sm" onClick={() => refetch()}>
          Retry
        </Button>
      </p>
    );
  }
  const earlier = data.measured.some((p) => isFiniteNumber(p.forecastCpuCores));
  const measuredChecks = checkRows(data.checks).filter((r) => isFiniteNumber(r.error) || isFiniteNumber(r.extra)).length;
  return (
    <>
      {data.measured.length + data.forecast.length > 0 ? (
        <Part title="Measured and forecast load" text={`CPU of all pods together, for the day before the last forecast and the 24 hours after it.${earlier ? ' For the past, it shows what was forecast early enough to start pods in time.' : ''}`}>
          <LoadChart series={data} now={dataUpdatedAt} />
        </Part>
      ) : (
        <p className="mt-5 text-13 text-muted-foreground">There is no forecast to show yet.</p>
      )}
      {data.checks.length > 0 && (
        <Part title="Accuracy over time" text="Every day, Sartor replays the last week as if it had forecast it. Lower is better.">
          {measuredChecks > 1 && <ChecksChart checks={data.checks} />}
          <ChecksTable checks={data.checks} />
        </Part>
      )}
    </>
  );
}

/** Whether a forecast of the load could start pods early enough. */
export function ScalingForecastCard({ target, forecast, pullRequest }: { target: WorkloadRef; forecast: Schemas['ScalingForecast']; pullRequest?: OpenPullRequest }) {
  const state = forecastState(forecast.state);
  const over = overLimitText(forecast);
  const tiles = forecastTiles(forecast);
  const footnote = forecastFootnote(forecast);
  return (
    <Section
      id="scaling-forecast"
      title="Scaling forecast"
      description="Could pods be started before the load arrives? Sartor forecasts the CPU load and tests the forecast on past load."
      actions={<Pill tone={state.tone}>{state.label}</Pill>}
    >
      {forecast.trigger && <ForecastTrigger trigger={forecast.trigger} pullRequest={pullRequest} />}
      {forecast.mode === 'show' && !forecast.trigger && <InlineNote className="mb-4">{NOTHING_SCALES}</InlineNote>}
      {(over ?? state.text) && <p className="text-13">{over ?? state.text}</p>}
      {forecast.reasons.length > 0 && (
        <ul aria-label="Reasons" className="mt-2 list-disc space-y-1 pl-5 text-13 text-muted-foreground">
          {forecast.reasons.map((r, i) => (
            <li key={`${r.code}-${i}`} className="[overflow-wrap:anywhere]">
              {reasonText(r)}
            </li>
          ))}
        </ul>
      )}
      {tiles.length > 0 && (
        <dl className="mt-4 flex flex-wrap gap-px overflow-hidden rounded-md border border-border bg-border">
          {tiles.map((t) => (
            <div key={t.label} className="min-w-0 flex-1 basis-[8.5rem] bg-card px-3.5 py-2.5">
              <dt className="text-xs text-muted-foreground">{t.label}</dt>
              <dd className={cn('mt-0.5 font-mono text-base tabular-nums', t.tone === 'good' ? 'text-good' : t.tone === 'warn' ? 'text-warn' : 'text-foreground')}>{t.value}</dd>
              {t.note && <dd className="mt-0.5 text-xs text-muted-foreground">{t.note}</dd>}
            </div>
          ))}
        </dl>
      )}
      {footnote && <p className="mt-2 text-xs text-muted-foreground">{footnote}</p>}
      <Series target={target} />
    </Section>
  );
}
