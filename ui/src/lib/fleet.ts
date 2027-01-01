import {
  FLEET_WINDOWS,
  type FleetEvent,
  type FleetQuery,
  type FleetReport,
  type FleetResource,
  type FleetScope,
  type FleetValues,
  type FleetWindow,
} from './api';
import { changeTone, formatAmount, formatCompactAmount, formatCount, formatSignedAmount, isFiniteNumber, pluralCount, type Tone } from './format';
import { niceScale } from './usageSeries';
import { isFilterableValue } from './workloadQuery';

export type FleetResourceName = 'cpu' | 'memory';
export const FLEET_RESOURCES: readonly FleetResourceName[] = ['cpu', 'memory'];
export const FLEET_RESOURCE_LABELS: Record<FleetResourceName, string> = { cpu: 'CPU', memory: 'Memory' };

export const FLEET_SERIES = ['requested', 'recommended', 'limits', 'usage'] as const;
export type FleetSeriesName = (typeof FLEET_SERIES)[number];
export const FLEET_SERIES_LABELS: Record<FleetSeriesName, string> = {
  requested: 'Requested',
  recommended: 'Recommended',
  limits: 'Limits',
  usage: 'Average usage',
};

export const FLEET_SERIES_STYLE: Record<FleetSeriesName, { color: string; dash?: string }> = {
  requested: { color: 'var(--color-foreground)' },
  recommended: { color: 'var(--color-good)' },
  limits: { color: 'var(--color-warn)', dash: '3 3' },
  usage: { color: 'var(--color-chart-usage)' },
};

export const DEFAULT_FLEET_WINDOW: FleetWindow = '168h';
export const FLEET_WINDOW_OPTIONS = [
  { value: '168h', label: '7d' },
  { value: '336h', label: '14d' },
  { value: '720h', label: '30d' },
] as const;

const DAY = 86400;

/** The overview's filters, in the page URL under the names the server's query parameters use. */
export interface FleetViewState {
  window: FleetWindow;
  /** undefined until the user picks one. */
  scope?: FleetScope;
  clusters: string[];
  namespaces: string[];
}

function listParam(params: URLSearchParams, name: 'cluster' | 'namespace'): string[] {
  const values = params.getAll(name).flatMap((v) => v.split(',')).map((v) => v.trim());
  return [...new Set(values.filter((v) => isFilterableValue(name, v)))];
}

/** Reads the view from the URL; values the server would reject are dropped. */
export function parseFleetView(params: URLSearchParams): FleetViewState {
  const scope = params.get('scope');
  return {
    window: FLEET_WINDOWS.find((w) => w === params.get('window')) ?? DEFAULT_FLEET_WINDOW,
    scope: scope === 'managed' || scope === 'all' ? scope : undefined,
    clusters: listParam(params, 'cluster'),
    namespaces: listParam(params, 'namespace'),
  };
}

/** The URL form of a view; defaults are left out so links stay short. */
export function serializeFleetView(view: FleetViewState): URLSearchParams {
  const params = new URLSearchParams();
  if (view.window !== DEFAULT_FLEET_WINDOW) params.set('window', view.window);
  if (view.scope) params.set('scope', view.scope);
  for (const v of view.clusters) params.append('cluster', v);
  for (const v of view.namespaces) params.append('namespace', v);
  return params;
}

export function fleetQueryFor(view: FleetViewState, scope: FleetScope = view.scope ?? 'managed'): FleetQuery {
  return { window: view.window, scope, clusters: view.clusters, namespaces: view.namespaces };
}

const POLL_PARTIAL_MS = 1000;
const POLL_PARTIAL_SLOW_MS = 30_000;
const POLL_COMPLETE_MS = 5 * 60_000;
const FAST_POLLS = 30;

/**
 * A partial report is repeated right away, since the server keeps reading in
 * the background. It slows down when the window still is not complete after
 * many answers, so an overloaded metrics backend gets room.
 */
export function fleetRefetchInterval(report: Pick<FleetReport, 'partial'> | undefined, answers: number): number {
  if (!report?.partial) return POLL_COMPLETE_MS;
  return answers < FAST_POLLS ? POLL_PARTIAL_MS : POLL_PARTIAL_SLOW_MS;
}

function fillMissing(values: FleetValues, from: Map<number, number | null>, timestamps: number[]): FleetValues {
  return values.map((v, i) => v ?? from.get(timestamps[i]) ?? null);
}

/**
 * Keeps what the previous report of the same query already had where a
 * partial one is still null, so a refresh never takes data off the chart.
 */
export function keepLoadedSteps(previous: FleetReport | undefined, next: FleetReport): FleetReport {
  if (!previous || !next.partial) return next;
  const merged = { ...next };
  for (const name of FLEET_RESOURCES) {
    const before = previous[name];
    const after = next[name];
    if (!before || !after) continue;
    const resource: FleetResource = { ...after };
    for (const series of FLEET_SERIES) {
      const known = before[series];
      if (!known) continue;
      resource[series] = fillMissing(after[series] ?? next.timestamps.map(() => null), new Map(previous.timestamps.map((t, i) => [t, known[i]])), next.timestamps);
    }
    merged[name] = resource;
  }
  return merged;
}

/** Recommendations are read apart from the metrics, and often arrive before them. */
const METRIC_SERIES = FLEET_SERIES.filter((s) => s !== 'recommended');

function hasDataAt(report: FleetReport, index: number, series: readonly FleetSeriesName[] = FLEET_SERIES): boolean {
  return FLEET_RESOURCES.some((r) => series.some((s) => isFiniteNumber(report[r]?.[s]?.[index])));
}

export function hasFleetData(report: FleetReport): boolean {
  return report.timestamps.some((_, i) => hasDataAt(report, i));
}

export interface FleetProgress {
  days: number;
  loadedDays: number;
  /** Runs of steps without any request, limit or usage yet, as [from, to] in Unix seconds. */
  missing: Array<[number, number]>;
}

/** How much of the window a partial report has; undefined once it is complete. */
export function fleetProgress(report: FleetReport): FleetProgress | undefined {
  if (!report.partial || report.timestamps.length === 0) return undefined;
  const missing: Array<[number, number]> = [];
  let loaded = 0;
  report.timestamps.forEach((t, i) => {
    if (hasDataAt(report, i, METRIC_SERIES)) {
      loaded++;
      return;
    }
    const last = missing.at(-1);
    if (last && i > 0 && last[1] === report.timestamps[i - 1]) last[1] = t;
    else missing.push([t, t]);
  });
  const perDay = DAY / report.stepSeconds;
  return { days: Math.round(report.timestamps.length / perDay), loadedDays: Math.floor(loaded / perDay), missing };
}

export function lastValue(values: FleetValues | undefined): number | undefined {
  return values?.filter(isFiniteNumber).at(-1);
}

export interface FleetChange {
  first: number;
  firstAt: number;
  last: number;
  change: number;
  /** undefined when the first value is zero. */
  percent?: number;
}

/** From the first to the last step that has a value. */
export function fleetChange(timestamps: number[], values: FleetValues | undefined): FleetChange | undefined {
  if (!values) return undefined;
  const start = values.findIndex(isFiniteNumber);
  const first = values[start];
  const last = lastValue(values);
  if (!isFiniteNumber(first) || last === undefined) return undefined;
  return { first, firstAt: timestamps[start], last, change: last - first, percent: first > 0 ? ((last - first) / first) * 100 : undefined };
}

/** A display unit large enough to keep axis labels short. */
export interface FleetUnit {
  label: string;
  /** Cores or GiB in one display unit. */
  size: number;
}

export function fleetUnit(resource: FleetResourceName, max: number | undefined): FleetUnit {
  if (resource === 'cpu') return { label: 'cores', size: 1 };
  return (max ?? 0) >= 1024 ? { label: 'TiB', size: 1024 } : { label: 'GiB', size: 1 };
}

/** An amount in cores or GiB, e.g. "208 cores", "1.4 TiB". */
export function formatFleetAmount(resource: FleetResourceName, value: number | null | undefined, unit = fleetUnit(resource, Math.abs(value ?? 0))): string {
  return isFiniteNumber(value) ? `${formatAmount(value / unit.size)} ${unit.label}` : formatAmount(value);
}

export function formatFleetTick(value: number, unit: FleetUnit): string {
  const v = value / unit.size;
  return Math.abs(v) < 1e4 ? String(Number(v.toPrecision(6))) : formatCompactAmount(v);
}

export type FleetChartRow = { timestamp: number } & Record<FleetSeriesName, number | null>;

export function fleetChartRows(timestamps: number[], resource: FleetResource): FleetChartRow[] {
  return timestamps.map((timestamp, i) => ({
    timestamp,
    requested: resource.requested[i],
    recommended: resource.recommended?.[i] ?? null,
    limits: resource.limits[i],
    usage: resource.usage[i],
  }));
}

export interface FleetScale {
  domain: [number, number];
  ticks: number[];
}

function extent(values: FleetValues | undefined): [number, number] | undefined {
  const finite = values?.filter(isFiniteNumber) ?? [];
  if (finite.length === 0) return undefined;
  return [finite.reduce((a, b) => Math.min(a, b)), finite.reduce((a, b) => Math.max(a, b))];
}

/** The largest value of the visible series. */
export function fleetMax(resource: FleetResource, visible: readonly FleetSeriesName[]): number {
  return Math.max(0, ...visible.map((s) => extent(resource[s])?.[1] ?? 0));
}

/** From zero over all visible series. */
export function fullScale(resource: FleetResource, visible: readonly FleetSeriesName[], unit: FleetUnit): FleetScale {
  return niceScale(fleetMax(resource, visible), unit.size, 4);
}

/** Round ticks around [lo, hi], given in display units. */
function rangeScale(lo: number, hi: number, unit: FleetUnit): FleetScale {
  const rough = (hi - lo) / 4;
  const magnitude = 10 ** Math.floor(Math.log10(rough));
  const step = ([1, 2, 2.5, 5, 10].find((m) => m * magnitude >= rough) ?? 10) * magnitude;
  const start = Math.floor(lo / step + 1e-9);
  const end = Math.ceil(hi / step - 1e-9);
  const ticks = Array.from({ length: end - start + 1 }, (_, i) => Number(((start + i) * step).toPrecision(12)) * unit.size);
  return { domain: [ticks[0], ticks[ticks.length - 1]], ticks };
}

/**
 * Fitted to the requested total, so that a change that is small against a
 * large fleet is still easy to see. It usually does not start at zero.
 */
export function requestedScale(resource: FleetResource, unit: FleetUnit): FleetScale | undefined {
  const range = extent(resource.requested);
  if (!range) return undefined;
  const [lo, hi] = range.map((v) => v / unit.size);
  const pad = hi > lo ? (hi - lo) * 0.15 : Math.max(hi * 0.05, 0.001);
  return rangeScale(Math.max(0, lo - pad), hi + pad, unit);
}

/** Includes zero and any negative values. */
export function signedScale(values: FleetValues, unit: FleetUnit): FleetScale {
  const [lo, hi] = (extent(values) ?? [0, 0]).map((v) => v / unit.size);
  return lo < 0 ? rangeScale(lo, Math.max(0, hi), unit) : niceScale(hi, unit.size, 4);
}

export function formatDay(seconds: number): string {
  return new Date(seconds * 1000).toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
}

export function formatStep(seconds: number): string {
  const hours = Math.round(seconds / 3600);
  return hours === 1 ? 'hour' : `${hours} hours`;
}

/** What a reader has to know to read the totals right, in plain sentences. */
export function fleetNotes(report: FleetReport): string[] {
  const notes: string[] = [];
  const first = report.timestamps[0];
  if (report.dataFrom !== undefined && first !== undefined && report.dataFrom > first + report.stepSeconds) {
    notes.push(`Data starts ${formatDay(report.dataFrom)}: the metrics backend has nothing older for these workloads.`);
  }
  if (report.recommendedFrom !== undefined && first !== undefined && report.recommendedFrom > Math.max(first, report.dataFrom ?? first) + report.stepSeconds) {
    notes.push(`Recommended is recorded since ${formatDay(report.recommendedFrom)}.`);
  }
  if (report.events && report.events.length > 0) {
    notes.push('A marker is at the merge. Requests change later, when the merge is deployed and the pods are replaced.');
  }
  for (const name of FLEET_RESOURCES) {
    const n = report[name]?.containersWithoutLimit ?? 0;
    if (n > 0) {
      notes.push(
        `${pluralCount(n, 'running container')} ${n === 1 ? 'has' : 'have'} no ${name === 'cpu' ? 'CPU' : 'memory'} limit and ${n === 1 ? 'is' : 'are'} left out of Limits, which can be below Requested.`,
      );
    }
  }
  if (report.scope === 'managed') {
    const { notAnalyzed, invalidTarget, targetNotFound } = report.excluded;
    if (notAnalyzed > 0) notes.push(`${pluralCount(notAnalyzed, 'workload')} not included: no analysis yet.`);
    if (targetNotFound > 0) notes.push(`${pluralCount(targetNotFound, 'workload')} not included: the last analysis did not find them.`);
    if (invalidTarget > 0) notes.push(`${pluralCount(invalidTarget, 'workload')} not included: the target cannot be queried, for example because the Tailoring names no cluster.`);
  }
  if (report.notCovered && report.notCovered.length > 0) {
    notes.push(`Left out because their metrics come from their agents: ${report.notCovered.join(', ')}. Select one of them alone to see its totals.`);
  }
  return notes;
}

/** "CPU limits, memory usage". */
export function fleetErrorTitle(errors: FleetReport['errors']): string {
  const names = errors.map((e) => {
    const resource = FLEET_RESOURCE_LABELS[e.resource as FleetResourceName] ?? e.resource;
    const series = FLEET_SERIES_LABELS[e.series as FleetSeriesName]?.toLowerCase() ?? e.series;
    return `${resource} ${series}`.trim();
  });
  return [...new Set(names)].join(', ');
}

/** A text version of a chart for screen readers. */
export function fleetChartSummary(resource: FleetResourceName, timestamps: number[], values: FleetResource): string {
  const requested = fleetChange(timestamps, values.requested);
  const usage = lastValue(values.usage);
  const label = FLEET_RESOURCE_LABELS[resource];
  if (!requested) return `${label}: no requests recorded.`;
  const used = isFiniteNumber(usage) ? ` Average usage is now ${formatFleetAmount(resource, usage)}.` : '';
  return `${label} requested went from ${formatFleetAmount(resource, requested.first)} on ${formatDay(requested.firstAt)} to ${formatFleetAmount(resource, requested.last)} now.${used}`;
}

export const scopeLabel = (scope: FleetScope, workloads?: number): string =>
  scope === 'all' ? 'All workloads' : workloads === undefined ? 'Managed workloads' : `Managed workloads (${formatCount(workloads)})`;

/** Merges close to each other on the time axis, shown as one marker. */
export interface FleetMarker {
  /** Time of the first merge, in Unix seconds. */
  time: number;
  /** Largest change first. */
  events: FleetEvent[];
  /** Sums of the known sizes; undefined when none is known. */
  cpuCores?: number;
  memoryGiB?: number;
}

/** Sums the known values of a field; undefined when no event has one. */
function sumKnown(events: FleetEvent[], field: 'cpuCores' | 'memoryGiB'): number | undefined {
  return events.reduce<number | undefined>((sum, e) => (e[field] === undefined ? sum : (sum ?? 0) + e[field]), undefined);
}

/** Orders by CPU change, then memory, in either direction; unknown sizes come last. */
function byEventSize(a: FleetEvent, b: FleetEvent): number {
  return Math.abs(b.cpuCores ?? 0) - Math.abs(a.cpuCores ?? 0) || Math.abs(b.memoryGiB ?? 0) - Math.abs(a.memoryGiB ?? 0) || b.time - a.time;
}

/** Markers stay clickable next to each other as long as no more than this many share the axis. */
const MAX_MARKERS = 40;

/**
 * Groups merges in the same step, or closer than a marker is wide. A merge
 * after the last step, which is not charted yet, sits at the end.
 */
export function fleetMarkers(report: Pick<FleetReport, 'timestamps' | 'stepSeconds' | 'events'>): FleetMarker[] {
  const { timestamps, events = [], stepSeconds } = report;
  if (timestamps.length === 0) return [];
  const from = timestamps[0];
  const to = timestamps[timestamps.length - 1];
  const gap = Math.max(stepSeconds, (to - from) / MAX_MARKERS);
  const groups: Array<{ time: number; events: FleetEvent[] }> = [];
  for (const event of events) {
    const time = Math.min(to, Math.max(from, event.time));
    const last = groups.at(-1);
    if (last && time - last.time < gap) last.events.push(event);
    else groups.push({ time, events: [event] });
  }
  return groups.map((g) => ({
    time: g.time,
    events: g.events.sort(byEventSize),
    cpuCores: sumKnown(g.events, 'cpuCores'),
    memoryGiB: sumKnown(g.events, 'memoryGiB'),
  }));
}

/** "−192 cores", "3 merged, −14 cores", "1 merged" when the size is unknown; the other resource stands in when `first` did not change. */
export function markerLabel(marker: FleetMarker, first: FleetResourceName = 'cpu'): string {
  const { events, cpuCores, memoryGiB } = marker;
  const cpu = cpuCores ? `${formatSignedAmount(cpuCores)} cores` : undefined;
  const memory = memoryGiB ? `${formatSignedAmount(memoryGiB)} GiB` : undefined;
  const size = first === 'cpu' ? (cpu ?? memory) : (memory ?? cpu);
  if (events.length === 1 && size) return size;
  return [`${formatCount(events.length)} merged`, size].filter(Boolean).join(', ');
}

/** The tone of the amount that `markerLabel` shows. */
export function markerTone({ cpuCores, memoryGiB }: Pick<FleetMarker, 'cpuCores' | 'memoryGiB'>, first: FleetResourceName = 'cpu'): Tone {
  return changeTone(first === 'cpu' ? cpuCores || memoryGiB : memoryGiB || cpuCores);
}

/** Share of the axis one character of a label takes on the narrowest chart that shows several labels. */
const LABEL_CHARACTER_SHARE = 0.0085;

/** Labels at the ends of the axis start or end at their marker, so that they stay inside the chart. */
export function labelAlign(share: number): 'start' | 'center' | 'end' {
  return share < 0.06 ? 'start' : share > 0.94 ? 'end' : 'center';
}

/** The markers that get their size written next to them, largest first, as long as the labels do not overlap. */
export function labelledMarkers(markers: FleetMarker[], from: number, to: number): Set<FleetMarker> {
  const chosen = new Map<FleetMarker, [number, number]>();
  const bySize = [...markers].sort((a, b) => Math.abs(b.cpuCores ?? 0) - Math.abs(a.cpuCores ?? 0) || Math.abs(b.memoryGiB ?? 0) - Math.abs(a.memoryGiB ?? 0));
  for (const m of bySize) {
    const share = (m.time - from) / (to - from);
    const width = (markerLabel(m).length + 2) * LABEL_CHARACTER_SHARE;
    const start = share - { start: 0, center: width / 2, end: width }[labelAlign(share)];
    if ([...chosen.values()].every(([left, right]) => start >= right || start + width <= left)) chosen.set(m, [start, start + width]);
  }
  return new Set(chosen.keys());
}

/** "PR #128", "MR !128". */
export function changeRequestLabel(event: Pick<FleetEvent, 'provider' | 'number'>): string {
  const gitlab = event.provider.toLowerCase() === 'gitlab';
  return `${gitlab ? 'MR' : 'PR'}${event.number ? ` ${gitlab ? '!' : '#'}${event.number}` : ''}`;
}

export interface MergedTotals {
  merged: number;
  /** Change of the requests, negative when they shrank. */
  cpuCores?: number;
  memoryGiB?: number;
}

/** The merges of the window and what they changed. Not from the savings, which can leave out what is not verified. */
export function mergedTotals(report: Pick<FleetReport, 'events'>): MergedTotals | undefined {
  if (!report.events) return undefined;
  return {
    merged: report.events.length,
    cpuCores: sumKnown(report.events, 'cpuCores'),
    memoryGiB: sumKnown(report.events, 'memoryGiB'),
  };
}

/** Usage as a percentage of the requests, per step. */
export function efficiencySeries(resource: FleetResource | undefined, length: number): FleetValues {
  return Array.from({ length }, (_, i) => {
    const used = resource?.usage[i];
    const requested = resource?.requested[i];
    return isFiniteNumber(used) && isFiniteNumber(requested) && requested > 0 ? (used / requested) * 100 : null;
  });
}

export interface FleetEfficiency {
  /** Average usage over the last day. */
  used: number;
  /** used as a percentage of the requests of the same day. */
  percent: number;
  /** The same for the first day of the window. */
  before?: number;
}

/** The last day against the first one: whole days, so the time of day does not matter. */
export function fleetEfficiency(resource: FleetResource | undefined, stepSeconds: number): FleetEfficiency | undefined {
  if (!resource) return undefined;
  const pairs = resource.usage.flatMap((used, i) => {
    const requested = resource.requested[i];
    return isFiniteNumber(used) && isFiniteNumber(requested) ? [{ used, requested }] : [];
  });
  const perDay = Math.round(DAY / stepSeconds);
  const share = (part: typeof pairs) => {
    const used = part.reduce((sum, p) => sum + p.used, 0);
    const requested = part.reduce((sum, p) => sum + p.requested, 0);
    return requested > 0 ? { used: used / part.length, percent: (used / requested) * 100 } : undefined;
  };
  const last = share(pairs.slice(-perDay));
  return last && { ...last, before: pairs.length >= 2 * perDay ? share(pairs.slice(0, perDay))?.percent : undefined };
}
