import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { EndpointUnavailableError, normalizeVerifiedSavings } from '@/lib/api';
import { replaceParams, withParams } from '@/lib/params';
import { VERIFIED_SAVINGS_RESPONSE } from '@/lib/serverContract.fixtures';
import { ServerContext, serverState } from '@/lib/server';
import { ProblemError, type Schemas } from '@/lib/v2/client';
import { scanOf, serverInfo, workload } from '@/lib/v2/testFixtures';
import { possibleSaving } from './amounts';
import Costs from './Costs';
import { Relation } from './Relation';
import Savings from './Savings';

const amounts = (netPerMonth?: number, netCores = 1.5, netGiB = 3): Schemas['Savings'] =>
  ({
    totals: { cpu: { netCores }, memory: { netGiB }, ...(netPerMonth !== undefined && { cost: { netPerMonth } }) },
    byCluster: [],
    byNamespace: [],
    tailorings: { total: 2, included: 2 },
    pricing: netPerMonth === undefined ? undefined : { currency: 'EUR' },
  }) as unknown as Schemas['Savings'];

const COSTS = { hourly: { total: 24.6 }, perMonth: 17958, capacity: {}, allocatable: {}, allocated: {}, nodes: [], namespaces: [], topCPU: [], topMemory: [] } as unknown as Schemas['CurrentCosts'];
const LIMITED = serverInfo({ caller: { role: 'viewer', authenticated: true, clusters: ['example-east'] } });

function render(node: React.ReactNode, { url = '/savings', info = serverInfo(), data = {}, errors = {} }: { url?: string; info?: Schemas['ServerInfo']; data?: Record<string, unknown>; errors?: Record<string, unknown> } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
  for (const [key, value] of Object.entries(data)) client.setQueryData(JSON.parse(key), value);
  for (const [key, error] of Object.entries(errors)) client.getQueryCache().build(client, { queryKey: JSON.parse(key) }).setState({ status: 'error', error: error as Error, fetchStatus: 'idle' });
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <ServerContext value={serverState(info)}>
        <MemoryRouter initialEntries={[url]}>{node}</MemoryRouter>
      </ServerContext>
    </QueryClientProvider>,
  );
}
const text = (html: string) => html.replace(/<[^>]+>/g, ' ').replace(/&#x27;/g, "'").replace(/\s+/g, ' ').trim();

const KEYS = {
  possible: '["v2","savings",[]]',
  verified: '["v2","verified-savings",[]]',
  costs: '["v2","costs-current"]',
  scan: '["v2","workloads",{}]',
  nodes: '["v2","consolidation",[]]',
};

describe('the amounts', () => {
  test('are money where there are prices, or else cores and GiB', () => {
    expect(possibleSaving(amounts(1200))).toEqual({ value: '€1,200', unit: 'a month', less: true, none: false });
    expect(possibleSaving(amounts(-30))).toEqual({ value: '€30', unit: 'a month', less: false, none: false });
    expect(possibleSaving(amounts())).toEqual({ value: '1.5 cores', unit: 'and 3.0 GiB', less: true, none: false });
  });

  test('say when CPU and memory go different ways, or nothing changes', () => {
    expect(possibleSaving(amounts(undefined, 1.5, -3))).toMatchObject({ value: '1.5 cores', less: true, but: 'with 3.0 GiB more memory' });
    expect(possibleSaving(amounts(undefined, -1.5, 3))).toMatchObject({ value: '1.5 cores', less: false, but: 'with 3.0 GiB less memory' });
    expect(possibleSaving(amounts(undefined, 0, -3))).toMatchObject({ value: '0 cores', unit: 'and 3.0 GiB', less: false });
    expect(possibleSaving(amounts(undefined, 0, 0)).none).toBe(true);
  });
});

describe('how the numbers belong together', () => {
  const verified = normalizeVerifiedSavings(VERIFIED_SAVINGS_RESPONSE.data);
  const all = { [KEYS.possible]: amounts(1200), [KEYS.verified]: verified, [KEYS.costs]: COSTS };

  test('has each number of the server and no sum of them', () => {
    const t = text(render(<Relation />, { data: all }));
    expect(t).toContain('€1,200');
    expect(t).toContain('since 1 merged change that was checked for 3 days');
    expect(t).toContain('18K a month');
    expect(t).toContain('don’t subtract the savings from them');
  });

  test('says so when nothing would change, and when there are no prices', () => {
    const t = text(render(<Relation />, { data: { ...all, [KEYS.possible]: amounts(undefined, 0, 0) } }));
    expect(t).toContain('There is no open recommendation that changes a request.');
    expect(t).toContain('this server has no prices for them');
  });

  test('the costs have no currency, because OpenCost names none', () => {
    const costs = text(render(<Relation />, { data: all })).split('Costs now')[1];
    expect(costs).not.toMatch(/[$€]/);
    expect(costs).toContain('in the currency it is set to');
  });

  test('a key for some clusters gets no costs, which are of all', () => {
    const t = text(render(<Relation />, { data: all, info: LIMITED }));
    expect(t).not.toContain('Costs now');
    expect(t).not.toContain('OpenCost');
    const inNamespace = serverInfo({ caller: { role: 'viewer', authenticated: true, grants: [{ role: 'viewer', namespaces: ['shop'] }] } });
    expect(text(render(<Relation />, { data: all, info: inNamespace }))).not.toContain('Costs now');
  });

  test('says what is missing, never zero', () => {
    const data = { [KEYS.possible]: amounts(1200) };
    const old = text(render(<Relation />, { data, errors: { [KEYS.verified]: new EndpointUnavailableError(), [KEYS.costs]: new ProblemError('no OpenCost', 404, 'opencost_not_found') } }));
    expect(old).toContain('This server doesn’t check merged changes');
    expect(old).toContain('OpenCost isn’t connected');
    expect(text(render(<Relation />, { data, errors: { [KEYS.verified]: new Error('x'), [KEYS.costs]: new Error('x') } }))).toMatch(/It can’t be read right now.*OpenCost doesn’t answer/);
    expect(text(render(<Relation />, { data: { ...all, [KEYS.possible]: amounts(-30) } }))).toContain('Still needed');
  });

  test('leads to what the nodes could save, only when there is such an amount', () => {
    const nodes = (removable: number) => ({
      items: [{ cluster: 'example-east', state: 'ready', report: { autoscalers: [{ name: 'karpenter' }], pricing: {}, totals: { nodes: 3, blocked: removable, removable: { nodes: removable, withoutPrice: 0, perMonth: 90 }, outcomes: {} } } }],
    });
    const shown = (data: object) => text(render(<Relation />, { data: { ...all, ...data } })).includes('It can be about the same money');
    expect(shown({ [KEYS.nodes]: nodes(2) })).toBe(true);
    expect(shown({ [KEYS.nodes]: nodes(0) })).toBe(false);
    expect(shown({})).toBe(false);
  });

  test('nothing is verified yet', () => {
    expect(text(render(<Relation />, { data: { ...all, [KEYS.verified]: normalizeVerifiedSavings({ totals: {}, changes: [] }) } }))).toContain('No merged change is verified yet');
  });
});

describe('the page', () => {
  const data = { [KEYS.possible]: amounts(1200), [KEYS.scan]: scanOf([workload(), workload({ name: 'example-worker', savings: { included: false, excludedReason: 'noReplicas' } })]) };

  test('has the filters, the map and the workloads', () => {
    const t = text(render(<Savings />, { data }));
    for (const part of ['€1,200 a month could still be saved', 'Savings map', 'example-api', '1–2 of 2 rows', 'Over time']) expect(t).toContain(part);
    expect(t).not.toMatch(/\b(NaN|undefined|null)\b/);
  });

  test('one click shows the largest savings first and keeps the filters', () => {
    const html = render(<Savings />, { data, url: '/savings?namespaces=apps&window=720h&offset=50' }).replaceAll('&amp;', '&');
    const link = html.match(/href="([^"]*sort=cost[^"]*)"/)![1];
    expect(link).toEndWith('#workloads');
    for (const part of ['namespaces=apps', 'window=720h', 'order=desc']) expect(link).toContain(part);
    expect(link).not.toContain('offset');
  });

  test('no matches, a page past the end, and a failure', () => {
    expect(text(render(<Savings />, { data, url: '/savings?search=example-nothing' }))).toMatch(/No workload matches.*Clear filters/);
    expect(text(render(<Savings />, { data, url: '/savings?offset=500' }))).toContain('This page is past the last row');
    const failed = text(render(<Savings />, { data: { [KEYS.possible]: amounts(1200) }, errors: { [KEYS.scan]: new Error('HTTP 500') } }));
    expect(failed).toContain('HTTP 500');
    expect(failed).toContain('Retry');
  });

  test('an old link with a view of before opens the page, and the one of the costs leads there', () => {
    for (const view of ['gains', 'savings', 'unknown']) expect(render(<Savings />, { data, url: `/savings?view=${view}` })).toContain('Savings map');
    for (const url of ['/savings?view=resources', '/savings?view=Resources&cluster=a', '/savings#resources']) expect(render(<Savings />, { data, url })).toBe('');
  });

  test('an installation without workloads has the first step instead of empty tables', () => {
    const empty = { ...amounts(0), tailorings: { total: 0, included: 0 } };
    const t = text(render(<Savings />, { data: { [KEYS.possible]: empty, [KEYS.scan]: scanOf([]) } }));
    expect(t).toContain('Sartor follows no workload yet');
    expect(t).not.toContain('Savings map');
  });
});

describe('the costs', () => {
  test('are plain numbers with a note about the currency', () => {
    const t = text(render(<Costs />, { url: '/savings/costs', data: { [KEYS.costs]: COSTS } }));
    expect(t).toContain('It doesn’t say in which currency');
    expect(t).not.toMatch(/[$€]/);
    expect(t).not.toMatch(/\b(NaN|undefined|null)\b/);
  });

  test('a key for some clusters is told why there are none', () => {
    const t = text(render(<Costs />, { url: '/savings/costs', info: LIMITED, errors: { [KEYS.costs]: new ProblemError('forbidden', 403, 'forbidden'), '["v2","costs","7d","namespace",[]]': new ProblemError('forbidden', 403, 'forbidden') } }));
    expect(t).toMatch(/all clusters/);
  });
});

describe('the address', () => {
  const now = new URLSearchParams('cluster=a&cluster=b&window=720h&namespace=x');

  test('a change keeps what another part of the page has', () => {
    expect(withParams(now, { namespace: '', search: 'api' }).toString()).toBe('cluster=a&cluster=b&window=720h&search=api');
    expect(replaceParams(now, ['namespace', 'sort'], new URLSearchParams('namespace=y&namespace=z')).toString()).toBe('cluster=a&cluster=b&window=720h&namespace=y&namespace=z');
    expect(now.toString()).toBe('cluster=a&cluster=b&window=720h&namespace=x');
  });
});
