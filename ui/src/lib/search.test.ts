import { expect, test } from 'bun:test';
import { AREAS } from '@/areas';
import { visibleAreas } from '@/areas/navigation';
import { findPages, findWorkloads } from './search';
import { serverState } from './server';
import { serverInfo } from './v2/testFixtures';

const server = serverState(serverInfo());
const pages = (text: string, of = server) => findPages(visibleAreas(AREAS, of), of, text).map((hit) => hit.to);

test('pages are found by their names, also those of before', () => {
  expect(pages('sav')[0]).toBe('/savings');
  expect(pages('Atelier')[0]).toBe('/settings');
  expect(pages('analytics')).toEqual(['/savings']);
  expect(pages('cost analysis')).toEqual(['/savings/costs']);
  expect(pages('tailorings')).toEqual(['/workloads']);
  expect(pages('overview')).toEqual(['/']);
  expect(pages('fit PROFILES')[0]).toBe('/fitprofiles');
  expect(pages('zzz')).toEqual([]);
});

test('without a text all pages are there, except those the caller may not open', () => {
  expect(pages(' ')).toContain('/savings/costs');
  const limited = serverState(serverInfo({ caller: { role: 'viewer', authenticated: true, clusters: ['a'] } }));
  expect(pages('', limited)).not.toContain('/savings/costs');
  expect(pages('costs', limited)).toEqual([]);
});

const workload = (name: string, namespace = 'shop', cluster = 'east') => ({ name, namespace, cluster, kind: 'Deployment' });

test('the closest name is first, and more words narrow it down', () => {
  const all = [workload('old-api'), workload('api-gateway'), workload('api'), workload('web', 'api'), workload('api', 'billing', 'west')];
  expect(findWorkloads(all, 'API').map((w) => `${w.namespace}/${w.name}`)).toEqual(['shop/api', 'billing/api', 'shop/api-gateway', 'shop/old-api', 'api/web']);
  expect(findWorkloads(all, 'api west')).toEqual([all[4]]);
  expect(findWorkloads(all, 'api nowhere')).toEqual([]);
  expect(findWorkloads(all, '  ')).toEqual([]);
  // Not a pattern.
  expect(findWorkloads(all, 'a.i')).toEqual([]);
});
