import { describe, expect, test } from 'bun:test';
import { limitText, mayAddClusters, mayChangePolicy, mayManageAccess, mayOverride, mayReadAudit, mayReadNodes, mayRenewTokens, mayWritePolicies, placeText, policyClusters, seesNothing } from './access';
import { parseRule, roleOptions, ruleDifferences, ruleDraft, ruleSentence, subjectText, unknownClusters } from './accessRules';
import { covers, meet } from './names';
import { policyDraft, parsePolicy, inputOf, scopeText } from './policies';
import { accessRule, granted, policy, serverInfo } from './v2/testFixtures';

const at = (cluster: string, namespace = 'apps') => ({ cluster, namespace });

test('names with * stand for any characters, and nothing else in them is special', () => {
  expect(covers('team-*', 'team-a')).toBe(true);
  expect(covers('team-*', 'my-team-a')).toBe(false);
  expect(covers('a.b', 'axb')).toBe(false);
  expect(covers('a.*', 'axb')).toBe(false);
  expect(covers('*', '')).toBe(true);
  expect(covers('prod-*', 'prod-eu-*')).toBe(true);
  expect(covers('prod-eu-*', 'prod-*')).toBe(false);
  expect(covers('a*a', 'a')).toBe(false);
  expect(covers('a*b*c', 'axbyc')).toBe(true);
  expect(covers('a**b', 'ab')).toBe(true);
  expect(covers('*a*a*a*a*a*a*a*b', 'a'.repeat(63))).toBe(false);
  expect(covers('*a*a*a*a*a*a*a*b*', 'a'.repeat(200))).toBe(false);
  expect(meet('prod-*', 'prod-1')).toBe(true);
  expect(meet('prod-1', 'prod-2')).toBe(false);
});

describe('grants', () => {
  const mixed = granted({ role: 'viewer' }, { role: 'operator', clusters: ['prod-*'], namespaces: ['shop', 'team-*'] }, { role: 'approver', clusters: ['test'] });

  test('count only where they are given, whatever the strongest role is', () => {
    expect(mayOverride(mixed, at('prod-1', 'shop'))).toBe(true);
    expect(mayOverride(mixed, at('prod-1', 'team-a'))).toBe(true);
    expect(mayOverride(mixed, at('prod-1', 'other'))).toBe(false);
    expect(mayOverride(mixed, at('test', 'shop'))).toBe(false);
    expect([mayWritePolicies(mixed), mayManageAccess(mixed), mayReadAudit(mixed)]).toEqual([false, false, false]);
  });

  test('an admin of some clusters administers these', () => {
    const info = granted({ role: 'viewer' }, { role: 'admin', clusters: ['prod-*'] });
    expect([mayWritePolicies(info), mayAddClusters(info), mayRenewTokens(info, 'prod-1'), mayRenewTokens(info, 'test'), mayManageAccess(info), mayReadAudit(info)]).toEqual([true, false, true, false, false, true]);
    expect(policyClusters(info)).toEqual(['prod-*']);
    const scoped = (scope: object) => mayChangePolicy(info, policy('p', { scope }));
    expect(scoped({ include: [{ clusters: ['prod-1'] }] })).toBe(true);
    expect(scoped({ include: [{ clusters: ['prod-eu-*'] }] })).toBe(true);
    expect(scoped({ include: [{ clusters: ['*'] }] })).toBe(false);
    expect(scoped({ include: [{ clusters: ['prod-1'] }], otherNamespaces: true })).toBe(false);
    expect(scoped({})).toBe(false);
  });

  test('without API keys nobody administers, but everybody may override', () => {
    const open = serverInfo({ caller: { role: 'admin', grants: [{ role: 'admin' }], authenticated: false } });
    expect([mayOverride(open, at('a')), mayWritePolicies(open), mayManageAccess(open), mayReadAudit(open)]).toEqual([true, false, false, false]);
  });

  test('an older server has neither access rules nor this audit log, and the rest stays as it was', () => {
    const old = serverInfo({ caller: { role: 'admin', authenticated: true, clusters: ['a'] } });
    expect([mayManageAccess(old), mayReadAudit(old), mayOverride(old, at('a')), mayOverride(old, at('b')), mayWritePolicies(old)]).toEqual([false, false, true, false, true]);
    expect(mayManageAccess(serverInfo({ caller: { role: 'admin', authenticated: true } }))).toBe(false);
    expect(mayManageAccess(granted({ role: 'admin' }))).toBe(true);
  });

  test('say where in words', () => {
    expect(placeText({})).toBe('all clusters');
    expect(placeText({ clusters: ['a'], namespaces: ['x', 'y'] })).toBe('namespaces x, y in cluster a');
    expect(limitText(granted({ role: 'admin' }, { role: 'viewer', clusters: ['a'] }))).toBeUndefined();
    expect(limitText(granted({ role: 'viewer', clusters: ['a', 'b'] }))).toBe('a, b');
    expect(limitText(granted({ role: 'viewer', namespaces: ['x'] }, { role: 'operator', clusters: ['a'], namespaces: ['x'] }, { role: 'viewer', namespaces: ['x'] }))).toBe('namespace x in all clusters');
    expect(limitText(granted({ role: 'viewer', clusters: ['a'], namespaces: ['x'] }, { role: 'viewer', clusters: ['b'] }))).toBe('namespace x in cluster a; b');
  });

  test('a caller without any sees nothing', () => {
    expect(seesNothing(serverInfo({ caller: { role: 'viewer', authenticated: true, grants: [] } }))).toBe(true);
    expect(seesNothing(granted({ role: 'viewer', namespaces: ['x'] }))).toBe(false);
    expect(seesNothing(serverInfo())).toBe(false);
  });
});

test('a policy also says that it is about namespaces the caller does not see, and never sends that back', () => {
  const p = policy('p', { scope: { include: [{ clusters: ['a'] }], otherClusters: true, otherNamespaces: true } });
  expect(scopeText(p.scope)).toEndWith(', and other clusters and namespaces');
  expect(inputOf(p).scope).toEqual({ include: [{ clusters: ['a'] }] });
});

test('an admin of clusters with a pattern can name any of them in a policy', () => {
  const draft = policyDraft(policy('p', { scope: { include: [{ clusters: ['prod-1'] }] } }), ['prod-*']);
  expect(parsePolicy(draft, undefined, [], ['prod-*']).errors.include).toBeUndefined();
  expect(parsePolicy(draft, undefined, [], ['test-*']).errors.include).toContain('only test-*');
});

describe('access rules', () => {
  const draft = { name: 'shop', description: ' ', subject: { type: 'apiKey', id: 'key_1' }, role: 'operator' as const, clusters: 'a, b\na', namespaces: '' };

  test('leave out what is empty, because that means everywhere', () => {
    expect(parseRule(draft)).toEqual({ errors: {}, input: { description: undefined, subject: { type: 'apiKey', id: 'key_1' }, role: 'operator', clusters: ['a', 'b'], namespaces: undefined } });
  });

  test('admin is for everything, also when names were typed before', () => {
    expect(parseRule({ ...draft, role: 'admin', namespaces: 'x' }).input).toMatchObject({ role: 'admin', clusters: undefined, namespaces: undefined });
  });

  test('name what is missing or too much', () => {
    const { errors } = parseRule({ ...draft, name: 'Not Good', subject: { type: 'apiKey', id: '' }, role: '', namespaces: Array.from({ length: 101 }, (_, i) => `n${i}`).join(',') });
    expect(Object.keys(errors).sort()).toEqual(['name', 'namespaces', 'role', 'subject']);
    expect(parseRule({ ...draft, clusters: ' , ', namespaces: ',,' }).errors).toEqual({
      clusters: 'Name a cluster, or leave this empty for all',
      namespaces: 'Name a namespace, or leave this empty for all',
    });
    expect(parseRule({ ...draft, role: 'admin', clusters: ' , ', namespaces: ',,' }).errors).toEqual({});
  });

  test('an API key can never approve', () => {
    expect(roleOptions('apiKey').map((r) => r.value)).toEqual(['viewer', 'operator', 'admin']);
    expect(roleOptions('group').map((r) => r.value)).toContain('approver');
    expect(roleOptions('group').find((r) => r.value === 'operator')?.label).toContain('reads logs');
    expect(roleOptions('group').find((r) => r.value === 'approver')?.label).toContain('reads logs');
  });

  test('are said in a sentence', () => {
    expect(ruleSentence(accessRule('r', { clusters: ['a'], namespaces: ['x'] }))).toBe('The API key ci may change how workloads are sized, write to Git and read logs in namespace x in cluster a.');
    expect(ruleSentence(accessRule('r', { role: 'approver' }))).toContain('read logs and decide about changes');
    expect(subjectText({ type: 'apiKey', id: 'key_9' })).toBe('API key key_9');
    expect(subjectText({ type: 'group', id: 'g', name: 'Team' })).toBe('group Team');
  });

  test('a changed rule keeps its subject without the name the server adds', () => {
    expect(parseRule(ruleDraft(accessRule('r', { clusters: ['a'] }))).input).toEqual({ description: undefined, subject: { type: 'apiKey', id: 'key_1' }, role: 'operator', clusters: ['a'], namespaces: undefined });
  });

  test('what somebody else changed', () => {
    expect(ruleDifferences(accessRule('r'), accessRule('r', { role: 'viewer', namespaces: ['x'] })).map((d) => [d.label, d.before, d.after])).toEqual([
      ['Role', 'operator', 'viewer'],
      ['Where', 'all clusters', 'namespace x in all clusters'],
    ]);
  });

  test('clusters that are not there yet', () => {
    expect(unknownClusters('prod-*, prod-1, tets', ['prod-1'])).toEqual(['tets']);
  });

  test('reading nodes requires at least one whole-cluster grant', () => {
    expect(mayReadNodes(granted({ role: 'viewer' }))).toBe(true);
    expect(mayReadNodes(granted({ role: 'viewer', clusters: ['prod'] }))).toBe(true);
    expect(mayReadNodes(granted({ role: 'viewer', namespaces: ['shop'] }))).toBe(false);
    expect(mayReadNodes(granted({ role: 'admin', clusters: ['prod'], namespaces: ['shop'] }))).toBe(false);
    expect(mayReadNodes(granted({ role: 'viewer', namespaces: ['shop'] }, { role: 'viewer', clusters: ['prod'] }))).toBe(true);
    expect(mayReadNodes(serverInfo({ caller: { role: 'viewer', authenticated: true } }))).toBe(true);
  });
});
