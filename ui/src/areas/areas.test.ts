import { describe, expect, test } from 'bun:test';
import { House } from 'lucide-react';
import { matchRoutes } from 'react-router';
import { serverState } from '@/lib/server';
import { cluster, serverInfo } from '@/lib/v2/testFixtures';
import { AREAS } from '.';
import { areaAt, phoneAreas, tabsAt, visibleAreas } from './navigation';
import type { Area } from './types';

const paths = AREAS.flatMap((area) => Object.keys(area.routes));
const redirects = AREAS.flatMap((area) => Object.entries(area.redirects ?? {}));
const server = serverState(serverInfo(), { items: [cluster('example-east'), cluster('example-west')] });
const limited = serverState(serverInfo({ caller: { role: 'viewer', authenticated: true, clusters: ['example-west'] } }), { items: [cluster('example-west')] });
/** As the router compares them: what the parameters are called doesn't matter. */
const shape = (path: string) => path.replace(/:\w+/g, ':');

describe('the rules for every area', () => {
  test('ids and addresses are there once', () => {
    const ids = AREAS.map((area) => area.id);
    expect(new Set(ids).size).toBe(ids.length);
    const all = [...paths, ...redirects.map(([from]) => from)].map(shape);
    expect(all.filter((path, i) => all.indexOf(path) !== i)).toEqual([]);
    for (const path of all) expect(path).toStartWith('/');
  });

  test('the navigation and its tabs lead to pages of the same area', () => {
    for (const area of AREAS) {
      if (!area.nav) continue;
      const { to, tabs } = area.nav;
      for (const target of [to, ...(tabs ?? []).map((tab) => tab.to)]) expect(Object.keys(area.routes)).toContain(target);
      if (tabs) expect(tabs[0].to).toBe(to);
    }
  });

  test('old addresses lead to a page, not to another old address', () => {
    for (const [, to] of redirects) expect(paths).toContain(to);
  });

  test('every page can be loaded', async () => {
    for (const area of AREAS) {
      for (const [path, load] of Object.entries(area.routes)) expect(typeof (await load()).default, path).toBe('function');
    }
  });

  test('sources and tabs of workloads have an id once', () => {
    for (const ids of [AREAS.flatMap((a) => a.attention ?? []).map((s) => s.id), AREAS.flatMap((a) => a.timeline ?? []).map((s) => s.id), AREAS.flatMap((a) => a.workloadTabs ?? []).map((t) => t.path)]) {
      expect(new Set(ids).size).toBe(ids.length);
    }
  });
});

test('every address of before still leads somewhere', () => {
  const before = ['/', '/clusters', '/clusters/c/namespaces/n/workloads/Deployment/w', '/clusters/c/tailorings/n/t', '/tailorings', '/tailorings/n/t', '/fitprofiles', '/clusters/c/namespaces/n/fit-profiles/p', '/fitprofiles/n/p', '/atelier', '/generator', '/costs', '/analytics', '/discovery', '/changes', '/changes/1', '/policies', '/new-policy', '/policies/p', '/policies/p/edit', '/overrides', '/new-cluster', '/clusters/c/bootstrap-token', '/node-blockers', '/node-blockers/nodes'];
  const known = [...paths, ...redirects.map(([from]) => from)].map((path) => ({ path }));
  for (const path of before) expect(matchRoutes(known, path), path).not.toBeNull();
});

test('a page belongs to its area, wherever its address starts', () => {
  const at = (path: string) => areaAt(AREAS, path)?.id;
  expect(at('/')).toBe('home');
  expect(at('/clusters')).toBe('clusters');
  expect(at('/clusters/c/bootstrap-token')).toBe('clusters');
  expect(at('/clusters/c/namespaces/n/workloads/Deployment/w')).toBe('workloads');
  expect(at('/clusters/c/namespaces/n/fit-profiles/p')).toBe('policies');
  expect(at('/overrides')).toBe('policies');
  expect(at('/nothing')).toBeUndefined();
});

test('the tabs are on the pages they lead to, and only those the caller may open', () => {
  const labels = (path: string, of = server) => tabsAt(AREAS, path, of)?.tabs.map((tab) => tab.label);
  expect(labels('/savings/costs')).toEqual(['Savings', 'Costs']);
  expect(labels('/policies/production')).toBeUndefined();
  expect(labels('/changes')).toBeUndefined();
  // One tab alone says nothing.
  expect(labels('/savings', limited)).toBeUndefined();
});

test('an area without pages, or hidden for this server, is not in the navigation', () => {
  const ids = (of = server) => visibleAreas(AREAS, of).map((area) => area.id);
  expect(ids()).toEqual(expect.arrayContaining(['home', 'changes', 'workloads', 'savings', 'clusters', 'policies', 'settings']));
  expect(visibleAreas([{ id: 'nodes', routes: {} }], server)).toEqual([]);
  expect(ids(limited)).not.toContain('clusters');
  expect(ids(serverState(undefined))).not.toContain('clusters');
  expect(ids()).toContain('nodes');
  expect(ids(serverState(serverInfo({ missing: [{ feature: 'consolidation', reason: 'x' }] })))).not.toContain('nodes');
});

test('an area leads to the first tab that the caller may open', () => {
  const area = (...shown: boolean[]): Area => ({
    id: 'access',
    nav: { group: 'setup', label: 'Access', icon: House, to: '/a', tabs: ['/a', '/b'].map((to, i) => ({ to, label: to, shown: () => shown[i] })) },
    routes: {},
  });
  expect(visibleAreas([area(true, true)], server)[0].nav.to).toBe('/a');
  expect(visibleAreas([area(false, true)], server)[0].nav.to).toBe('/b');
  expect(visibleAreas([area(false, false)], server)).toEqual([]);
});

test('alerts and integrations are there for servers that have them, and their tabs for callers who may see them', () => {
  const features = ['alerts', 'alertRoutes', 'clusterChanges', 'integrations'];
  const state = (more: Parameters<typeof serverInfo>[0]) => serverState(serverInfo({ features, ...more }), { items: [cluster('example-east')] });
  const ids = (of: ReturnType<typeof state>) => visibleAreas(AREAS, of).map((area) => area.id);
  expect(ids(state({}))).toEqual(expect.arrayContaining(['alerts', 'integrations']));
  expect(ids(server)).not.toContain('alerts');
  expect(ids(server)).not.toContain('integrations');
  const off = state({ missing: [{ feature: 'alerts', reason: 'No database' }] });
  expect(ids(off)).not.toContain('alerts');
  const tabs = (path: string, of: ReturnType<typeof state>) => tabsAt(AREAS, path, of)?.tabs.map((tab) => tab.label);
  expect(tabs('/alerts', state({}))).toEqual(['Alerts', 'Incidents']);
  expect(tabs('/integrations', state({}))).toEqual(['Connections', 'Alert routes']);
  const some = state({ caller: { role: 'admin', authenticated: true, clusters: ['example-east'] } });
  expect([tabs('/alerts', some), tabs('/integrations', some)]).toEqual([undefined, undefined]);
  // What isn't set up says why on the timeline, and what the server doesn't know isn't there.
  const rows = (of: ReturnType<typeof state>) => AREAS.flatMap((a) => a.timeline ?? []).filter((s) => ['alerts', 'changes', 'kubernetes', 'promotions'].includes(s.id) && (!s.shown || s.shown(of))).map((s) => [s.id, s.missing?.(of)]);
  expect(rows(off)).toEqual([['alerts', 'No database'], ['changes', undefined], ['kubernetes', undefined]]);
  expect(rows(server)).toEqual([]);
});

test('a phone shows three areas, with alerts as soon as there are any', () => {
  const ids = (areas: Area[]) => phoneAreas(visibleAreas(areas, server)).map((area) => area.id);
  const areas = ['home', 'alerts', 'changes', 'workloads', 'savings'].map((id): Area => ({ id, nav: { label: id, icon: House, to: `/${id}` }, routes: {} }));
  expect(ids(areas)).toEqual(['home', 'alerts', 'workloads']);
  expect(ids(areas.filter((area) => area.id !== 'alerts'))).toEqual(['home', 'changes', 'workloads']);
});
