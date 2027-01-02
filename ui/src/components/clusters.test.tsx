import { describe, expect, test } from 'bun:test';
import type { ReactNode } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter, Route, Routes } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { EndpointUnavailableError } from '@/lib/api';
import { ProblemError, type Schemas } from '@/lib/v2/client';
import { agent, cluster, scanOf, serverInfo, workload } from '@/lib/v2/testFixtures';
import ClusterDetail from '@/pages/clusters/ClusterDetail';
import Clusters from '@/pages/clusters/Clusters';
import Followed from '@/pages/workloads/Followed';
import TailoringRedirect from '@/pages/TailoringRedirect';
import { ClusterSwitch } from './ClusterSwitch';
import Layout from './Layout';
import { ServerGate, ServerProblem } from './ServerGate';
import { ServerProvider } from './ServerProvider';

const NOW = Date.parse('2026-01-05T12:00:00Z');
const LONG = `production-${'x'.repeat(200)}`;

interface Server {
  info?: Schemas['ServerInfo'];
  clusters?: Schemas['Cluster'][];
  agentsUnavailable?: boolean;
  workloads?: Schemas['Workload'][];
  setup?: (client: QueryClient) => void;
  url?: string;
}

function html(node: ReactNode, { info = serverInfo(), clusters = [], agentsUnavailable, workloads = [], setup, url = '/' }: Server = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
  client.setQueryData(['v2', 'server-info'], info);
  client.setQueryData(['v2', 'clusters'], { items: clusters, agentsUnavailable }, { updatedAt: NOW });
  client.setQueryData(['v2', 'workloads', {}], scanOf(workloads), { updatedAt: NOW });
  setup?.(client);
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[url]}>
        <ServerProvider>{node}</ServerProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}
const strip = (s: string) => s.replace(/<[^>]+>/g, ' ').replace(/&#x27;/g, "'").replace(/\s+/g, ' ');
const text = (...args: Parameters<typeof html>) => strip(html(...args));
const fail = (key: unknown[], error: Error) => (client: QueryClient) => {
  client.removeQueries({ queryKey: key });
  client.getQueryCache().build(client, { queryKey: key }).setState({ status: 'error', error, fetchStatus: 'idle' });
};
const two = [cluster('example-east'), cluster('example-west')];

describe('ClusterSwitch', () => {
  test('is there from two clusters on', () => {
    expect(html(<ClusterSwitch />)).toBe('');
    expect(text(<ClusterSwitch />, { clusters: [two[0]] })).toContain('Sartor');
    expect(text(<ClusterSwitch />, { clusters: two })).toContain('All clusters (2)');
  });

  test('shows the picked cluster, also one that is not there, so that it can be changed', () => {
    expect(text(<ClusterSwitch />, { clusters: two, url: '/?cluster=example-west' })).toContain('example-west');
    expect(text(<ClusterSwitch />, { clusters: [two[0]], url: '/?cluster=gone' })).toContain('gone');
    expect(html(<ClusterSwitch />, { clusters: [cluster(LONG), two[0]], url: `/?cluster=${LONG}` })).toContain(`title="${LONG}"`);
  });
});

describe('Clusters page', () => {
  const page = (server: Server) => text(<Clusters />, server);

  const detail = (c: Schemas['Cluster'], server: Server = {}) =>
    html(<Routes><Route path="/clusters/:cluster" element={<ClusterDetail />} /></Routes>, { clusters: [c, cluster('example-other')], url: `/clusters/${encodeURIComponent(c.name)}`, ...server });
  const detailText = (...args: Parameters<typeof detail>) => strip(detail(...args));

  test('where the metrics come from, and what is wrong with them', () => {
    const metrics = (over: object = {}) => ({ source: 'agent' as const, configured: 'auto' as const, label: 'example-east', ...over });
    const west = cluster('example-west', { agent: agent('connected', { metrics: metrics({ source: 'central', label: 'west-1', error: 'timeout' }) }) });
    expect(page({ clusters: [cluster('example-east', { agent: agent('connected', { metrics: metrics() }) }), west] })).toMatch(/The metrics of example-west can't be read timeout/);
    expect(detailText(west)).toMatch(/The central metrics.*west-1.*timeout Failed/);
    expect(page({ clusters: two })).not.toContain("can't be read");
  });

  test('no clusters', () => {
    expect(page({})).toContain('No clusters yet');
  });

  test('a failure offers a retry', () => {
    expect(page({ setup: fail(['v2', 'clusters'], new Error('HTTP 500')) })).toMatch(/Could not load the clusters: HTTP 500.*Retry/);
  });

  test('without agents there are no agent columns', () => {
    const t = page({ clusters: two, workloads: [workload()] });
    expect(t).toContain('1.0 cores');
    expect(t).not.toContain('Last contact');
  });

  test('state, version, update and last contact of the agents', () => {
    const clusters = [
      cluster('fine', { agent: agent('connected', { version: '1.4.0', updateAvailable: false }) }),
      cluster('older', { agent: agent('connected', { version: '1.3.0', updateAvailable: true, minimumVersion: '1.2' }) }),
      cluster('away', { agent: agent('unreachable', { version: '1.4.0', lastSeenAt: '2026-01-05T09:00:00Z' }) }),
      cluster('refused', { agent: agent('tooOld', { version: '1.0.0', updateAvailable: true }) }),
    ];
    const t = page({ clusters });
    for (const shown of ['1.4.0', 'Unreachable', 'No contact for 3 hours', 'about 3 hours ago', 'Agent too old', '2 of 4 clusters need attention']) expect(t).toContain(shown);
    expect(t.match(/update available/g)).toHaveLength(1);
    // The worst comes first, and it alone is above the table.
    expect(t).toContain('The agent of refused is too old It runs 1.0.0. The server refuses this agent until it is updated.');
    expect(t).not.toContain('No contact with away');
  });

  test('one that waits for its agent is not a problem', () => {
    const waiting = cluster('new', { agent: agent('waiting', { tokenExpiresAt: '2026-01-05T13:00:00Z' }) });
    expect(page({ clusters: [waiting] })).toContain('Sartor waits for the agent of new.');
    expect(page({ clusters: [waiting] })).not.toContain('attention');
    expect(detailText(waiting)).toMatch(/not used yet and expires in 1 hour.*server clusters token new.*kubectl logs/);
  });

  test('certificates that are useless, with the way to a new token', () => {
    const revoked = cluster('a b', { agent: agent('certificateRevoked') });
    expect(page({ clusters: [revoked, cluster('late', { agent: agent('certificateExpired') })] })).toMatch(/Certificate revoked.*Certificate expired/);
    expect(detailText(revoked)).toContain("server clusters token 'a b'");
    const admin = serverInfo({ caller: { role: 'admin', authenticated: true } });
    expect(detail(revoked, { info: admin })).toContain('href="/clusters/a%20b/bootstrap-token"');
  });

  test('problems and what an agent cannot read', () => {
    const problems = [{ code: 'tokenReused', message: '<img src=x>', count: 3, firstAt: '2026-01-05T09:00:00Z', lastAt: '2026-01-05T11:00:00Z' }];
    const broken = cluster(LONG, { agent: agent('connected', { problems, missingCollectors: [{ kind: 'Pod', state: 'partial', omitted: 2 }] }) });
    for (const raw of [html(<Clusters />, { clusters: [broken] }), detail(broken)]) {
      expect(raw).not.toContain('<img');
      expect(raw).toContain('&lt;img');
    }
    expect(detailText(broken)).toContain('about 1 hour ago, 3 times');
    expect(detailText(broken)).toContain('Pod: 2 objects too large');
  });

  test('a cluster that is not there', () => {
    expect(detailText(cluster('gone'), { clusters: two })).toContain('There is no cluster gone');
    expect(detailText(cluster('gone'), { clusters: two, agentsUnavailable: true })).toContain("gone can't be shown now");
  });

  test('clusters can be added only on a server that accepts agents and has its database', () => {
    const missing = [{ feature: 'agents', reason: 'off' }];
    expect(page({ clusters: two })).toContain('server clusters create NAME');
    expect(page({ clusters: two, info: serverInfo({ missing }) })).not.toContain('server clusters create');
    expect(page({ clusters: two, agentsUnavailable: true })).not.toContain('server clusters create');
  });
});

describe('notes about the clusters', () => {
  const list = (server: Server) => text(<Followed />, server);
  const away = Array.from({ length: 5 }, (_, i) => cluster(`away-${i}`, { agent: agent('unreachable', { lastSeenAt: '2026-01-05T09:00:00Z' }) }));

  test('old data is marked with its age, and the list stays short', () => {
    const t = list({ clusters: [...two, ...away], workloads: [workload()] });
    expect(t).toMatch(/away-0 \(unreachable, last contact 3 hours ago\)/);
    expect(t).toContain('and 2 more');
    expect(t).not.toContain('away-3');
  });

  test('only for the picked clusters', () => {
    expect(list({ clusters: [...two, ...away], url: '/?cluster=example-east' })).not.toContain('last contact');
  });

  test('a cluster that is not there, or only not now', () => {
    expect(list({ clusters: two, url: '/?cluster=gone' })).toContain('There is no cluster gone');
    const t = list({ clusters: two, agentsUnavailable: true, url: '/?cluster=gone' });
    expect(t).toContain("gone can't be shown while the server can't use its database");
    expect(t).not.toContain('There is no cluster');
  });

  test('the list shows the picked cluster, and names clusters only when there are several', () => {
    const workloads = [workload(), workload({ cluster: 'example-west', name: 'example-web' })];
    expect(list({ clusters: two, workloads, url: '/?cluster=example-west' })).not.toContain('example-api');
    expect(list({ clusters: two, workloads })).toContain('Cluster');
    expect(list({ clusters: [two[0]], workloads: [workload()] })).not.toContain('Cluster');
    expect(list({ clusters: two, workloads, url: '/?cluster=empty' })).toContain('Sartor follows no workload in empty');
  });
});

describe('ServerGate', () => {
  const gate = (server: Server = {}) => text(<ServerGate>the page</ServerGate>, server);
  const failing = (error: Error) => gate({ setup: fail(['v2', 'server-info'], error) });

  test('shows the page when all is well', () => {
    expect(gate().trim()).toBe('the page');
    expect(gate({ info: serverInfo({ database: 'none' }) }).trim()).toBe('the page');
  });

  test('why there is no page', () => {
    expect(failing(new EndpointUnavailableError())).toContain('too old for this UI');
    expect(failing(new ProblemError('API key required', 401))).toContain('server keys create');
    expect(failing(new ProblemError('no', 403))).toContain("doesn't allow reading");
    expect(failing(new ProblemError("can't be reached", 0))).toContain("The Sartor server doesn't answer");
    const away = failing(new ProblemError('The database is not available', 503, 'database_unavailable'));
    expect(away).toContain('The Sartor server is not available right now The database is not available');
    expect(away).not.toContain('the page');
    expect(gate({ info: serverInfo({ caller: { role: 'viewer', authenticated: true, clusters: [] } }) })).toContain("isn't for any cluster");
  });

  test('what is wrong with the server, also what the UI does not know', () => {
    const t = gate({ info: serverInfo({ problems: [{ code: 'analysesLate', message: 'Analyses are 9 minutes late.' }, { code: 'fromTheFuture', message: 'The moon is wrong.' }, { code: 'silent', message: '' }] }) });
    expect(t).toMatch(/Analyses are 9 minutes late\..*The moon is wrong\..*The server reports the problem silent\..*the page/);
    expect(gate({ info: serverInfo({ problems: [] }) }).trim()).toBe('the page');
  });

  test('a missing admin group is said first, once', () => {
    const problems = [{ code: 'analysesLate', message: 'Analyses are late.' }, { code: 'adminGroupMissing', message: 'Nobody active is in it' }];
    const t = gate({ info: serverInfo({ problems, database: 'unavailable' }) });
    expect(t).toMatch(/^\s*Nobody is admin through the admin group\. Nobody active is in it\..*can't use its database.*Analyses are late\..*the page/);
    expect(t.match(/Nobody active/g)).toHaveLength(1);
  });

  test('a database that is away is said above the page, with what is missing', () => {
    const info = serverInfo({ database: 'unavailable' });
    expect(gate({ info })).toMatch(/can't use its database\..*the page/);
    expect(gate({ info })).not.toContain('state of the agents');
    expect(gate({ info, clusters: two, agentsUnavailable: true })).toMatch(/in all clusters.*state of the agents and clusters without a Tailoring/);
  });

  test('a refresh that fails keeps the page', () => {
    const t = gate({ setup: (c) => c.getQueryCache().find({ queryKey: ['v2', 'server-info'] })?.setState({ status: 'error', error: new Error('timeout') }) });
    expect(t).toMatch(/can be out of date: timeout.*the page/);
  });

  test('try now only when it can be done', () => {
    const problem = (onRetry?: () => void) => html(<ServerProblem error={new Error('x')} onRetry={onRetry} />);
    expect(problem(() => {})).toContain('Try now');
    expect(problem()).not.toContain('Try now');
  });
});

describe('keys limited to some clusters', () => {
  const info = serverInfo({ caller: { role: 'viewer', authenticated: true, clusters: ['example-west'] } });

  test('keys limited to some clusters keep every page in the navigation', () => {
    const nav = (server: Server) => html(<Layout>x</Layout>, server);
    for (const path of ['/workloads', '/changes', '/savings', '/policies', '/settings']) {
      expect(nav({ info })).toContain(`href="${path}"`);
    }
    expect(nav({ info })).not.toContain('href="/clusters"');
    expect(nav({ clusters: two })).toContain('href="/clusters"');
  });
});

describe('TailoringRedirect', () => {
  const at = (found: Schemas['Workload'][] | undefined, error?: Error) =>
    text(
      <Routes>
        <Route path="/tailorings/:namespace/:name" element={<TailoringRedirect />} />
      </Routes>,
      {
        url: '/tailorings/apps/example-api',
        setup: (c) => {
          const key = ['v2', 'tailoring-workload', undefined, 'apps', 'example-api'];
          if (found) c.setQueryData(key, found);
          if (error) fail(key, error)(c);
        },
      },
    );

  test('lets pick when several clusters have the Tailoring', () => {
    const t = at([workload(), workload({ cluster: 'example-west' })]);
    expect(t).toMatch(/Several clusters have this Tailoring.*example-east.*example-west/);
  });

  test('none, a failure and loading', () => {
    expect(at([])).toContain('Sartor knows no Tailoring apps/example-api');
    expect(at(undefined, new Error('HTTP 500'))).toContain('HTTP 500');
    expect(at(undefined)).toContain('Loading the Tailoring');
  });
});
