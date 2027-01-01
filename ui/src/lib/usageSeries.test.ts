import { describe, expect, test } from 'bun:test';
import { normalizeUsageSeries } from './api';
import { GIB, MIB } from './resourceUnits';
import { busiestToAverageRatio, dayTicks, layoutLineLabels, niceScale, pointsFor, projectPods, rateWindowText, singlePoints, supportsAggregation, usageChartRows, withGaps } from './usageSeries';

const pts = (...values: number[]) => values.map((value, i) => ({ timestamp: 1000 + i * 300, value }));

describe('aggregation fallback', () => {
  const legacy = normalizeUsageSeries([{ timestamp: 1, value: 0.5 }]);
  const current = normalizeUsageSeries({ aggregation: 'max', points: [{ timestamp: 1, value: 0.5 }], podCount: [{ timestamp: 1, value: 3 }] });

  test('a bare array is the busiest-pod series of an older server', () => {
    expect(supportsAggregation(legacy)).toBe(false);
    expect(pointsFor(legacy, 'max')).toHaveLength(1);
    expect(pointsFor(legacy, 'avg')).toEqual([]);
    expect(pointsFor(legacy, 'sum')).toEqual([]);
  });

  test('a server that echoes the aggregation supports the toggle', () => {
    expect(supportsAggregation(current)).toBe(true);
    expect(pointsFor(current, 'max')).toHaveLength(1);
  });

  test('a mismatched echo is never shown under the wrong label', () => {
    const wrong = normalizeUsageSeries({ aggregation: 'max', points: [{ timestamp: 1, value: 0.5 }] });
    expect(pointsFor(wrong, 'avg')).toEqual([]);
    expect(pointsFor(undefined, 'max')).toEqual([]);
  });
});

describe('busiestToAverageRatio', () => {
  test('compares the medians', () => {
    expect(busiestToAverageRatio(pts(4, 4, 4), pts(1, 1, 1))).toBe(4);
  });

  test('is undefined without an average or with a zero average', () => {
    expect(busiestToAverageRatio(pts(4), [])).toBeUndefined();
    expect(busiestToAverageRatio(pts(4), pts(0))).toBeUndefined();
  });
});

describe('usageChartRows', () => {
  test('merges series by timestamp and scales the request by pods', () => {
    const rows = usageChartRows({ max: pts(2, 3), avg: pts(1), pods: pts(4, 0), perPodRequest: 0.5 });
    expect(rows).toEqual([
      { timestamp: 1000, max: 2, avg: 1, pods: 4, requestedTotal: 2 },
      { timestamp: 1300, max: 3, pods: 0, requestedTotal: 0 },
    ]);
  });

  test('is empty without data', () => {
    expect(usageChartRows({})).toEqual([]);
  });
});

describe('withGaps', () => {
  const row = (timestamp: number, max?: number) => (max === undefined ? { timestamp } : { timestamp, max });
  const lines = (rows: ReturnType<typeof withGaps>) => rows.map((r) => r.maxLine);

  test('the line stops between two runs', () => {
    const rows = withGaps([row(1, 5), row(2, 6), row(3), row(4), row(5, 7), row(6, 8)], [3, 4]);
    expect(lines(rows)).toEqual([5, 6, undefined, undefined, 7, 8]);
    expect(singlePoints(rows, 'max').size).toBe(0);
  });

  test('missing samples during a run do not split it', () => {
    const rows = withGaps([row(1, 5), row(2), row(4), row(5, 9), row(6), row(7, 1)], [6]);
    expect(lines(rows)).toEqual([5, 6, 8, 9, undefined, 1]);
    expect(rows[1].max).toBeUndefined();
    expect([...singlePoints(rows, 'max')]).toEqual([7]);
  });

  test('runs that fill one step are single points', () => {
    const rows = withGaps([row(1, 5), row(2), row(3, 6), row(4), row(5, 7), row(6, 8)], [2, 4]);
    expect([...singlePoints(rows, 'max')]).toEqual([1, 3]);
  });

  test('a gap counts without a row for it, for every view', () => {
    const rows = withGaps(usageChartRows({ avg: [{ timestamp: 1, value: 2 }, { timestamp: 3, value: 4 }], sum: [{ timestamp: 3, value: 4 }] }), [2]);
    expect(rows).toEqual([{ timestamp: 1, avg: 2, avgLine: 2 }, { timestamp: 2 }, { timestamp: 3, avg: 4, avgLine: 4, sum: 4, sumLine: 4 }]);
  });
});

describe('projectPods', () => {
  const avg = pts(0.3, 0.3, 0.3);
  const pods = pts(20, 0, 20);

  test('sizes pods so the average meets the target, within the HPA range', () => {
    // 20 pods × 0.3 cores ÷ (0.1 cores × 60%) = 100, clamped to 40.
    expect(projectPods({ avg, pods, request: 0.1, targetPercent: 60, min: 20, max: 40 }).map((p) => p.value)).toEqual([40, 40]);
    // 20 × 0.3 ÷ (1 × 0.6) = 10, raised to the minimum of 20.
    expect(projectPods({ avg, pods, request: 1, targetPercent: 60, min: 20, max: 40 }).map((p) => p.value)).toEqual([20, 20]);
  });

  test('skips points without pods', () => {
    expect(projectPods({ avg, pods, request: 1, targetPercent: 60 })).toHaveLength(2);
  });

  test.each([
    [undefined, 60],
    [0, 60],
    [0.1, undefined],
    [0.1, 0],
  ])('needs a request and a target (%p, %p)', (request, targetPercent) => {
    expect(projectPods({ avg, pods, request, targetPercent })).toEqual([]);
  });
});

describe('layoutLineLabels', () => {
  test('keeps labels apart', () => {
    const slots = layoutLineLabels(
      [
        { key: 'limit', value: 1 },
        { key: 'current', value: 0.99 },
        { key: 'recommended', value: 0.1 },
      ],
      [0, 1],
      200,
      30,
    );
    const y = Object.fromEntries(slots.map((s) => [s.key, s.y]));
    expect(y.limit).toBe(0);
    expect(y.current).toBe(30);
    expect(y.recommended).toBeCloseTo(180);
  });

  test('pushes the stack up when it would run off the bottom', () => {
    const slots = layoutLineLabels(
      [
        { key: 'a', value: 0 },
        { key: 'b', value: 0 },
      ],
      [0, 1],
      100,
      30,
    );
    expect(slots.map((s) => s.y)).toEqual([70, 100]);
    expect(slots[0].dy).toBe(-30);
  });

  test('ignores lines without a value', () => {
    expect(layoutLineLabels([{ key: 'x', value: Number.NaN }], [0, 1], 100)).toEqual([]);
  });
});

describe('niceScale', () => {
  test('ends on a round tick above the data', () => {
    expect(niceScale(1.1)).toEqual({ domain: [0, 1.5], ticks: [0, 0.5, 1, 1.5] });
    expect(niceScale(0.43)).toEqual({ domain: [0, 0.6], ticks: [0, 0.2, 0.4, 0.6] });
  });

  test('memory ticks land on whole display units', () => {
    const { ticks } = niceScale(3.3 * GIB, GIB);
    expect(ticks.map((t) => t / GIB)).toEqual([0, 1, 2, 3, 4]);
    expect(niceScale(700 * MIB, MIB).ticks.map((t) => t / MIB)).toEqual([0, 200, 400, 600, 800]);
  });

  test('an empty chart still has an axis', () => {
    expect(niceScale(0).domain[1]).toBeGreaterThan(0);
    expect(niceScale(Number.NaN).domain[1]).toBeGreaterThan(0);
  });
});

describe('dayTicks', () => {
  test('marks local midnights across a week', () => {
    const from = new Date(2026, 0, 1, 12).getTime() / 1000;
    const ticks = dayTicks(from, from + 7 * 86400);
    expect(ticks).toHaveLength(7);
    expect(new Date(ticks[0] * 1000).getHours()).toBe(0);
  });

  test('is empty for short windows', () => {
    expect(dayTicks(0, 86400)).toEqual([]);
  });
});

describe('rateWindowText', () => {
  test.each([
    ['5m0s', '5-minute rate'],
    ['1h0m0s', '1-hour rate'],
    ['30s', '30-second rate'],
    ['0s', undefined],
    ['', undefined],
    [undefined, undefined],
    ['soon', undefined],
  ])('%p is %p', (window, text) => {
    expect(rateWindowText(window)).toBe(text);
  });
});
