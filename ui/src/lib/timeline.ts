import type { Tone } from './format';

export interface TimelineEvent {
  id: string;
  /** In milliseconds. */
  time: number;
  /** A few words that make sense alone: "Limit lowered, #512". */
  label: string;
  detail?: string;
  tone?: Tone;
  /** A page of the UI. */
  to?: string;
  /** Another site, for example the pull request. */
  href?: string;
}

export interface TimelineGap {
  from: number;
  to: number;
  /** A sentence: "The agent was not running." */
  reason?: string;
  /** "Not recorded" if absent. */
  label?: string;
}

export interface TimelineRow {
  id: string;
  label: string;
  events: TimelineEvent[];
  /** When nobody was watching. */
  gaps?: TimelineGap[];
  /** Why the row has nothing at all, as "Not connected". It then has no events. */
  state?: string;
}

/** One mark on the axis: an event, or several that would overlap. */
export interface TimelineMark {
  events: TimelineEvent[];
  label: string;
  tone: Tone;
  /** Where the time is, in pixels. */
  x: number;
  left: number;
  width: number;
}

const SEVERITY: Tone[] = ['bad', 'warn', 'info', 'good', 'neutral'];
const SPACE = 4;

export const worstTone = (events: TimelineEvent[]): Tone => SEVERITY.find((tone) => events.some((e) => (e.tone ?? 'neutral') === tone)) ?? 'neutral';

/** About how wide a label is with 12 px letters; too wide rather than too narrow. */
const labelWidth = (label: string) => Math.ceil(label.length * 6.8) + 18;

const clamp = (value: number, min: number, max: number) => Math.max(min, Math.min(value, max));

/**
 * Places the events of a row so that no two marks overlap. Those that would become one mark that says
 * how many there are, so a day with a hundred restarts stays readable.
 */
export function layoutEvents(events: TimelineEvent[], from: number, to: number, width: number): TimelineMark[] {
  if (!(to > from) || !(width > 0)) return [];
  const widest = Math.max(48, Math.min(220, width * 0.6));
  const sorted = events.filter((e) => e.time >= from && e.time <= to).sort((a, b) => a.time - b.time);
  // Groups are ranges of `sorted`, because copying the events of a group for each one it takes in is slow for many.
  const place = (start: number, end: number, same: boolean, severity: number) => {
    const [{ label: first, time }, count] = [sorted[start], end - start];
    const label = count === 1 ? first : same ? `${first}, ${count}×` : `${count} events`;
    const x = ((time - from) / (to - from)) * width;
    const w = Math.min(labelWidth(label), widest, width);
    return { start, end, same, severity, label, x, left: clamp(x, 0, width - w), width: w };
  };

  const marks: Array<ReturnType<typeof place>> = [];
  sorted.forEach((event, i) => {
    let next = place(i, i + 1, true, SEVERITY.indexOf(event.tone ?? 'neutral'));
    // A mark that took in another one can be wider and reach the one before it.
    for (let last = marks.at(-1); last && last.left + last.width + SPACE > next.left; last = marks.at(-1)) {
      marks.pop();
      next = place(last.start, next.end, last.same && next.same && sorted[last.start].label === sorted[next.start].label, Math.min(last.severity, next.severity));
    }
    marks.push(next);
  });
  return marks.map(({ start, end, severity, label, x, left, width }) => ({ events: sorted.slice(start, end), label, tone: SEVERITY[severity], x, left, width }));
}

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;
const STEPS = [MINUTE, 5 * MINUTE, 10 * MINUTE, 15 * MINUTE, 30 * MINUTE, HOUR, 2 * HOUR, 3 * HOUR, 6 * HOUR, 12 * HOUR, DAY, 2 * DAY, 7 * DAY, 14 * DAY, 30 * DAY];

export interface TimelineTick {
  time: number;
  label: string;
}

/** Round times of the place where the browser is, far enough apart to be read. */
export function timeTicks(from: number, to: number, width: number): TimelineTick[] {
  if (!(to > from) || !(width > 0)) return [];
  const step = STEPS.find((s) => (s / (to - from)) * width >= 72) ?? STEPS[STEPS.length - 1] * Math.ceil((to - from) / STEPS[STEPS.length - 1]);
  const start = new Date(from);
  start.setHours(0, 0, 0, 0);
  const ticks: TimelineTick[] = [];
  for (let i = 0; i < 10_000; i++) {
    // Days by the calendar, because one is an hour longer or shorter when the clocks change.
    const at = step >= DAY ? new Date(start.getFullYear(), start.getMonth(), start.getDate() + (i * step) / DAY) : new Date(start.getTime() + i * step);
    const time = at.getTime();
    if (time > to) break;
    if (time < from) continue;
    const midnight = at.getHours() === 0 && at.getMinutes() === 0;
    ticks.push({ time, label: midnight || step >= DAY ? at.toLocaleDateString(undefined, { month: 'short', day: 'numeric' }) : at.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' }) });
  }
  return ticks;
}

export const eventTime = (time: number) => new Date(time).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });

/** Only what is between two times, cut to them. */
export function visibleGaps(gaps: TimelineGap[], from: number, to: number): TimelineGap[] {
  return gaps.filter((g) => g.to > from && g.from < to && g.to > g.from).map((g) => ({ ...g, from: Math.max(g.from, from), to: Math.min(g.to, to) }));
}

export interface TimelineEntry {
  row: string;
  time: number;
  event?: TimelineEvent;
  gap?: TimelineGap;
}

/** All rows as one list, newest first. Gaps are part of it: silence isn't the same as "nothing happened". */
export function timelineEntries(rows: TimelineRow[], from: number, to: number): TimelineEntry[] {
  return rows
    .flatMap((row): TimelineEntry[] => [
      ...row.events.filter((e) => e.time >= from && e.time <= to).map((event) => ({ row: row.label, time: event.time, event })),
      ...visibleGaps(row.gaps ?? [], from, to).map((gap) => ({ row: row.label, time: gap.from, gap })),
    ])
    .sort((a, b) => b.time - a.time);
}

export interface ChartPoint {
  time: number;
  /** Null where nothing was measured: the line then has a hole. */
  value: number | null;
}

/** The steps of a limit or request in the time shown: the one before still applies at its start, and the last until its end. */
export function stepsWithin(steps: ChartPoint[], from: number, to: number): ChartPoint[] {
  const before = steps.filter((p) => p.time < from).at(-1);
  const within = [...(before ? [{ ...before, time: from }] : []), ...steps.filter((p) => p.time >= from && p.time <= to)];
  const last = within.at(-1);
  return last ? [...within, { ...last, time: to }] : [];
}

/** An SVG path. A `stepped` line keeps a value until the next one, as limits do. */
export function linePath(points: ChartPoint[], x: (time: number) => number, y: (value: number) => number, stepped = false): string {
  let path = '';
  let open = false;
  for (const { time, value } of points) {
    if (value === null || !Number.isFinite(value)) {
      open = false;
      continue;
    }
    const px = x(time).toFixed(1);
    const py = y(value).toFixed(1);
    path += !open ? `M${px} ${py}` : stepped ? `H${px}V${py}` : `L${px} ${py}`;
    open = true;
  }
  return path;
}

/** The top of an axis and the values on it: round numbers with room above the highest value. */
export function valueTicks(max: number, count = 3): number[] {
  if (!(max > 0) || !Number.isFinite(max)) return [0, 1];
  const raw = max / count;
  const magnitude = 10 ** Math.floor(Math.log10(raw));
  const step = [1, 2, 2.5, 5, 10].map((f) => f * magnitude).find((s) => s >= raw) ?? raw;
  const top = Math.ceil(max / step - 1e-9);
  return Array.from({ length: top + 1 }, (_, i) => +(i * step).toPrecision(12));
}
