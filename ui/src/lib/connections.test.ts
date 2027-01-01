import { describe, expect, test } from 'bun:test';
import { checkedText, gitConnection, metricsConnection } from './connections';
import type { Settings } from './v2/settings';
import { cluster, serverInfo } from './v2/testFixtures';

const NOW = Date.parse('2026-12-31T12:00:00Z');
const AT = '2026-12-31T11:58:00Z';

const settings = (metrics: Partial<Settings['metricsSource']> = {}, git: Partial<Settings['gitProvider']> = {}): Settings => ({
  name: 'default',
  metricsSource: { type: 'prometheus', url: 'http://prometheus:9090', ...metrics },
  gitProvider: { type: 'github', ...git },
  argoCD: { enabled: false },
  flux: { enabled: false },
  openCost: { enabled: false },
});
const metrics = (over: Partial<Settings['metricsSource']>, seen = {}) => metricsConnection(settings(over), seen);
const south = { cluster: 'south', source: 'central', connected: false, message: 'no such cluster' };
const local = { cluster: 'local', source: 'agent', connected: true, checkedAt: AT };

describe('the metrics', () => {
  test('before the first check of the server nobody knows, whatever a scan found', () => {
    const scans = [{ cluster: 'local', state: 'failed' as const, failedAt: AT, message: 'metrics source of the Atelier: timeout' }];
    expect(metrics({ checkedBy: 'server' }, { clusters: [cluster('local', { own: true })], scans })).toMatchObject({ state: 'unchecked', text: expect.stringContaining('about a minute') });
    expect(metrics({ checkedBy: 'agents' }).state).toBe('unchecked');
  });

  test('the server checked them', () => {
    expect(metrics({ checkedBy: 'server', checkedAt: AT, connected: true })).toMatchObject({ state: 'works', warning: undefined, checked: { by: 'server', at: AT } });
    expect(metrics({ checkedBy: 'server', checkedAt: AT, connected: false, message: 'EOF' })).toMatchObject({ state: 'failed', text: 'EOF' });
  });

  test('a cluster whose metrics fail is named, and does not stop the others', () => {
    expect(metrics({ checkedBy: 'server', connected: true, clusters: [local, south] })).toMatchObject({ state: 'works', warning: "The metrics of south can't be read: no such cluster" });
    expect(metrics({ checkedBy: 'agents', connected: false, message: 'x', clusters: [local, south] })).toMatchObject({ state: 'works', warning: expect.stringContaining('south') });
    expect(metrics({ checkedBy: 'agents', connected: false, message: 'x', clusters: [south] })).toMatchObject({ state: 'failed', text: 'x' });
    const many = Array.from({ length: 1200 }, (_, i) => ({ ...south, cluster: `c${i}` }));
    expect(metrics({ checkedBy: 'server', connected: true, clusters: many }).warning).toBe("The metrics of 1,200 clusters can't be read: c0, c1, c2 and 1,197 more.");
  });

  test('an older server: "not connected" without a reason says nothing, and only a controller checks', () => {
    expect(metrics({ connected: false })).toMatchObject({ state: 'unchecked' });
    expect(metrics({ connected: true }).checked).toEqual({ by: 'controller', at: undefined });
  });
});

test('Git that nobody checked is not disconnected', () => {
  expect(gitConnection(settings(), serverInfo()).state).toBe('unchecked');
  expect(gitConnection(settings({}, {}), serverInfo())).toMatchObject({ state: 'unchecked', text: 'The server checks it soon after it starts.' });
});

describe('Git, checked by the server', () => {
  const git = (over: Partial<Settings['gitProvider']>) => gitConnection(settings({}, { checkedAt: AT, message: 'What happened', ...over }), serverInfo());
  const server = { by: 'server', at: AT };

  test('works, or fails with the sentence of the server', () => {
    expect(git({ connected: true, message: undefined })).toEqual({ label: 'GitHub', state: 'works', text: 'GitHub accepts the token.', warning: undefined, checked: server });
    for (const reason of ['TokenExpired', 'TokenRefused', 'TokenNotAllowed', 'Unreachable', 'ConnectionFailed', 'SecretNamespaceNotAllowed', 'SomethingNew'])
      expect(git({ connected: false, reason })).toMatchObject({ state: 'failed', text: 'What happened.', checked: server });
    expect(git({ connected: false, reason: 'TokenNotAllowed', message: undefined }).text).toBe('The token lacks a right that pull requests need.');
  });

  test('works, with something to do', () => {
    for (const reason of ['RepositoryNotAllowed', 'TokenExpiresSoon', 'SomethingNew']) expect(git({ connected: true, reason })).toMatchObject({ state: 'works', warning: 'What happened.' });
    expect(git({ reason: 'SomethingNew', checkedAt: undefined })).toMatchObject({ state: 'unchecked', warning: 'SomethingNew: What happened.' });
  });

  test('a rate limit is not a problem', () => {
    expect(git({ connected: true, reason: 'RateLimited' })).toMatchObject({ state: 'works', text: 'What happened.', warning: undefined });
    expect(git({ reason: 'RateLimited', checkedAt: undefined })).toMatchObject({ state: 'unchecked', warning: undefined, text: expect.stringContaining('What happened') });
  });

  test('a server that opens no pull requests has it turned off', () => {
    expect(git({ reason: 'WriteBackDisabled', checkedAt: undefined })).toMatchObject({ state: 'off' });
  });
});

test('who checked, and when', () => {
  expect(checkedText({ by: 'server', at: AT }, NOW)).toBe('Checked by the server 2 minutes ago.');
  expect(checkedText({ by: 'agents', at: AT }, NOW)).toBe('Checked by the agents. The oldest check is from 2 minutes ago.');
  expect(checkedText({ by: 'controller' }, NOW)).toBe('Checked by the controller.');
  expect(checkedText({ by: 'somebody new', at: 'no time' }, NOW)).toBe('Checked by somebody new.');
});
