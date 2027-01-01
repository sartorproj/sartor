import { describe, expect, test } from 'bun:test';
import { handle, matchPath } from './handle.ts';
import { SCENARIOS, type ScenarioName } from './scenarios.ts';

const NOW = Date.parse('2026-12-30T14:00:00Z');
const get = (path: string, scenario: ScenarioName = 'full') => handle({ method: 'GET', url: `/api/v2${path}` }, scenario, NOW);

test('paths match part by part', () => {
  expect(matchPath('/changes/:change', '/changes/chg_1')).toEqual({ change: 'chg_1' });
  expect(matchPath('/policies/:policy', '/policies/a%20b')).toEqual({ policy: 'a b' });
  expect(matchPath('/changes/:change', '/changes')).toBeUndefined();
  expect(matchPath('/changes', '/policies')).toBeUndefined();
});

test('the same time gives the same answer, and all answers fit together', async () => {
  expect(await get('/workloads').text()).toBe(await get('/workloads').text());
  const { items, total, totals } = await get('/workloads').json();
  expect(total).toBe(51);
  const savings = await get('/analytics/savings').json();
  expect(savings.totals).toEqual(totals);
  for (const w of items) expect(get(`/clusters/${w.cluster}/namespaces/${w.namespace}/workloads/${w.kind}/${w.name}`).status).toBe(200);
  const { items: changes } = await get('/changes?phase=all').json();
  for (const c of changes) expect(get(`/changes/${c.id}`).status).toBe(200);
});

describe('scenarios', () => {
  test('all but a missing server say who is asking', async () => {
    for (const [name, scenario] of Object.entries(SCENARIOS)) {
      const answer = get('/server-info', name as ScenarioName);
      if ('server' in scenario) expect(answer.ok).toBe(false);
      else expect((await answer.json()).caller).toEqual(scenario.caller);
    }
  });

  test('a new server has a cluster and nothing else', async () => {
    expect((await get('/clusters', 'empty').json()).items).toHaveLength(1);
    for (const path of ['/workloads', '/changes', '/policies']) expect((await get(path, 'empty').json()).items).toEqual([]);
  });

  test('a limited key sees only its cluster, and no costs', async () => {
    const { items } = await get('/workloads', 'limited').json();
    expect(new Set(items.map((w: { cluster: string }) => w.cluster))).toEqual(new Set(['prod-west']));
    expect(get('/costs', 'limited').status).toBe(403);
  });

  test('an old server answers without a problem document', async () => {
    expect(get('/server-info', 'old').status).toBe(404);
    expect(get('/server-info', 'old').headers.get('content-type')).not.toContain('json');
  });

  test('policies need a database', () => {
    expect(get('/policies', 'nodb').status).toBe(501);
  });
});

describe('alerts', () => {
  const send = (method: string, path: string, body?: unknown, scenario: ScenarioName = 'full') => handle({ method, url: `/api/v2${path}`, body }, scenario, NOW);

  test('thousands of them are read page by page, each once', async () => {
    const ids: string[] = [];
    let token: string | undefined = '0';
    let total = 0;
    while (token) {
      const page: { items: { id: string }[]; total: number; nextPageToken?: string } = await get(`/alerts?pageSize=200&pageToken=${token}`, 'many').json();
      ids.push(...page.items.map((a) => a.id));
      ({ total, nextPageToken: token } = page);
    }
    expect(ids.length).toBeGreaterThan(3000);
    expect([new Set(ids).size, total]).toEqual([ids.length, ids.length]);
  });

  test('a key for one cluster sees no others, and nothing that is in none', async () => {
    const { items } = await get('/alerts', 'limited').json();
    expect(new Set(items.map((a: { cluster?: string }) => a.cluster))).toEqual(new Set(['prod-west']));
    expect((await get('/incidents', 'limited').json()).items).toEqual([]);
    expect(get('/alert-routes', 'limited').status).toBe(403);
    expect(get('/alerts/alr_0', 'limited').status).toBe(404);
  });

  test('a fix is only sent as it was shown', async () => {
    expect(send('POST', '/alerts/alr_0/fix', { version: 'v1' }).status).toBe(202);
    expect((await send('POST', '/alerts/alr_0/fix', { version: 'v0' }).json()).code).toBe('fix_changed');
    expect((await send('POST', '/alerts/alr_1/fix', { version: 'v1' }).json()).code).toBe('fix_not_possible');
    expect(send('POST', '/alerts/alr_0/fix', { version: 'v1' }, 'viewer').status).toBe(403);
    expect(get('/alerts/alr_0/logs', 'viewer').status).toBe(403);
  });

  test('servers without a database say so, and those of before know none of it', () => {
    for (const path of ['/alerts', '/incidents', '/alert-routes', '/cluster-changes', '/promotions']) expect([get(path, 'nodb').status, get(path, 'previous').status]).toEqual([501, 404]);
    expect([get('/integrations', 'nodb').status, get('/integrations', 'previous').status]).toEqual([200, 404]);
  });
});

test('what it does not know is said, not made up', async () => {
  expect((await get('/nope').json()).code).toBe('not_implemented');
  expect(handle({ method: 'DELETE', url: '/api/v2/policies/defaults' }, 'full', NOW).status).toBe(501);
});
