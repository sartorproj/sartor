import { describe, expect, test } from 'bun:test';
import { normalizeFleet } from './api';
import {
  changeRequestLabel,
  efficiencySeries,
  fleetChange,
  fleetChartSummary,
  fleetEfficiency,
  fleetErrorTitle,
  fleetMarkers,
  fleetNotes,
  fleetProgress,
  fleetRefetchInterval,
  fleetUnit,
  formatFleetAmount,
  fullScale,
  keepLoadedSteps,
  labelledMarkers,
  markerLabel,
  markerTone,
  mergedTotals,
  parseFleetView,
  requestedScale,
  serializeFleetView,
  signedScale,
} from './fleet';

const HOUR = 3600;
const T0 = 1798416000;
const steps = (n: number) => Array.from({ length: n }, (_, i) => T0 + i * HOUR);
const fill = <T,>(n: number, value: T) => Array.from({ length: n }, () => value);

const fleet = (over: Record<string, unknown> = {}) =>
  normalizeFleet({
    scope: 'managed',
    workloads: 3,
    step: '1h',
    supported: true,
    partial: false,
    timestamps: steps(4),
    cpu: { requested: [400, 400, 200, 200], limits: [600, 600, 300, 300], usage: [80, 90, 85, 80] },
    memory: { requested: [2048, 2048, 1024, 1024], limits: fill(4, 4096), usage: fill(4, 512) },
    ...over,
  });

describe('view state', () => {
  test('reads the URL and drops what the server would reject', () => {
    expect(parseFleetView(new URLSearchParams('window=720h&scope=all&cluster=a,b&cluster=a&namespace=apps&namespace=Not_A_Name'))).toEqual({
      window: '720h',
      scope: 'all',
      clusters: ['a', 'b'],
      namespaces: ['apps'],
    });
    expect(parseFleetView(new URLSearchParams('window=24h&scope=mine'))).toEqual({ window: '168h', scope: undefined, clusters: [], namespaces: [] });
  });

  test('the default view has an empty query, others survive a round trip', () => {
    expect(serializeFleetView(parseFleetView(new URLSearchParams())).toString()).toBe('');
    const view = parseFleetView(new URLSearchParams('window=336h&scope=managed&cluster=example-east&namespace=apps'));
    expect(parseFleetView(serializeFleetView(view))).toEqual(view);
  });
});

describe('partial reports', () => {
  const cpu = { requested: [null, null, 200, 200], limits: [null, null, 300, 300], usage: [null, null, 85, 80] };
  const partial = fleet({ partial: true, cpu, memory: undefined });

  test('are repeated right away, then slower, and complete ones rarely', () => {
    expect(fleetRefetchInterval(partial, 1)).toBe(1000);
    expect(fleetRefetchInterval(partial, 100)).toBe(30_000);
    expect(fleetRefetchInterval(fleet(), 1)).toBe(300_000);
    expect(fleetRefetchInterval(undefined, 0)).toBe(300_000);
  });

  test('report what is still missing', () => {
    expect(fleetProgress(partial)).toEqual({ days: 0, loadedDays: 0, missing: [[T0, T0 + HOUR]] });
    const days = fleet({ partial: true, timestamps: steps(72), cpu: { requested: [...fill(24, null), ...fill(48, 5)] }, memory: undefined });
    expect(fleetProgress(days)).toEqual({ days: 3, loadedDays: 2, missing: [[T0, T0 + 23 * HOUR]] });
    expect(fleetProgress(fleet())).toBeUndefined();
    const early = fleet({ partial: true, timestamps: steps(24), cpu: { recommended: fill(24, 5) }, memory: undefined });
    expect(fleetProgress(early)).toMatchObject({ days: 1, loadedDays: 0 });
  });

  test('keep the values an earlier answer already had', () => {
    const merged = keepLoadedSteps(fleet(), fleet({ partial: true, cpu }));
    expect(merged.cpu?.requested).toEqual([400, 400, 200, 200]);
    expect(merged.partial).toBe(true);
    const recommended = fill(4, 150);
    const known = fleet({ cpu: { ...cpu, recommended } });
    expect(keepLoadedSteps(known, fleet({ partial: true, cpu })).cpu?.recommended).toEqual(recommended);
    const complete = fleet({ cpu });
    expect(keepLoadedSteps(fleet(), complete)).toBe(complete);
  });
});

test('a total without the clusters whose agents have the metrics says so', () => {
  expect(fleetNotes(fleet({ notCovered: ['example-east', 'example-west'] })).join(' ')).toContain('their metrics come from their agents: example-east, example-west.');
  expect(fleetNotes(fleet()).join(' ')).not.toContain('their agents');
});

describe('amounts', () => {
  test('the change goes from the first to the last value', () => {
    expect(fleetChange(steps(4), [null, 400, 200, null])).toEqual({ first: 400, firstAt: T0 + HOUR, last: 200, change: -200, percent: -50 });
    expect(fleetChange(steps(1), [0])?.percent).toBeUndefined();
    expect(fleetChange(steps(2), [null, null])).toBeUndefined();
  });

  test('memory switches to TiB from 1024 GiB', () => {
    expect(formatFleetAmount('memory', 1536)).toBe('1.5 TiB');
    expect(formatFleetAmount('memory', 512)).toBe('512 GiB');
    expect(formatFleetAmount('cpu', 208.4)).toBe('208 cores');
    expect(formatFleetAmount('cpu', null)).toBe('—');
  });

  test('the full axis starts at zero and follows the visible series', () => {
    const { cpu } = fleet();
    expect(fullScale(cpu!, ['requested', 'limits', 'usage'], fleetUnit('cpu', 600)).domain).toEqual([0, 600]);
    expect(fullScale(cpu!, ['usage'], fleetUnit('cpu', 90)).domain).toEqual([0, 100]);
  });

  test('the fitted axis makes a 1% drop easy to see', () => {
    const { cpu } = fleet({ cpu: { requested: [20000, 20000, 19800, 19800], limits: fill(4, 60000), usage: fill(4, 4000) } });
    const { domain, ticks } = requestedScale(cpu!, fleetUnit('cpu', 60000))!;
    expect(domain[0]).toBeGreaterThan(19000);
    expect(domain[0]).toBeLessThanOrEqual(19800);
    expect(domain[1]).toBeGreaterThanOrEqual(20000);
    expect(200 / (domain[1] - domain[0])).toBeGreaterThanOrEqual(0.4);
    expect(ticks.length).toBeLessThanOrEqual(7);
  });

  test('the fitted axis copes with a flat, a zero and a missing line', () => {
    const cpu = (requested: Array<number | null>) => fleet({ cpu: { requested } }).cpu!;
    const unit = fleetUnit('cpu', 1);
    for (const scale of [requestedScale(cpu(fill(4, 100)), unit)!, requestedScale(cpu(fill(4, 0)), unit)!]) {
      expect(scale.domain[1]).toBeGreaterThan(scale.domain[0]);
      expect(scale.domain[0]).toBeGreaterThanOrEqual(0);
    }
    expect(requestedScale(cpu(fill(4, null)), unit)).toBeUndefined();
  });

  test('describes the chart in words', () => {
    const report = fleet();
    expect(fleetChartSummary('cpu', report.timestamps, report.cpu!)).toMatch(/^CPU requested went from 400 cores on .+ to 200 cores now\. Average usage is now 80\.0 cores\.$/);
  });
});

describe('notes', () => {
  test('explain a late start, containers without a limit and Tailorings left out', () => {
    const notes = fleetNotes(
      fleet({
        dataFrom: new Date((T0 + 2 * HOUR) * 1000).toISOString(),
        excluded: { notAnalyzed: 1, invalidTarget: 2, targetNotFound: 1 },
        cpu: { requested: fill(4, 1), containersWithoutLimit: 1 },
      }),
    );
    expect(notes).toHaveLength(5);
    expect(notes[0]).toStartWith('Data starts ');
    expect(notes[1]).toBe('1 running container has no CPU limit and is left out of Limits, which can be below Requested.');
    expect(notes[2]).toBe('1 workload not included: no analysis yet.');
    expect(notes[3]).toBe('1 workload not included: the last analysis did not find them.');
    expect(notes[4]).toStartWith('2 workloads not included');
  });

  test('are empty when the window is complete', () => {
    expect(fleetNotes(fleet({ dataFrom: new Date(T0 * 1000).toISOString() }))).toEqual([]);
  });

  test('name the series that failed', () => {
    expect(fleetErrorTitle([{ resource: 'cpu', series: 'limits', message: '' }, { resource: 'memory', series: 'usage', message: '' }])).toBe('CPU limits, Memory average usage');
    expect(fleetErrorTitle([{ resource: 'disk', series: 'other', message: '' }])).toBe('disk other');
  });
});

describe('merges', () => {
  const at = (hours: number) => new Date((T0 + hours * HOUR) * 1000).toISOString();
  const merge = (hours: number, tailoring: string, cpuCores?: number, memoryGiB?: number) => ({ time: at(hours), type: 'merged', provider: 'github', number: 1, namespace: 'apps', tailoring, cpuCores, memoryGiB });
  const week = (events: unknown[], over: Record<string, unknown> = {}) => fleet({ timestamps: steps(168), events, cpu: { requested: fill(168, 5) }, memory: undefined, ...over });

  test('in the same step share a marker, largest change first', () => {
    const markers = fleetMarkers(week([merge(10.1, 'small', -2, -1), merge(10.6, 'big', -14, -4), merge(10.9, 'unknown'), merge(60, 'alone', 3)]));
    expect(markers).toHaveLength(2);
    expect(markers[0].events.map((e) => e.tailoring)).toEqual(['big', 'small', 'unknown']);
    expect(markerLabel(markers[0])).toBe('3 merged, −16.0 cores');
    expect(markerLabel(markers[0], 'memory')).toBe('3 merged, −5.0 GiB');
    expect(markerTone(markers[0])).toBe('good');
    expect(markerLabel(markers[1])).toBe('+3.0 cores');
    expect(markerTone(markers[1])).toBe('warn');
  });

  test('of unknown size are counted but not measured', () => {
    const [marker] = fleetMarkers(week([merge(10, 'a')]));
    expect(markerLabel(marker)).toBe('1 merged');
    expect(markerTone(marker)).toBe('neutral');
    expect(marker.cpuCores).toBeUndefined();
  });

  test('stay readable with thousands of events, and none is lost', () => {
    const events = Array.from({ length: 3228 }, (_, i) => merge((i * 167) / 3228, `example-${i}`, -1));
    const report = week(events);
    const markers = fleetMarkers(report);
    expect(markers.length).toBeLessThanOrEqual(41);
    expect(markers.reduce((n, m) => n + m.events.length, 0)).toBe(3228);
    expect(labelledMarkers(markers, report.timestamps[0], report.timestamps[167]).size).toBeLessThanOrEqual(8);
  });

  test('outside the charted steps sit at the edge', () => {
    const report = week([merge(-0.5, 'a', -1), merge(167.5, 'b', -1)]);
    expect(fleetMarkers(report).map((m) => m.time)).toEqual([report.timestamps[0], report.timestamps[167]]);
    expect(fleetMarkers(fleet())).toEqual([]);
  });

  test('labels go to the largest changes that are far enough apart', () => {
    const report = week([merge(10, 'a', -5), merge(20, 'b', -50), merge(100, 'c', -1)]);
    const labelled = labelledMarkers(fleetMarkers(report), report.timestamps[0], report.timestamps[167]);
    expect([...labelled].map((m) => m.events[0].tailoring)).toEqual(['b', 'c']);
  });

  test('total what was merged, also when the savings count only what is verified', () => {
    const events = [merge(10, 'a', -5, -2), merge(20, 'b', 1), merge(30, 'c')];
    expect(mergedTotals(week(events))).toEqual({ merged: 3, cpuCores: -4, memoryGiB: -2 });
    expect(mergedTotals(week(events, { savings: { cpuCores: fill(168, 0), memoryGiB: fill(168, 0), basis: 'verified' } }))).toEqual({ merged: 3, cpuCores: -4, memoryGiB: -2 });
    expect(mergedTotals(week([]))).toEqual({ merged: 0, cpuCores: undefined, memoryGiB: undefined });
    expect(mergedTotals(fleet())).toBeUndefined();
  });

  test('are named the way their provider does', () => {
    expect(changeRequestLabel({ provider: 'github', number: 12 })).toBe('PR #12');
    expect(changeRequestLabel({ provider: 'gitlab', number: 12 })).toBe('MR !12');
    expect(changeRequestLabel({ provider: '' })).toBe('PR');
  });
});

describe('efficiency', () => {
  test('is usage divided by requests, null where one is missing', () => {
    const { cpu } = fleet({ cpu: { requested: [100, 0, null, 50], usage: [25, 5, 5, null] } });
    expect(efficiencySeries(cpu, 4)).toEqual([25, null, null, null]);
    expect(efficiencySeries(undefined, 2)).toEqual([null, null]);
  });

  test('compares the last day with the first', () => {
    const { cpu } = fleet({ timestamps: steps(72), cpu: { requested: [...fill(36, 400), ...fill(36, 100)], usage: fill(72, 50) } });
    expect(fleetEfficiency(cpu, HOUR)).toEqual({ used: 50, percent: 50, before: 12.5 });
    const { cpu: short } = fleet({ timestamps: steps(30), cpu: { requested: fill(30, 100), usage: fill(30, 50) } });
    expect(fleetEfficiency(short, HOUR)?.before).toBeUndefined();
    expect(fleetEfficiency(undefined, HOUR)).toBeUndefined();
  });

  test('a trend that goes below zero keeps zero on its axis', () => {
    const { domain, ticks } = signedScale([null, -6, 247], fleetUnit('cpu', 247));
    expect(domain[0]).toBeLessThanOrEqual(-6);
    expect(domain[1]).toBeGreaterThanOrEqual(247);
    expect(ticks).toContain(0);
    expect(signedScale([-3, -1], fleetUnit('cpu', 0)).ticks).toContain(0);
    expect(signedScale([null], fleetUnit('cpu', 0)).domain[0]).toBe(0);
  });
});
