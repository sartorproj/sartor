import { afterEach, expect, test } from 'bun:test';
import { handle } from '@/mocks/handle';
import type { ScenarioName } from '@/mocks/scenarios';
import { alertsTimeline, changesTimeline, firingAlerts, kubernetesTimeline, promotionsTimeline } from './sources';

const NOW = Date.parse('2026-12-30T14:00:00Z');
const DAY = 86_400_000;
const WORKLOAD = { cluster: 'prod-east', namespace: 'shop', kind: 'Deployment', name: 'checkout-api' };
const realFetch = globalThis.fetch;
afterEach(() => {
  globalThis.fetch = realFetch;
});

function answer(change: (path: string, response: Response) => Response | Promise<Response> = (_, r) => r, scenario: ScenarioName = 'full') {
  const asked: URL[] = [];
  globalThis.fetch = (async (input: Request) => {
    const url = new URL(input.url, 'http://mock');
    asked.push(url);
    return change(url.pathname, handle({ method: input.method, url: url.pathname + url.search }, scenario, NOW));
  }) as unknown as typeof fetch;
  return asked;
}

test('Home gets the critical alerts first, and none that are only information', async () => {
  const asked = answer();
  const items = await firingAlerts.load([]);
  expect(items[0].tone).toBe('bad');
  expect(items.some((i) => i.title.startsWith('Disk is'))).toBe(false);
  expect(asked.every((u) => u.searchParams.getAll('state').join() === 'firing')).toBe(true);
});

test('the rows of a workload ask only for it and its time', async () => {
  const asked = answer();
  const results = await Promise.all([alertsTimeline, changesTimeline, kubernetesTimeline, promotionsTimeline].map((s) => s.load(WORKLOAD, NOW - 3 * DAY, NOW)));
  for (const { events } of results) expect(events.length).toBeGreaterThan(0);
  for (const url of asked) {
    expect([url.searchParams.get('name'), url.searchParams.get('since')]).toEqual(['checkout-api', new Date(NOW - 3 * DAY).toISOString()]);
  }
});

test('gaps of the recording are in the row, each only where something can be missing', async () => {
  answer();
  const from = NOW - 7 * DAY;
  const changes = (await changesTimeline.load(WORKLOAD, from, NOW)).gaps ?? [];
  const kubernetes = (await kubernetesTimeline.load(WORKLOAD, from, NOW)).gaps ?? [];
  expect(changes.map((g) => g.reason)).toEqual(['There were more changes than the agent could keep. At least 180 changes are missing.']);
  expect(kubernetes).toHaveLength(2);
});

test('a list that never ends is cut, and the rest is a gap', async () => {
  const asked = answer((path, r) => (path.endsWith('/promotions') ? r.json().then((body: object) => Response.json({ ...body, nextPageToken: 'more' })) : r));
  const { gaps } = await promotionsTimeline.load(WORKLOAD, NOW - 7 * DAY, NOW);
  expect(asked).toHaveLength(5);
  expect(gaps).toMatchObject([{ from: NOW - 7 * DAY }]);
});

test('a key that may not see the project of Kargo gets told, and not that nothing was promoted', async () => {
  const none = (path: string, r: Response) => (path.endsWith('/promotions') ? Response.json({ items: [] }) : r);
  const load = async (scenario: ScenarioName) => {
    answer(none, scenario);
    return (await promotionsTimeline.load(WORKLOAD, NOW - DAY, NOW)).gaps ?? [];
  };
  expect(await load('namespace')).toMatchObject([{ from: NOW - DAY, to: NOW, label: 'Not visible' }]);
  expect(await load('full')).toEqual([]);
});
