import type { MetricsAggregation, UsagePoint, UsageSeries } from './api';
import { isFiniteNumber } from './format';

/** The views of the usage chart, in toggle order. */
export const USAGE_VIEWS = ['max', 'avg', 'sum'] as const satisfies readonly MetricsAggregation[];
export type UsageView = (typeof USAGE_VIEWS)[number];

export const USAGE_VIEW_LABELS: Record<UsageView, string> = {
  max: 'Busiest pod',
  avg: 'Average per pod',
  sum: 'Total',
};

/**
 * Whether the server honoured the aggregation parameter. A server that
 * predates it answers with a bare array (aggregation undefined), which is the
 * busiest-pod series; its other "views" would be the same data mislabelled.
 */
export function supportsAggregation(series: UsageSeries | undefined): boolean {
  return series?.aggregation === 'max';
}

/** The points of a response, only when they really are the requested aggregation. */
export function pointsFor(series: UsageSeries | undefined, aggregation: MetricsAggregation): UsagePoint[] {
  if (!series) return [];
  if (series.aggregation === aggregation) return series.points;
  // An older server's array is the max series.
  if (series.aggregation === undefined && aggregation === 'max') return series.points;
  return [];
}

export function quantile(values: number[], q: number): number | undefined {
  const finite = values.filter(isFiniteNumber).sort((a, b) => a - b);
  if (finite.length === 0) return undefined;
  const pos = (finite.length - 1) * Math.min(1, Math.max(0, q));
  const lo = Math.floor(pos);
  const hi = Math.ceil(pos);
  return finite[lo] + (finite[hi] - finite[lo]) * (pos - lo);
}

export const median = (values: number[]) => quantile(values, 0.5);

export function peak(points: UsagePoint[]): UsagePoint | undefined {
  let best: UsagePoint | undefined;
  for (const p of points) if (!best || p.value > best.value) best = p;
  return best;
}

/**
 * How many times the busiest pod's typical usage is above the average pod's.
 * undefined without both series or when the average is zero.
 */
export function busiestToAverageRatio(max: UsagePoint[], avg: UsagePoint[]): number | undefined {
  const busy = median(max.map((p) => p.value));
  const average = median(avg.map((p) => p.value));
  if (busy === undefined || average === undefined || average <= 0) return undefined;
  return busy / average;
}

export interface UsageChartRow {
  timestamp: number;
  max?: number;
  avg?: number;
  sum?: number;
  pods?: number;
  projectedPods?: number;
  /** Current request × pods, for the Total view. */
  requestedTotal?: number;
  forecast?: number;
  forecastRange?: [number, number];
  /** What withGaps draws for max, avg and sum. */
  maxLine?: number;
  avgLine?: number;
  sumLine?: number;
}

/**
 * Merges the series into chart rows by timestamp. Values stay in the
 * endpoint's units (cores, MiB).
 */
export function usageChartRows({
  max = [],
  avg = [],
  sum = [],
  pods = [],
  projectedPods = [],
  perPodRequest,
}: {
  max?: UsagePoint[];
  avg?: UsagePoint[];
  sum?: UsagePoint[];
  pods?: UsagePoint[];
  projectedPods?: UsagePoint[];
  /** In the endpoint's units; adds requestedTotal where the pod count is known. */
  perPodRequest?: number;
}): UsageChartRow[] {
  const rows = new Map<number, UsageChartRow>();
  const row = (timestamp: number) => {
    let r = rows.get(timestamp);
    if (!r) {
      r = { timestamp };
      rows.set(timestamp, r);
    }
    return r;
  };
  for (const p of max) row(p.timestamp).max = p.value;
  for (const p of avg) row(p.timestamp).avg = p.value;
  for (const p of sum) row(p.timestamp).sum = p.value;
  for (const p of pods) {
    const r = row(p.timestamp);
    r.pods = p.value;
    if (isFiniteNumber(perPodRequest) && perPodRequest > 0) r.requestedTotal = perPodRequest * p.value;
  }
  for (const p of projectedPods) row(p.timestamp).projectedPods = p.value;
  return [...rows.values()].sort((a, b) => a.timestamp - b.timestamp);
}

/**
 * Adds the lines to draw when there are gaps: they stop at a gap, but go on
 * where only a few samples are missing.
 */
export function withGaps(rows: UsageChartRow[], gaps: number[]): UsageChartRow[] {
  const known = new Set(rows.map((r) => r.timestamp));
  const isGap = new Set(gaps);
  const out = [...rows, ...[...isGap].filter((t) => !known.has(t)).map((timestamp) => ({ timestamp }))]
    .map((r): UsageChartRow => ({ ...r }))
    .sort((a, b) => a.timestamp - b.timestamp);
  for (const view of USAGE_VIEWS) {
    let last: UsageChartRow | undefined;
    let missing: UsageChartRow[] = [];
    for (const r of out) {
      const value = r[view];
      if (value !== undefined) {
        r[`${view}Line`] = value;
        const from = last?.[view];
        if (last && from !== undefined) {
          for (const m of missing) m[`${view}Line`] = from + ((value - from) * (m.timestamp - last.timestamp)) / (r.timestamp - last.timestamp);
        }
        last = r;
        missing = [];
      } else if (isGap.has(r.timestamp)) {
        last = undefined;
      } else {
        missing.push(r);
      }
    }
  }
  return out;
}

/** The timestamps of the values between two gaps that fill a single step. A line needs two points, so they are drawn as a dot. */
export function singlePoints(rows: UsageChartRow[], view: UsageView): Set<number> {
  const key = `${view}Line` as const;
  return new Set(
    rows
      .filter((r, i) => r[key] !== undefined && rows[i - 1]?.[key] === undefined && rows[i + 1]?.[key] === undefined)
      .map((r) => r.timestamp),
  );
}

/**
 * The replicas an HPA would run if the request were `request`: it scales so
 * the average utilisation meets the target, desired = ceil(pods × average ÷
 * (request × target)), clamped to its range. Points without pods are skipped.
 */
export function projectPods({
  avg,
  pods,
  request,
  targetPercent,
  min,
  max,
}: {
  avg: UsagePoint[];
  pods: UsagePoint[];
  request: number | undefined;
  targetPercent: number | undefined;
  min?: number;
  max?: number;
}): UsagePoint[] {
  if (!isFiniteNumber(request) || request <= 0 || !isFiniteNumber(targetPercent) || targetPercent <= 0) return [];
  const podsAt = new Map(pods.map((p) => [p.timestamp, p.value]));
  const out: UsagePoint[] = [];
  for (const p of avg) {
    const n = podsAt.get(p.timestamp);
    if (!isFiniteNumber(n) || n <= 0) continue;
    let desired = Math.ceil((n * p.value) / (request * (targetPercent / 100)) - 1e-9);
    if (isFiniteNumber(min)) desired = Math.max(min, desired);
    if (isFiniteNumber(max)) desired = Math.min(max, desired);
    out.push({ timestamp: p.timestamp, value: Math.max(isFiniteNumber(min) ? min : 1, desired) });
  }
  return out;
}

export interface LabelSlot {
  key: string;
  /** Pixel offset of the label from the top of the plot area. */
  y: number;
  /** How far the label moved from its line, in pixels (positive is down). */
  dy: number;
}

/**
 * Places the right-hand labels of horizontal lines so that they do not
 * overlap: each starts at its line and is pushed down (then, if it runs off
 * the bottom, the stack is pushed up) to keep `gap` pixels between labels.
 */
export function layoutLineLabels(
  lines: Array<{ key: string; value: number }>,
  domain: [number, number],
  height: number,
  gap = 30,
): LabelSlot[] {
  const [lo, hi] = domain;
  const span = hi - lo || 1;
  const sorted = lines
    .filter((l) => isFiniteNumber(l.value))
    .map((l) => {
      const y = height * (1 - (l.value - lo) / span);
      return { key: l.key, y, dy: 0, line: y };
    })
    .sort((a, b) => a.y - b.y);
  for (let i = 1; i < sorted.length; i++) {
    if (sorted[i].y - sorted[i - 1].y < gap) sorted[i].y = sorted[i - 1].y + gap;
  }
  const last = sorted[sorted.length - 1];
  if (last && last.y > height) {
    let shift = last.y - height;
    for (let i = sorted.length - 1; i >= 0 && shift > 0; i--) {
      sorted[i].y -= shift;
      shift = i > 0 ? Math.max(0, sorted[i - 1].y + gap - sorted[i].y) : 0;
    }
  }
  return sorted.map(({ key, y, line }) => ({ key, y, dy: y - line }));
}

/**
 * A Y axis from zero to a round number above `max`, with about `count` round
 * ticks. `unit` is the size of one display unit (1 for cores, a MiB or GiB in
 * bytes), so memory ticks land on round Mi or Gi values.
 */
export function niceScale(max: number, unit = 1, count = 4): { domain: [number, number]; ticks: number[] } {
  const top = isFiniteNumber(max) && max > 0 ? max / unit : 1;
  const rough = top / count;
  const magnitude = 10 ** Math.floor(Math.log10(rough));
  const step = ([1, 2, 2.5, 5, 10].find((m) => m * magnitude >= rough) ?? 10) * magnitude;
  const steps = Math.max(1, Math.ceil(top / step - 1e-9));
  const ticks = Array.from({ length: steps + 1 }, (_, i) => Number((i * step).toPrecision(12)) * unit);
  return { domain: [0, ticks[ticks.length - 1]], ticks };
}

/** Day ticks (local midnight) inside [from, to], in seconds; empty for windows under two days. */
export function dayTicks(from: number, to: number): number[] {
  if (!isFiniteNumber(from) || !isFiniteNumber(to) || to - from < 2 * 86400) return [];
  const ticks: number[] = [];
  const d = new Date(from * 1000);
  d.setHours(0, 0, 0, 0);
  for (let i = 0; i < 40; i++) {
    d.setDate(d.getDate() + 1);
    const t = d.getTime() / 1000;
    if (t > to) break;
    ticks.push(t);
  }
  return ticks;
}

/** A Go duration rate window as text: "5m0s" -> "5-minute rate"; undefined when missing or unreadable. */
export function rateWindowText(window: string | undefined): string | undefined {
  const m = /^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/.exec(window?.trim() ?? '');
  if (!m || !window?.trim()) return undefined;
  const seconds = Number(m[1] ?? 0) * 3600 + Number(m[2] ?? 0) * 60 + Number(m[3] ?? 0);
  if (seconds <= 0) return undefined;
  if (seconds % 3600 === 0) return `${seconds / 3600}-hour rate`;
  if (seconds % 60 === 0) return `${seconds / 60}-minute rate`;
  return `${seconds}-second rate`;
}
