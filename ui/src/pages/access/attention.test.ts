import { afterEach, describe, expect, test } from 'bun:test';
import type { AttentionSource } from '@/areas/types';
import type { ServerState } from '@/lib/server';
import { handle } from '@/mocks/handle';
import type { ScenarioName } from '@/mocks/scenarios';
import { changes } from '../changes/area';
import { groupAttention, providerAttention } from './attention';

const [approvals] = changes.attention!;
const real = globalThis.fetch;
afterEach(() => {
  globalThis.fetch = real;
});

/** What Home gets from a source for somebody of the mock server, or undefined when it doesn't ask. */
async function itemsOf(source: AttentionSource, scenario: ScenarioName, clusters: string[] = []) {
  const ask = (url: string) => handle({ method: 'GET', url: url.replace(/^https?:\/\/[^/]+/, '') }, scenario);
  const info = await ask('/api/v2/server-info').json();
  const { signIn } = await ask('/api/v2/auth/session').json();
  if (!source.shown!({ info, signIn: signIn.enabled ? signIn : undefined } as ServerState)) return undefined;
  globalThis.fetch = (async (request: Request) => ask(request.url)) as unknown as typeof fetch;
  return source.load(clusters);
}

describe('changes that wait for an approval', () => {
  test('are only those that somebody can approve, so not their own', async () => {
    const admin = (await itemsOf(approvals, 'person'))!;
    const approver = (await itemsOf(approvals, 'approver'))!;
    expect(admin).toHaveLength(2);
    expect(admin.map((item) => item.action.to)).not.toContain('/changes/chg_16');
    expect(approver.length).toBeGreaterThan(0);
    expect(approver.length).toBeLessThan(admin.length);
    for (const item of approver) {
      expect(item.text).toStartWith('prod-east, ');
      expect(item.action.to).toMatch(/^\/changes\/chg_\d+$/);
      expect(item.since).toBeGreaterThan(0);
    }
  });

  test('are of the picked clusters', async () => {
    expect((await itemsOf(approvals, 'person', ['staging']))!).toEqual([]);
  });

  test('are counted in the navigation', async () => {
    const { shown, load } = changes.nav!.count!;
    const count: AttentionSource = { id: 'count', what: '', shown, load: async (clusters) => Array(await load(clusters)).fill(undefined) };
    for (const scenario of ['person', 'approver'] as const) {
      expect((await itemsOf(count, scenario))!.length).toBe((await itemsOf(approvals, scenario))!.length);
    }
    expect(await itemsOf(count, 'person', ['staging'])).toEqual([]);
    for (const scenario of ['full', 'viewer', 'nogroups'] as const) expect(await itemsOf(count, scenario)).toBeUndefined();
  });

  test('are not asked for without sign-in or the role', async () => {
    for (const scenario of ['full', 'viewer', 'nogroups'] as const) expect(await itemsOf(approvals, scenario)).toBeUndefined();
  });
});

test('an expired certificate of an identity provider needs an admin, and only when there is one', async () => {
  const items = (await itemsOf(providerAttention, 'certificate'))!;
  expect(items.map(({ id, tone, title, action }) => [id, tone, title, action.to])).toEqual([['partners', 'warn', 'The certificate of Partner login has expired', '/access']]);
  expect(items[0].text).toContain('replace the metadata file');
  for (const scenario of ['person', 'approver'] as const) expect(await itemsOf(providerAttention, scenario)).toBeUndefined();
});

describe('the groups of the identity provider', () => {
  test('that are empty after a restore, and without admins, need an admin', async () => {
    const items = (await itemsOf(groupAttention, 'restored'))!;
    expect(items.map(({ id, tone, action }) => [id, tone, action.to])).toEqual([
      ['admins-0', 'bad', '/groups'],
      ['sync-main', 'bad', '/groups'],
    ]);
  });

  test('are fine otherwise', async () => {
    expect(await itemsOf(groupAttention, 'person')).toEqual([]);
  });

  test('are not asked for where the caller could do nothing about them', async () => {
    for (const scenario of ['full', 'approver', 'nogroups'] as const) expect(await itemsOf(groupAttention, scenario)).toBeUndefined();
  });
});
