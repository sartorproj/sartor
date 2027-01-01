import { describe, expect, test } from 'bun:test';
import { layoutEvents, linePath, stepsWithin, timelineEntries, timeTicks, valueTicks, visibleGaps, type TimelineEvent } from './timeline';

const HOUR = 3_600_000;
const ev = (id: string, time: number, label = `Event ${id}`, tone?: TimelineEvent['tone']): TimelineEvent => ({ id, time, label, tone });
const noOverlap = (marks: ReturnType<typeof layoutEvents>) => marks.every((m, i) => i === 0 || marks[i - 1].left + marks[i - 1].width <= m.left);

test('steps start and end with the time shown', () => {
  expect(stepsWithin([{ time: 1, value: 1 }, { time: 5, value: 2 }, { time: 12, value: 3 }, { time: 30, value: 4 }], 10, 20)).toEqual([{ time: 10, value: 2 }, { time: 12, value: 3 }, { time: 20, value: 3 }]);
  expect(stepsWithin([], 10, 20)).toEqual([]);
});

describe('layoutEvents', () => {
  test('is fast with many events, and loses none', () => {
    const events = Array.from({ length: 50_000 }, (_, i) => ev(String(i), (i / 50_000) * 100, i % 7 ? 'Restarted' : 'Out of memory', i === 40_000 ? 'bad' : 'info'));
    const start = performance.now();
    const marks = layoutEvents(events, 0, 100, 900);
    // It took many seconds when it copied the groups; this leaves room for a slow machine.
    expect(performance.now() - start).toBeLessThan(1000);
    expect(marks.flatMap((m) => m.events)).toHaveLength(50_000);
    expect(marks.filter((m) => m.tone === 'bad')).toHaveLength(1);
    expect(noOverlap(marks)).toBe(true);
  });

  test('events far apart stay alone, in the order of time', () => {
    const marks = layoutEvents([ev('b', 80), ev('a', 10)], 0, 100, 900);
    expect(marks.map((m) => m.label)).toEqual(['Event a', 'Event b']);
    expect(marks[0].left).toBe(90);
  });

  test('those that would overlap become one mark with the worst tone', () => {
    const [mark, ...rest] = layoutEvents([ev('a', 50, 'Merged', 'good'), ev('b', 51, 'Firing', 'bad')], 0, 100, 900);
    expect(rest).toEqual([]);
    expect(mark).toMatchObject({ label: '2 events', tone: 'bad', x: 450 });
    expect(mark.events.map((e) => e.id)).toEqual(['a', 'b']);
  });

  test('equal labels are counted under their name', () => {
    const marks = layoutEvents([1, 2, 3].map((i) => ev(String(i), 50, 'Out of memory')), 0, 100, 900);
    expect(marks.map((m) => m.label)).toEqual(['Out of memory, 3×']);
  });

  test('nothing overlaps or leaves the axis, however many there are and however narrow it is', () => {
    for (const width of [1, 40, 260, 900, 2400]) {
      for (const count of [1, 7, 60, 1000]) {
        const events = Array.from({ length: count }, (_, i) => ev(String(i), (i * 37) % 101, i % 3 ? 'Scaled from 4 to 6 replicas' : 'Restart'));
        const marks = layoutEvents(events, 0, 100, width);
        expect(noOverlap(marks)).toBe(true);
        expect(marks.every((m) => m.left >= 0 && m.left + m.width <= width + 0.001)).toBe(true);
        expect(marks.flatMap((m) => m.events)).toHaveLength(events.filter((e) => e.time <= 100).length);
      }
    }
  });

  test('an event at the very end is moved in, and one outside is left out', () => {
    const [mark, ...rest] = layoutEvents([ev('end', 100), ev('later', 101), ev('before', -1)], 0, 100, 900);
    expect(rest).toEqual([]);
    expect(mark.x).toBe(900);
    expect(mark.left + mark.width).toBe(900);
  });

  test('without a time span or a width there is nothing to place', () => {
    expect(layoutEvents([ev('a', 5)], 5, 5, 900)).toEqual([]);
    expect(layoutEvents([ev('a', 5)], 0, 10, 0)).toEqual([]);
  });
});

describe('timeTicks', () => {
  const from = new Date(2026, 11, 28, 9, 12).getTime();

  test('are round and far enough apart', () => {
    for (const hours of [0.5, 5, 24, 24 * 7, 24 * 30, 24 * 400]) {
      for (const width of [250, 900]) {
        const ticks = timeTicks(from, from + hours * HOUR, width);
        expect(ticks.length).toBeLessThanOrEqual(width / 60);
        for (const t of ticks) expect(new Date(t.time).getMinutes() % 5 === 0 || hours < 1).toBe(true);
        for (let i = 1; i < ticks.length; i++) expect(((ticks[i].time - ticks[i - 1].time) / (hours * HOUR)) * width).toBeGreaterThan(60);
      }
    }
  });

  test('of days are at midnight', () => {
    const ticks = timeTicks(from, from + 7 * 24 * HOUR, 900);
    expect(ticks).toHaveLength(7);
    for (const t of ticks) expect(new Date(t.time).getHours()).toBe(0);
  });

  test('are none for no time', () => {
    expect(timeTicks(from, from, 900)).toEqual([]);
  });
});

test('gaps are cut to the time shown', () => {
  expect(visibleGaps([{ from: -10, to: 5 }, { from: 90, to: 200 }, { from: 200, to: 300 }, { from: 7, to: 7 }], 0, 100)).toEqual([
    { from: 0, to: 5 },
    { from: 90, to: 100 },
  ]);
});

test('the list has the events and gaps of all rows, newest first', () => {
  const entries = timelineEntries(
    [
      { id: 'a', label: 'Alerts', events: [ev('1', 10), ev('old', -5)] },
      { id: 'd', label: 'Deployments', events: [ev('2', 40)], gaps: [{ from: 20, to: 30 }] },
    ],
    0,
    100,
  );
  expect(entries.map((e) => [e.row, e.event?.id ?? 'gap'])).toEqual([['Deployments', '2'], ['Deployments', 'gap'], ['Alerts', '1']]);
});

describe('linePath', () => {
  const same = (v: number) => v;

  test('has a hole where nothing was measured', () => {
    const points = [{ time: 0, value: 1 }, { time: 1, value: 2 }, { time: 2, value: null }, { time: 3, value: 4 }];
    expect(linePath(points, same, same)).toBe('M0.0 1.0L1.0 2.0M3.0 4.0');
  });

  test('a stepped line keeps its value until the next', () => {
    expect(linePath([{ time: 0, value: 1 }, { time: 5, value: 3 }], same, same, true)).toBe('M0.0 1.0H5.0V3.0');
  });

  test('is empty without values', () => {
    expect(linePath([{ time: 0, value: null }, { time: 1, value: NaN }], same, same)).toBe('');
  });
});

test('the values of an axis are round and reach above the highest one', () => {
  expect(valueTicks(1.7)).toEqual([0, 1, 2]);
  expect(valueTicks(100)).toEqual([0, 50, 100]);
  expect(valueTicks(0.3)).toEqual([0, 0.1, 0.2, 0.3]);
  for (const max of [0.0007, 1, 13, 999, 12345]) expect(valueTicks(max).at(-1)!).toBeGreaterThanOrEqual(max);
  for (const max of [0, -1, NaN, Infinity]) expect(valueTicks(max)).toEqual([0, 1]);
});
