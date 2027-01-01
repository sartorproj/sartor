import { isFiniteNumber, MINUS, pluralCount, type Tone } from './format';
import { formatMoney } from './pricing';
import type { Schemas } from './v2/client';

type Forecast = Schemas['ScalingForecast'];
type Series = Schemas['ScalingForecastSeries'];
type Replay = Schemas['ForecastReplay'];

export const NOTHING_SCALES = 'Nothing scales on this forecast. Sartor only shows what it would do; KEDA goes on as before. The setting “Forecast of the load” can let KEDA scale on it.';

const STATES: Record<Schemas['ForecastState'], { label: string; tone: Tone; text: string }> = {
  checking: { label: 'First check to come', tone: 'info', text: 'Sartor hasn’t tested a forecast for this workload yet. That happens once a day.' },
  notCovered: { label: 'Not possible', tone: 'neutral', text: 'Something about the workload or its cluster has to change first.' },
  waiting: { label: 'Waiting', tone: 'info', text: 'Something is still missing that can come by itself.' },
  notGoodEnough: { label: 'Not good enough', tone: 'warn', text: 'The last check on past load failed. Sartor checks again every day.' },
  ready: { label: 'Good enough', tone: 'good', text: 'On the load of the last week, the forecast passed all checks.' },
  paused: { label: 'Paused', tone: 'warn', text: 'The forecast was good enough before, but is now more than 10 percentage points over a limit. It counts again once all checks pass.' },
};

/** For a reason without a message. */
const REASONS: Record<string, string> = {
  NoAgent: 'The cluster has no agent.',
  AgentTooOld: 'The agent in the cluster is too old.',
  NoKeda: 'KEDA isn’t installed in the cluster.',
  KedaTooOld: 'The KEDA in the cluster is too old.',
  PlainHPA: 'An HPA without KEDA scales the workload. A forecast needs a ScaledObject.',
  ScalesToZero: 'The workload scales to zero, and a forecast could keep it awake.',
  HasFormula: 'The ScaledObject has its own formula, which would ignore a forecast.',
  Paused: 'The ScaledObject is paused.',
  SeveralAutoscalers: 'More than one autoscaler scales the workload.',
  FixedReplicas: 'The minimum and maximum number of pods are the same.',
  NoCPUTrigger: 'The ScaledObject has no CPU trigger, and only CPU load is forecast.',
  Constrained: 'The pods are throttled or run out of memory, so their usage doesn’t show what they need.',
  NotEnoughHistory: 'There isn’t enough history yet.',
  NoRepeatingPattern: 'The load doesn’t repeat daily or weekly.',
  NotAccurate: 'The forecast was too far off.',
  NoGain: 'The forecast would hardly have helped.',
  TooManyExtraPods: 'The forecast would have cost too many pod hours.',
  StartsTooSlowly: 'New pods take too long to get ready.',
  RequestNotConfirmed: 'The numbers of the autoscaler don’t confirm yet which request the target refers to.',
  MetricsUnavailable: 'The usage can’t be read right now.',
};

const METHODS: Record<Schemas['ForecastMethod'], string> = { sameTime: 'same time in the last two weeks', sarima: 'SARIMA' };

/** Newer servers can have values that the UI doesn't know. */
export const known = <T>(map: Record<string, T>, key: string): T | undefined => (Object.hasOwn(map, key) ? map[key] : undefined);

/** A forecast that is ready can go over a limit by this many percentage points before it is paused. */
const TOLERANCE = 10;

/** Which limits a forecast is over although it still counts as good enough, and why it does. */
export function overLimitText({ state, errorPercent, limits, replay }: Pick<Forecast, 'state' | 'errorPercent' | 'limits' | 'replay'>): string | undefined {
  if (state !== 'ready') return undefined;
  const over = [
    { name: 'average error', value: errorPercent, limit: limits.maxErrorPercent },
    { name: 'extra pod hours', value: replay?.extraPodHoursPercent, limit: limits.maxExtraPodHoursPercent },
  ].flatMap(({ name, value, limit }) => (isFiniteNumber(value) && value > limit ? [{ name, limit }] : []));
  if (over.length === 0) return undefined;
  const stop = over.map(({ name, limit }) => `above ${limit + TOLERANCE}% ${name}`).join(' or ');
  return `Over the limit for ${over.map((o) => o.name).join(' and ')}, but only a little. A forecast that has passed all checks pauses only when it is more than ${TOLERANCE} percentage points over, so ${stop}.`;
}

export const forecastState = (state: string) => known(STATES, state) ?? { label: state, tone: 'neutral' as const, text: '' };
export const reasonText = ({ code, message }: Schemas['ForecastReason']): string => message || (known(REASONS, code) ?? code);
export const methodText = (method: string | undefined): string | undefined => method && (known(METHODS, method) ?? method);

export const percent = (value: number): string => `${Math.abs(value) < 10 ? Number(value.toFixed(1)) : Math.round(value)}%`.replace('-', MINUS);
const hours = (value: number) => (value < 10 ? value.toFixed(1) : Math.round(value).toLocaleString());
const day = (time: string) => new Date(time).toLocaleDateString(undefined, { month: 'short', day: 'numeric' });

export const badMinutesText = (r: Replay): string => `${r.badMinutesBefore.toLocaleString()} → ${r.badMinutesAfter.toLocaleString()} min`;
export const extraText = (r: Replay): string => `${r.extraPodHoursPercent > 0 ? '+' : ''}${percent(r.extraPodHoursPercent)}`;

export interface ForecastTile {
  label: string;
  value: string;
  note?: string;
  tone?: 'good' | 'warn';
}

export function forecastTiles({ errorPercent, limits, replay, lead, pods }: Forecast): ForecastTile[] {
  const tiles: ForecastTile[] = [];
  const over = (value: number, limit: number) => (value > limit ? 'warn' : undefined);
  if (replay) {
    tiles.push({
      label: 'Time with too few pods',
      value: badMinutesText(replay),
      note: 'without and with the forecast',
      tone: replay.badMinutesAfter < replay.badMinutesBefore ? 'good' : undefined,
    });
    tiles.push({
      label: 'Extra pod hours',
      value: extraText(replay),
      note: `${hours(replay.podHoursBefore)} → ${hours(replay.podHoursAfter)}, limit ${limits.maxExtraPodHoursPercent}%`,
      tone: over(replay.extraPodHoursPercent, limits.maxExtraPodHoursPercent),
    });
  }
  const cost = replay?.extraCost;
  if (cost) tiles.push({ label: 'Cost of the extra pods', value: `${formatMoney(cost.perMonth, cost.currency)} a month`, note: cost.perMonth < 0 ? 'less than without the forecast' : 'with the requests they have now' });
  if (isFiniteNumber(errorPercent)) tiles.push({ label: 'Average error', value: percent(errorPercent), note: `limit ${limits.maxErrorPercent}%`, tone: over(errorPercent, limits.maxErrorPercent) });
  if (lead) tiles.push({ label: 'Looks ahead', value: `${lead.minutes} min`, note: leadNote(lead) });
  if (isFiniteNumber(pods)) tiles.push({ label: 'Pods by the forecast', value: String(pods), note: 'needed now or within that time' });
  return tiles;
}

function leadNote({ source, pods, waitedForNode }: NonNullable<Forecast['lead']>): string {
  if (source !== 'measured') return 'assumed, too few starts measured';
  return `from ${pluralCount(pods, 'pod start')}${waitedForNode > 0 ? `, ${waitedForNode} waited for a node` : ''}`;
}

export function forecastFootnote({ replay, method, checkedAt, forecastAt }: Forecast): string {
  const at = (time: string) => new Date(time).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });
  return [
    replay && `Calculated from the measured load from ${day(replay.from)} to ${day(replay.to)}.`,
    method && `Method: ${methodText(method)}.`,
    checkedAt && `Last check: ${at(checkedAt)}.`,
    forecastAt && `Last forecast: ${at(forecastAt)}.`,
  ]
    .filter(Boolean)
    .join(' ');
}

export interface LoadRow {
  /** In milliseconds. */
  time: number;
  measured?: number | null;
  measuredPods?: number | null;
  forecast?: number | null;
  forecastPods?: number | null;
}

const GAP_MS = 15 * 60_000;

/** Times without data are left out by the API, so a row without values keeps the line from bridging them. */
function withBreaks(rows: LoadRow[], empty: Partial<LoadRow>): LoadRow[] {
  return rows.flatMap((row, i) => (i > 0 && row.time - rows[i - 1].time > GAP_MS ? [{ time: rows[i - 1].time + 1, ...empty }, row] : [row]));
}

export function loadRows({ measured, forecast }: Series): LoadRow[] {
  const byTime = (a: LoadRow, b: LoadRow) => a.time - b.time;
  return [
    ...withBreaks(measured.map((p) => ({ time: Date.parse(p.time), measured: p.cpuCores, measuredPods: p.pods, forecast: p.forecastCpuCores ?? null })).sort(byTime), { measured: null, measuredPods: null, forecast: null }),
    ...withBreaks(forecast.map((p) => ({ time: Date.parse(p.time), forecast: p.cpuCores, forecastPods: p.podsAhead })).sort(byTime), { forecast: null, forecastPods: null }),
  ].sort(byTime);
}

/** Full local hours, so that midnight is one of them. */
export function hourTicks(from: number, to: number, step: number): number[] {
  const ticks: number[] = [];
  const at = new Date(from);
  at.setHours(0, 0, 0, 0);
  for (; at.getTime() <= to; at.setHours(at.getHours() + step)) if (at.getTime() >= from) ticks.push(at.getTime());
  return ticks;
}

export interface CheckRow {
  time: number;
  error?: number | null;
  extra?: number | null;
  errorLimit?: number | null;
  extraLimit?: number | null;
  check?: Series['checks'][number];
}

const DAY_MS = 24 * 3600_000;

/** Oldest first, with a break where days have no check. */
export function checkRows(checks: Series['checks']): CheckRow[] {
  const rows = checks.map((check) => ({ time: Date.parse(check.day), error: check.errorPercent ?? null, extra: check.replay?.extraPodHoursPercent ?? null, errorLimit: check.limits.maxErrorPercent, extraLimit: check.limits.maxExtraPodHoursPercent, check })).sort((a, b) => a.time - b.time);
  return rows.flatMap((row, i): CheckRow[] => (i > 0 && row.time - rows[i - 1].time > DAY_MS ? [{ time: rows[i - 1].time + 1, error: null, extra: null, errorLimit: null, extraLimit: null }, row] : [row]));
}

/** Days are in UTC. */
export const dayText = (time: number | string): string => new Date(time).toLocaleDateString(undefined, { month: 'short', day: 'numeric', timeZone: 'UTC' });
