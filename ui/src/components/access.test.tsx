import { describe, expect, test } from 'bun:test';
import type { ReactNode } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter, Route, Routes } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { ProblemError, type Schemas } from '@/lib/v2/client';
import { accessRule, auditEvent, cluster, granted, serverInfo } from '@/lib/v2/testFixtures';
import { AccessRulePage, NewAccessRule } from '@/pages/access/AccessRuleEdit';
import AccessRules from '@/pages/access/AccessRules';
import AuditLog from '@/pages/access/AuditLog';
import BlockersPage from '@/pages/nodes/Blockers';
import NodesPage from '@/pages/nodes/Nodes';
import { AccessProblem } from './access/AccessRuleForm';
import { AuditEvents } from './audit/AuditEvents';
import { ExportStatus } from './audit/AuditExport';
import { CoverageNote } from './CoverageNote';
import { NodeBlockersCard } from './detail/NodeBlockersCard';
import Layout from './Layout';
import { ServerProvider } from './ServerProvider';

const LONG = 'a'.repeat(63);
const ADMIN = granted({ role: 'admin' });
const OLD = serverInfo({ caller: { role: 'admin', authenticated: true } });
const notHere = new ProblemError('Not implemented', 501, 'not_implemented');

type Data = Array<[key: unknown[], value: unknown]>;

function html(node: ReactNode, { info = ADMIN, data = [], url = '/', path = '*' }: { info?: Schemas['ServerInfo']; data?: Data; url?: string; path?: string } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
  client.setQueryData(['v2', 'server-info'], info);
  client.setQueryData(['v2', 'clusters'], { items: [cluster('example-east'), cluster('example-west')] });
  for (const [key, value] of data) {
    if (value instanceof Error) client.getQueryCache().build(client, { queryKey: ['v2', ...key] }).setState({ status: 'error', error: value, fetchStatus: 'idle' });
    else client.setQueryData(['v2', ...key], value);
  }
  return renderToStaticMarkup(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={[url]}>
          <ServerProvider>
            <Routes>
              <Route path={path} element={node} />
            </Routes>
          </ServerProvider>
        </MemoryRouter>
      </QueryClientProvider>,
  );
}
const text = (...args: Parameters<typeof html>) =>
  html(...args)
    .replace(/<[^>]+>/g, ' ')
    .replace(/&#x27;/g, "'")
    .replace(/&quot;/g, '"')
    .replace(/\s+/g, ' ');

const key = (id: string, over: Partial<Schemas['ApiKey']> = {}): Schemas['ApiKey'] => ({ id, name: 'ci', role: 'viewer', state: 'active', createdAt: '2026-01-01T00:00:00Z', expiresAt: '2027-01-01T00:00:00Z', ...over });

describe('who sees the pages', () => {
  const nav = (info: Schemas['ServerInfo']) => {
    const h = html(<Layout>page</Layout>, { info });
    return [h.includes('href="/access"'), h.includes('href="/audit"')];
  };

  test('only those who may, on servers that have them', () => {
    expect(nav(ADMIN)).toEqual([true, false]);
    expect(nav(granted({ role: 'admin', clusters: ['a'] }))).toEqual([false, true]);
    expect(nav(granted({ role: 'operator' }))).toEqual([false, false]);
    expect(nav(serverInfo())).toEqual([false, false]);
    expect(nav(OLD)).toEqual([false, false]);
    expect(nav({ ...ADMIN, database: 'none' })).toEqual([false, false]);
  });

  test('others are told why on a direct visit', () => {
    for (const page of [<AccessRules />, <NewAccessRule />, <AuditLog />]) {
      expect(text(page, { info: OLD })).toContain("This server doesn't have");
      expect(text(page, { info: { ...ADMIN, database: 'none' } })).toContain('Connect the server to a database');
      expect(text(page, { info: granted({ role: 'operator' }) })).toContain('You may not see');
      expect(text(page, { info: serverInfo({ caller: { role: 'admin', grants: [{ role: 'admin' }], authenticated: false } }) })).toContain('no API keys yet');
    }
    expect(html(<AccessRules />, { info: granted({ role: 'operator' }) })).not.toContain('/new-access-rule');
  });

  test('a server that only knows the operations by name', () => {
    expect(text(<AccessRules />, { data: [[['access-rules'], notHere]] })).toContain('too old for this page');
  });

  test('node blockers are hidden from namespace-limited callers and explained on direct visit', () => {
    const wholeCluster = granted({ role: 'viewer', clusters: ['example-east'] });
    const nsOnly = granted({ role: 'admin', clusters: ['example-east'], namespaces: ['shop'] });

    expect(html(<Layout>page</Layout>, { info: wholeCluster })).toContain('href="/node-blockers"');
    expect(html(<Layout>page</Layout>, { info: nsOnly })).not.toContain('href="/node-blockers"');

    for (const page of [<BlockersPage />, <NodesPage />]) {
      expect(text(page, { info: nsOnly })).toContain('Nodes need access to a whole cluster');
    }
    expect(html(<NodeBlockersCard workload={{ cluster: 'example-east', namespace: 'shop', kind: 'Deployment', name: 'web' }} />, { info: nsOnly })).toBe('');
  });
});

describe('the list of access rules', () => {
  const list = (items: Schemas['AccessRule'][], keys: unknown = { items: [] }, info = ADMIN) => text(<AccessRules />, { info, data: [[['access-rules'], { items }], [['api-keys'], keys]] });

  test('none', () => expect(list([])).toContain('No access rules yet'));

  test('says who, what, where, and whether it has an effect', () => {
    const t = list(
      [
        accessRule(LONG, { clusters: ['example-*'], namespaces: ['shop'] }),
        accessRule('gone', { subject: { type: 'apiKey', id: 'key_gone' } }),
        accessRule('revoked', { subject: { type: 'apiKey', id: 'key_2', name: 'old' } }),
        accessRule('fixed', { source: 'settings' }),
      ],
      { items: [key('key_2', { state: 'revoked' })] },
    );
    expect(t).toContain('namespace shop in cluster example-*');
    expect(t).toContain('API key key_gone');
    expect(t).toContain('Not there any more');
    expect(t).toContain('Revoked');
    expect(t).toContain('In the settings of the server');
  });

  test('works without the list of keys, and marks the rule of this UI', () => {
    const own = { ...ADMIN, caller: { ...ADMIN.caller, subject: { type: 'apiKey', id: 'key_1', name: 'ui' } } };
    expect(list([accessRule('mine')], notHere, own)).toContain('This UI');
    expect(list([accessRule('mine')], notHere)).not.toContain('This UI');
  });
});

describe('an access rule', () => {
  const form = (data: Data, info = ADMIN) => text(<NewAccessRule />, { info, data });

  test('the key is typed when the server can not list them', () => {
    expect(form([[['api-keys'], notHere]])).toContain('Id of the API key');
    const t = form([[['api-keys'], { items: [key('key_1')] }]]);
    expect(t).not.toContain('Id of the API key');
    expect(t).toContain('A key also keeps the role');
  });

  test('is not found, or not ready before it was read again', () => {
    const page = (value: unknown) => text(<AccessRulePage />, { url: '/access/r', path: '/access/:rule', data: [[['access-rule', 'r'], value]] });
    expect(page(new ProblemError('gone', 404, 'not_found'))).toContain('There is no access rule r');
    expect(page(accessRule('r'))).toContain('Loading the access rule');
  });

  test('says what helps when nobody would be admin any more', () => {
    const t = text(<AccessProblem error={new ProblemError('x', 409, 'last_admin')} doing="delete" />);
    expect(t).toContain('Nothing was deleted');
    expect(t).toContain('First give it to somebody else');
    expect(text(<AccessProblem error={new ProblemError('Too many rules', 409, 'too_many_access_rules')} doing="save" />)).toContain('Could not save the access rule: Too many rules');
  });
});

describe('the audit log', () => {
  const events = (...items: Partial<Schemas['AuditEvent']>[]) => text(<AuditEvents open showCluster set={() => {}} events={items.map((e, i) => auditEvent({ id: String(i), ...e }))} />);

  test('shows everything about an event', () => {
    const t = events({
      result: 'failed',
      reason: 'It was changed meanwhile',
      address: '192.0.2.1',
      requestId: 'req_1',
      actor: { kind: 'apiKey', id: 'key_1', name: LONG, origin: 'mcp', client: 'example 1.0' },
      changes: [{ field: 'priority', from: 1, to: 2 }, { field: 'mode', to: 'write' }],
      details: { note: { a: 1 } },
    });
    for (const part of ['Changed a policy', 'careful', 'Failed', 'It was changed meanwhile', '192.0.2.1', 'req_1', `API key ${LONG}`, 'example 1.0', '{"a":1}']) expect(t).toContain(part);
    expect(t).toMatch(/priority : 1 → 2/);
    expect(t).toMatch(/mode : not set → write/);
  });

  test('explains what only started, and how often something was refused', () => {
    const t = events({ result: 'started', operationId: 'op_1' }, { action: 'access.refused', object: { type: 'operation', name: 'putPolicy' }, details: { attempts: 2 } });
    expect(t).toContain('nobody knows how it ended');
    expect(t).toContain('Show the result');
    expect(t).toContain('and 2 more times within a minute');
    expect(t).not.toContain('attempts');
  });

  const page = (items: Schemas['AuditEvent'][], { url = '/audit', info = ADMIN, next }: { url?: string; info?: Schemas['ServerInfo']; next?: string } = {}) => {
    const filters = url.includes('actor=ci') ? { actor: 'ci' } : {};
    return text(<AuditLog />, { url, info, data: [[['audit-events', filters], { pages: [{ items, nextPageToken: next }], pageParams: [undefined] }]] });
  };

  test('says how much is shown', () => {
    expect(page([])).toContain('No events yet');
    expect(page([], { url: '/audit?actor=ci' })).toContain('have to match exactly');
    expect(page([auditEvent()], { next: 'more' })).toContain('Load older events');
    expect(page([auditEvent()])).toContain('1 event, and no more');
  });

  test('says what an admin of some clusters misses', () => {
    expect(page([auditEvent()], { info: granted({ role: 'admin', clusters: ['example-east'] }) })).toContain('Only events in example-east');
    expect(page([auditEvent()])).not.toContain('Only events in');
  });

  test('asks for nothing with times the wrong way round', () => {
    expect(page([], { url: '/audit?from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z' })).toContain('has to be before');
  });

  test('a download that is not complete says so', () => {
    const status = (state: Parameters<typeof ExportStatus>[0]['state']) => text(<ExportStatus state={state} start={async () => {}} reset={() => {}} />);
    const base = { format: 'csv' as const, filters: {} };
    expect(status({ step: 'incomplete', download: { blob: new Blob(), events: 5, complete: false }, ...base })).toMatch(/broke off after 5 events.*Save the incomplete file/);
    expect(status({ step: 'failed', error: new ProblemError('x', 429, 'too_many_exports'), ...base })).toContain('only two downloads at once');
    expect(status({ step: 'done', events: 1 })).toContain('Nothing is missing');
  });
});

test('totals of a limited caller say what they are about', () => {
  expect(text(<CoverageNote coverage={{ clusters: 2, namespaces: 3 }} />)).toContain('3 namespaces in 2 clusters');
  expect(text(<CoverageNote coverage={{ clusters: 0, namespaces: 0 }} />)).toContain('no workloads here that you may see');
  expect(text(<CoverageNote />).trim()).toBe('');
});
