import { describe, expect, mock, test } from 'bun:test';
import { QueryClient, QueryObserver } from '@tanstack/react-query';
import type { TimelineSource } from '@/areas/types';
import { GIB } from '@/lib/resourceUnits';
import type { ServerState } from '@/lib/server';
import type { TimelineEvent } from '@/lib/timeline';
import type { Schemas } from '@/lib/v2/client';
import { CANT_READ, changesRow, limitSteps, memoryRow, planSources, scalingRow, sourceQuery, sourceRow, usageChart } from './timelineRows';

const SERVER = { clusters: [], agentsUnavailable: false, showClusters: false } as ServerState;
const TARGET = { cluster: 'example-east', namespace: 'apps', kind: 'Deployment', name: 'example-api' };
const HOUR = 3_600_000;
const AT = Date.parse('2026-01-02T10:00:00Z');
const iso = (hours: number) => new Date(AT + hours * HOUR).toISOString();

const event = (over: Partial<TimelineEvent> = {}): TimelineEvent => ({ id: 'a', time: AT, label: 'Alert', ...over });

/** Opens the rows as the page does, and waits until all that is loaded is there. */
async function rowsOf(...sources: TimelineSource[]) {
  const client = new QueryClient();
  return Promise.all(
    planSources(sources, SERVER).map(async (plan) => {
      const observer = new QueryObserver(client, { ...sourceQuery(plan, TARGET, 24), refetchInterval: false as const, retry: false });
      const stop = observer.subscribe(() => {});
      for (let i = 0; i < 50 && observer.getCurrentResult().isFetching; i++) await new Promise((done) => setTimeout(done, 1));
      stop();
      return sourceRow(plan, observer.getCurrentResult());
    }),
  );
}

describe('rows of other areas', () => {
  test('are left out and not loaded when the server is too old for them', async () => {
    const load = mock(async () => ({ events: [event()] }));
    const missing = mock(() => 'Not connected');
    expect(await rowsOf({ id: 'alerts', label: 'Alerts', shown: () => false, missing, load })).toEqual([]);
    expect(load).not.toHaveBeenCalled();
    expect(missing).not.toHaveBeenCalled();
  });

  test('say what is missing, and are not loaded then', async () => {
    const load = mock(async () => ({ events: [event()] }));
    expect(await rowsOf({ id: 'mesh', label: 'Mesh', shown: () => true, missing: () => 'No service mesh is connected', load })).toEqual([{ id: 'mesh', label: 'Mesh', events: [], state: 'No service mesh is connected' }]);
    expect(load).not.toHaveBeenCalled();
  });

  test('are loaded for the time shown when nothing is missing', async () => {
    const load = mock(async (_: unknown, from: number, to: number) => ({ events: [event({ time: to })], gaps: [{ from, to: from + 1 }] }));
    const [row] = await rowsOf({ id: 'alerts', label: 'Alerts', missing: () => undefined, load });
    expect(row).toMatchObject({ id: 'alerts', label: 'Alerts', events: [{ label: 'Alert' }], gaps: [{}] });
    expect(row.state).toBeUndefined();
    expect(load).toHaveBeenCalledTimes(1);
    const [workload, from, to] = load.mock.calls[0];
    expect(workload).toEqual(TARGET);
    expect(to - from).toBe(24 * HOUR);
  });

  test('one that fails says so, and the others stay', async () => {
    const rows = await rowsOf({ id: 'a', label: 'A', load: () => Promise.reject(new Error('Boom')) }, { id: 'b', label: 'B', load: async () => ({ events: [event()] }) });
    expect(rows[0]).toEqual({ id: 'a', label: 'A', events: [], state: CANT_READ });
    expect(rows[1].events).toHaveLength(1);
  });

  test('what was loaded stays when it fails later', () => {
    const plan = { source: { id: 'a', label: 'A', load: async () => ({ events: [] }) } };
    expect(sourceRow(plan, { data: { events: [event()] }, error: new Error('Boom') })).toMatchObject({ events: [{ id: 'a' }] });
  });

  test('only https is a link', () => {
    const plan = { source: { id: 'a', label: 'A', load: async () => ({ events: [] }) } };
    const links = ['https://git.example.com/1', 'http://git.example.com/1', 'javascript:alert(1)', '//example.com'].map((href, i) => event({ id: `${i}`, href }));
    expect(sourceRow(plan, { data: { events: links } }).events.map((e) => e.href)).toEqual(['https://git.example.com/1', undefined, undefined, undefined]);
  });
});

const change = (over: Partial<Schemas['Change']> = {}): Schemas['Change'] => ({
  id: 'chg_1',
  workload: { ...TARGET, group: 'apps' },
  phase: 'verified',
  applyWith: 'pullRequest',
  provider: 'github',
  number: 12,
  url: 'https://git.example.com/12',
  state: 'merged',
  createdAt: iso(0),
  mergedAt: iso(1),
  rolledOutAt: iso(2),
  before: [{ name: 'app', requests: { memory: '1Gi' }, limits: { memory: '1Gi' } }],
  written: [{ name: 'app', requests: { memory: '2Gi' }, limits: { memory: '2Gi' } }],
  verification: { phase: 'Verified', message: 'Nothing got worse.', checkedAt: iso(74) },
  ...over,
});

describe('what Sartor changed', () => {
  test('each step of a change is an event that leads to it', () => {
    const { events, gaps } = changesRow({ changes: [change()] });
    expect(events.map((e) => [e.label, (e.time - AT) / HOUR])).toEqual([
      ['PR #12 opened', 0],
      ['PR #12 merged', 1],
      ['PR #12 live', 2],
      ['Verified after PR #12', 74],
    ]);
    expect(events.every((e) => e.to === '/changes/chg_1' && !e.href)).toBe(true);
    expect(events[0].detail).toContain('from');
    expect(gaps).toBeUndefined();
  });

  test('without a pull request, with times that are missing or wrong', () => {
    const waiting = change({ phase: 'proposed', number: undefined, mergedAt: undefined, rolledOutAt: undefined, verification: undefined });
    expect(changesRow({ changes: [waiting] }).events.map((e) => e.label)).toEqual(['Change waits for a pull request']);
    expect(changesRow({ changes: [change({ createdAt: '', mergedAt: 'soon', verification: { phase: 'Regressed', checkedAt: 5 } })] }).events.map((e) => e.label)).toEqual(['PR #12 live']);
  });

  test('what was not loaded is a gap, never "nothing happened"', () => {
    expect(changesRow({ changes: [change(), change({ id: 'chg_0', createdAt: iso(-50) })], more: true }).gaps).toEqual([{ from: 0, to: AT - 50 * HOUR, reason: expect.any(String) }]);
    expect(changesRow({}).state).toBe('Loading…');
    expect(changesRow({ error: new Error('Boom') }).state).toBe(CANT_READ);
  });
});

describe('what the metrics know', () => {
  test('pods that were added and removed', () => {
    const count = (...values: number[]) => ({ points: [], podCount: values.map((value, i) => ({ timestamp: i * 60, value })) });
    expect(scalingRow({ data: count(2, 2, 3, 1) }).events.map((e) => [e.time, e.label])).toEqual([
      [120_000, '2 to 3 pods'],
      [180_000, '3 to 1 pod'],
    ]);
    expect(scalingRow({ data: count() }).state).toBe('The metrics have no pod counts');
    expect(scalingRow({ data: count(2, 2) }).state).toBeUndefined();
    expect(scalingRow({ error: new Error('Boom') }).state).toBe(CANT_READ);
  });

  test('running out of memory, as far as it is known', () => {
    const last = memoryRow([{ name: 'app', noCPULimit: false, oomKills: 3, lastOOMKill: new Date(AT) }]);
    expect(last.events).toMatchObject([{ time: AT, label: 'Out of memory', tone: 'bad', detail: expect.stringContaining('The last of 3') }]);
    expect(memoryRow([{ name: 'app', noCPULimit: false, oomKills: 3 }]).state).toContain('not known when');
    expect(memoryRow([{ name: 'app', noCPULimit: false, oomKills: 3, oomKillsAtLeast: true }]).state).toBe('At least 3 OOM kills, but not known when');
    expect(memoryRow([{ name: 'app', noCPULimit: false, oomKills: 1, oomKillsAtLeast: true, lastOOMKill: new Date(AT) }]).events[0].detail).toContain('There can be more');
    expect(memoryRow([{ name: 'app', noCPULimit: false }]).state).toContain('not in the metrics');
    expect(memoryRow([{ name: 'app', noCPULimit: false, oomKills: 0 }])).toEqual({ id: 'pods', label: 'Pods', events: [] });
  });
});

describe('the chart', () => {
  test('the limit follows the changes that arrived, and then what is there now', () => {
    const steps = (current: number | undefined, analyzedAt?: string, ...changes: Schemas['Change'][]) => limitSteps(changes, 'app', 'memory', current, analyzedAt);
    expect(steps(2 * GIB, iso(100), change())).toEqual([{ time: 0, value: GIB }, { time: AT + 2 * HOUR, value: 2 * GIB }]);
    expect(steps(4 * GIB, iso(100), change()).at(-1)).toEqual({ time: AT + 100 * HOUR, value: 4 * GIB });
    expect(steps(undefined, iso(100), change()).at(-1)).toEqual({ time: AT + 100 * HOUR, value: null });
    expect(steps(GIB, iso(100), change({ rolledOutAt: undefined }))).toEqual([{ time: 0, value: GIB }]);
    expect(steps(undefined)).toEqual([]);
  });

  test('units, holes and a sample alone', () => {
    const chart = usageChart({ data: { points: [{ timestamp: 60, value: 512 }, { timestamp: 180, value: 1024 }, { timestamp: 240, value: 1536 }], podCount: [], gaps: [120], stepSeconds: 60 }, resource: 'memory', container: 'app', limit: [{ time: 0, value: 2 * GIB }] });
    expect(chart.label).toBe('Memory of the busiest pod, container app');
    expect(chart.points).toEqual([{ time: 60_000, value: 0.5 }, { time: 90_000, value: 0.5 }, { time: 120_000, value: null }, { time: 180_000, value: 1 }, { time: 240_000, value: 1.5 }]);
    expect(chart.limit).toEqual([{ time: 0, value: 2 }]);
    expect(chart.format(1.5)).toMatch(/1\.5\s?Gi/);
    expect(usageChart({ resource: 'cpu', limit: [] }).points).toEqual([]);
  });
});
