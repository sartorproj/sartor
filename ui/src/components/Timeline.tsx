import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router';
import { CircleAlert, CircleCheck, Circle, ExternalLink, History, TriangleAlert } from 'lucide-react';
import { TONE_TEXT, type Tone } from '@/lib/format';
import { eventTime, layoutEvents, linePath, stepsWithin, timelineEntries, timeTicks, valueTicks, visibleGaps, type ChartPoint, type TimelineEvent, type TimelineRow } from '@/lib/timeline';
import { cn } from '@/lib/utils';
import { State } from './State';
import { Popover, PopoverContent, PopoverTrigger } from './ui/popover';

// Opaque, so that the lines of the axis don't cross the words.
const MARK_TONES: Record<Tone, string> = {
  bad: 'border-bad/40 bg-[color-mix(in_srgb,var(--color-bad)_12%,var(--color-panel))] text-bad',
  warn: 'border-warn/40 bg-[color-mix(in_srgb,var(--color-warn)_12%,var(--color-panel))] text-warn',
  info: 'border-info/40 bg-[color-mix(in_srgb,var(--color-info)_12%,var(--color-panel))] text-info',
  good: 'border-good/40 bg-[color-mix(in_srgb,var(--color-good)_12%,var(--color-panel))] text-good',
  neutral: 'border-line bg-muted text-foreground',
};

/** Stripes for the time in which nobody was watching. */
const HATCHED = 'bg-[repeating-linear-gradient(135deg,var(--color-line)_0_1px,transparent_1px_6px)]';

export interface TimelineChart {
  /** What the line is: "Memory of the busiest pod". */
  label: string;
  points: ChartPoint[];
  /** Kept until the next point. */
  limit?: ChartPoint[];
  /** Says when a limit is known for one moment only, and can have been another one before. */
  limitName?: string;
  /** As the limit. */
  request?: ChartPoint[];
  format: (value: number) => string;
}

function useWidth(initial: number) {
  const ref = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(initial);
  useEffect(() => {
    const element = ref.current;
    if (!element || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(([entry]) => setWidth(Math.max(1, Math.round(entry.contentRect.width))));
    observer.observe(element);
    return () => observer.disconnect();
  }, []);
  return [ref, width] as const;
}

function EventLink({ event }: { event: TimelineEvent }) {
  const className = 'font-medium text-primary hover:underline';
  if (event.to) return <Link to={event.to} className={className}>{event.label}</Link>;
  if (event.href) {
    return (
      <a href={event.href} target="_blank" rel="noreferrer" className={className}>
        {event.label}
        <ExternalLink aria-hidden className="ml-1 inline size-3" />
        <span className="sr-only"> (opens in a new tab)</span>
      </a>
    );
  }
  return <span className="font-medium">{event.label}</span>;
}

const CHART_HEIGHT = 150;
const POPOVER_EVENTS = 50;
/** How many more events the list shows at once. All of a busy month would make the page hang. */
const MORE_EVENTS = 200;

function Chart({ chart, from, to, width, focus }: { chart: TimelineChart; from: number; to: number; width: number; focus?: number }) {
  const x = (time: number) => ((time - from) / (to - from)) * width;
  const points = chart.points.filter((p) => p.time >= from && p.time <= to);
  const lines = [
    { name: 'limit', steps: stepsWithin(chart.limit ?? [], from, to), color: 'var(--color-foreground)', dashes: '5 4' },
    { name: 'request', steps: stepsWithin(chart.request ?? [], from, to), color: 'var(--color-primary)', dashes: '2 3' },
  ].map((line) => ({ ...line, last: line.steps.at(-1)?.value ?? undefined }));
  const [limit, request] = lines;
  const same = limit.last !== undefined && limit.last === request.last;
  const values = [...points, ...limit.steps, ...request.steps].flatMap((p) => (p.value === null ? [] : [p.value]));
  const ticks = valueTicks(values.reduce((a, b) => Math.max(a, b), 0));
  const top = ticks[ticks.length - 1];
  const y = (value: number) => CHART_HEIGHT - 4 - (value / top) * (CHART_HEIGHT - 16);
  const newest = points.filter((p) => p.value !== null).at(-1);
  const summary = [
    chart.label,
    newest && `now ${chart.format(newest.value!)}`,
    points.some((p) => p.value !== null) && `highest ${chart.format(points.reduce((a, p) => Math.max(a, p.value ?? 0), 0))}`,
    ...lines.map(({ name, last }) => last !== undefined && `${name} ${chart.format(last)}`),
  ].filter(Boolean).join(', ');
  return (
    <div className="relative" style={{ height: CHART_HEIGHT }}>
      <svg role="img" aria-label={summary} viewBox={`0 0 ${width} ${CHART_HEIGHT}`} preserveAspectRatio="none" className="absolute inset-0 size-full overflow-visible">
        {ticks.map((t) => (
          <line key={t} x1={0} x2={width} y1={y(t)} y2={y(t)} stroke="var(--color-border)" vectorEffect="non-scaling-stroke" />
        ))}
        {focus !== undefined && <line x1={x(focus)} x2={x(focus)} y1={0} y2={CHART_HEIGHT} stroke="var(--color-bad)" vectorEffect="non-scaling-stroke" />}
        <path d={linePath(points, x, y)} fill="none" stroke="var(--color-chart-usage)" strokeWidth={2} strokeLinejoin="round" vectorEffect="non-scaling-stroke" />
        {lines.map(({ name, steps, color, dashes }) => (
          <path key={name} d={linePath(steps, x, y, true)} fill="none" stroke={color} strokeWidth={1.5} strokeDasharray={dashes} vectorEffect="non-scaling-stroke" />
        ))}
      </svg>
      {ticks.map((t) => (
        <span key={t} aria-hidden className="absolute right-full -translate-y-1/2 whitespace-nowrap pr-2 text-xs tabular-nums text-muted-foreground" style={{ top: y(t) }}>
          {chart.format(t)}
        </span>
      ))}
      {/* The limit above its line and the request below, because they are often close. */}
      {limit.last !== undefined && (
        <span aria-hidden className="absolute right-1 whitespace-nowrap rounded bg-panel px-1 text-xs font-medium" style={{ top: Math.max(0, y(limit.last) - 20) }}>
          {same ? 'Request and limit' : (chart.limitName ?? 'Limit')} {chart.format(limit.last)}
        </span>
      )}
      {request.last !== undefined && !same && (
        <span aria-hidden className="absolute right-1 whitespace-nowrap rounded bg-panel px-1 text-xs font-medium text-primary" style={{ top: Math.min(CHART_HEIGHT - 16, y(request.last) + 3) }}>
          Request {chart.format(request.last)}
        </span>
      )}
    </div>
  );
}

/**
 * What happened, by kind, all on the same axis of time: whoever looks for a cause sees what came
 * just before. The same events are in `EventList`, for screen readers and for reading; use both.
 */
export function Timeline({
  label,
  from,
  to,
  rows,
  chart,
  focus,
}: {
  /** What it is about: "Timeline of checkout-api". */
  label: string;
  /** In milliseconds. */
  from: number;
  to: number;
  rows: TimelineRow[];
  chart?: TimelineChart;
  /** The moment the page is about, as when the alert fired. */
  focus?: { time: number; label: string };
}) {
  const [track, width] = useWidth(900);
  const place = (time: number) => `${((time - from) / (to - from)) * 100}%`;
  const ticks = timeTicks(from, to, width);
  const focused = focus && focus.time >= from && focus.time <= to ? focus : undefined;
  const columns = 'grid grid-cols-[76px_minmax(0,1fr)] sm:grid-cols-[108px_minmax(0,1fr)]';
  if (!(to > from)) return null;
  return (
    <div role="group" aria-label={label} className="pr-4">
      {chart && (
        <div className={cn(columns, 'pt-2')}>
          <span className="sr-only">Usage</span>
          <div className="col-start-2">
            <p className="pb-1 text-xs text-muted-foreground">
              <span aria-hidden className="mr-1.5 inline-block h-0.5 w-4 bg-chart-usage align-middle" />
              {chart.label}
            </p>
            <Chart chart={chart} from={from} to={to} width={width} focus={focused?.time} />
          </div>
        </div>
      )}
      <div className="relative">
        {rows.map((row) => (
          <div key={row.id} role="group" aria-label={row.label} className={cn(columns, 'min-h-9 items-center border-t border-border pointer-coarse:min-h-12')}>
            <span className="pl-4 pr-2 text-13 text-muted-foreground">{row.label}</span>
            <div className="relative h-full">
              {visibleGaps(row.gaps ?? [], from, to).map((gap) => (
                <span
                  key={gap.from}
                  title={gap.reason}
                  className={cn('absolute inset-y-0 flex items-center justify-center overflow-hidden', HATCHED)}
                  style={{ left: place(gap.from), width: `calc(${place(gap.to)} - ${place(gap.from)})` }}
                >
                  {((gap.to - gap.from) / (to - from)) * width > 100 ? (
                    <span className="bg-panel px-1 text-xs text-muted-foreground">{gap.label ?? 'Not recorded'}</span>
                  ) : (
                    <span className="sr-only">{gap.label ?? 'Not recorded'}</span>
                  )}
                </span>
              ))}
              {row.state ? (
                <span className="absolute inset-0 flex items-center text-13 text-muted-foreground">{row.state}</span>
              ) : (
                layoutEvents(row.events, from, to, width).map((mark) => (
                  <Popover key={mark.events[0].id}>
                    {/* The exact times, because a mark near the end is moved in and others are joined. */}
                    {[...new Set(mark.events.map((e) => Math.round(((e.time - from) / (to - from)) * width)))].map((x) => (
                      <span key={x} aria-hidden className={cn('absolute bottom-0 h-1.5 w-0.5 -translate-x-1/2 bg-current', TONE_TEXT[mark.tone])} style={{ left: x }} />
                    ))}
                    <PopoverTrigger
                      aria-label={`${mark.label}, ${eventTime(mark.events[0].time)}`}
                      className={cn(
                        'absolute top-1/2 z-10 h-6 -translate-y-1/2 truncate rounded border px-2 text-left text-xs font-medium focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-ring pointer-coarse:h-11',
                        MARK_TONES[mark.tone],
                      )}
                      style={{ left: mark.left, width: mark.width }}
                    >
                      {mark.label}
                    </PopoverTrigger>
                    <PopoverContent align="start" aria-label={mark.label}>
                      <ul className="grid gap-3">
                        {mark.events.slice(0, POPOVER_EVENTS).map((event) => (
                          <li key={event.id}>
                            <EventLink event={event} />
                            <div className="text-xs text-muted-foreground">{eventTime(event.time)}</div>
                            {event.detail && <p className="mt-0.5">{event.detail}</p>}
                          </li>
                        ))}
                      </ul>
                      {mark.events.length > POPOVER_EVENTS && <p className="mt-3 text-13 text-muted-foreground">And {mark.events.length - POPOVER_EVENTS} more in the list.</p>}
                    </PopoverContent>
                  </Popover>
                ))
              )}
            </div>
          </div>
        ))}
        <div className={cn(columns, 'pointer-events-none absolute inset-0')} aria-hidden>
          <div ref={track} className="relative col-start-2">
            {focused && <span className="absolute inset-y-0 w-px bg-bad" style={{ left: place(focused.time) }} />}
          </div>
        </div>
      </div>
      <div className={cn(columns, 'border-t border-border')} aria-hidden>
        <div className="relative col-start-2 h-6">
          {ticks.map((tick) => {
            const at = ((tick.time - from) / (to - from)) * width;
            // Half of a label would be outside at the ends.
            if (at < 18 || at > width - 18) return null;
            return (
              <span key={tick.time} className="absolute top-1 -translate-x-1/2 whitespace-nowrap text-xs tabular-nums text-muted-foreground" style={{ left: at }}>
                {tick.label}
              </span>
            );
          })}
        </div>
      </div>
      {focused && <p className="sr-only">{`${focused.label}: ${eventTime(focused.time)}`}</p>}
    </div>
  );
}

const TONE_ICON: Record<Tone, typeof Circle> = { bad: CircleAlert, warn: TriangleAlert, info: Circle, good: CircleCheck, neutral: Circle };

/** The events of a timeline as text, newest first. */
export function EventList({ from, to, rows, limit = 50 }: { from: number; to: number; rows: TimelineRow[]; limit?: number }) {
  const [count, setCount] = useState(limit);
  const entries = timelineEntries(rows, from, to);
  if (entries.length === 0) {
    return (
      <State kind="empty" title="Nothing happened in this time">
        Choose a longer time to see what came before.
      </State>
    );
  }
  const shown = entries.slice(0, count);
  return (
    <>
      <ol>
        {shown.map(({ row, time, event, gap }) => {
          const Icon = event ? TONE_ICON[event.tone ?? 'neutral'] : History;
          return (
            <li key={event ? `${row}/${event.id}` : `${row}/gap/${time}`} className="grid grid-cols-[1rem_minmax(0,1fr)] gap-x-3 border-t border-border px-4 py-2.5 sm:grid-cols-[1rem_8rem_minmax(0,1fr)]">
              <Icon aria-hidden className={cn('mt-0.5 size-4', event ? TONE_TEXT[event.tone ?? 'neutral'] : 'text-muted-foreground')} />
              <time dateTime={new Date(time).toISOString()} className="text-13 tabular-nums text-muted-foreground">
                {eventTime(time)}
              </time>
              <div className="col-start-2 min-w-0 [overflow-wrap:anywhere] sm:col-start-3">
                {event ? <EventLink event={event} /> : <span className="font-medium">{gap!.label ?? 'Not recorded'} until {eventTime(gap!.to)}</span>}
                <span className="text-13 text-muted-foreground"> · {row}</span>
                {(event?.detail ?? gap?.reason) && <p className="text-13 text-muted-foreground">{event?.detail ?? gap?.reason}</p>}
              </div>
            </li>
          );
        })}
      </ol>
      {entries.length > shown.length && (
        <button type="button" onClick={() => setCount((n) => n + MORE_EVENTS)} className="w-full border-t border-border px-4 py-2.5 text-left font-medium text-primary hover:underline focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring pointer-coarse:min-h-11">
          {entries.length - shown.length <= MORE_EVENTS ? `Show all ${entries.length}` : `Show ${MORE_EVENTS} more of ${entries.length}`}
        </button>
      )}
    </>
  );
}
