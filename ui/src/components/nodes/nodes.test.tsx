import { describe, expect, test } from 'bun:test';
import type { ReactNode } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { clusterNotes, hiddenMatch, savingText, togetherText, totalsByCurrency, whyNoBlockers, type BlockedNode, type Blocker, type ClusterNodes } from '@/lib/consolidation';
import { ProblemError, type Schemas } from '@/lib/v2/client';
import { cluster, scanOf, serverInfo } from '@/lib/v2/testFixtures';
import Clusters from '@/pages/clusters/Clusters';
import BlockersPage from '@/pages/nodes/Blockers';
import NodesPage from '@/pages/nodes/Nodes';
import { NodeBlockersCard } from '../detail/NodeBlockersCard';
import Layout from '../Layout';
import { ServerProvider } from '../ServerProvider';
import { NodeTotals } from './NodeTotals';

const NOW = Date.parse('2026-01-05T12:00:00Z');
const NONE = { nodes: 0, withoutPrice: 0, perMonth: 0 };
const EAST = 'example-east';
const WEST = 'example-west';

type Report = Schemas['ConsolidationReport'];
const report = (over: Partial<Report> = {}): Report => ({
  collectedAt: '2026-01-05T11:55:00Z',
  partial: false,
  autoscalers: [{ name: 'karpenter', version: '1.12.0', managed: false, nodes: 4 }],
  pricing: { source: 'list', currency: 'USD', asOf: '2025-12-24' },
  totals: { nodes: 4, blocked: 2, removable: { nodes: 2, withoutPrice: 0, perMonth: 588 }, outcomes: { removable: 2 } },
  ...over,
});
const ready = (name = EAST, over: Partial<Report> = {}): ClusterNodes => ({ cluster: name, state: 'ready', report: report(over) });
const EMPTY = { totals: { nodes: 4, blocked: 0, removable: NONE, outcomes: {} } };

const blocker = (over: Partial<Blocker> = {}): Blocker => ({
  cluster: EAST,
  id: 'b1',
  code: 'pdbNeverAllows',
  autoscaler: 'karpenter',
  effect: 'blocks',
  object: { group: 'policy', kind: 'PodDisruptionBudget', namespace: 'shop', name: 'cart' },
  workloads: [{ group: 'apps', kind: 'Deployment', namespace: 'shop', name: 'cart' }],
  workloadCount: 1,
  message: 'The only pod can never move.',
  fix: { text: 'Run 2 replicas.', warning: 'A second pod costs something.' },
  nodes: 2,
  pods: 1,
  alone: { nodes: 1, withoutPrice: 0, perMonth: 294 },
  together: { nodes: 1, withoutPrice: 0, perMonth: 294 },
  currency: 'USD',
  since: '2026-01-01T10:00:00Z',
  ...over,
});
const node = (over: Partial<BlockedNode> = {}): BlockedNode => ({
  cluster: EAST,
  name: 'node-1',
  spot: false,
  createdAt: '2026-01-01T10:00:00Z',
  pods: 3,
  cpuRequested: 0.341,
  memoryRequested: 0.5,
  outcome: 'removable',
  message: 'Its pods fit elsewhere.',
  blockers: [{ id: 'b1', code: 'pdbNeverAllows', effect: 'blocks', object: blocker().object }],
  price: { perMonth: 294, basis: 'machineType', currency: 'USD' },
  savingPerMonth: 294,
  ...over,
});

interface Server {
  info?: Schemas['ServerInfo'];
  state?: ClusterNodes[] | Error;
  data?: Array<[key: unknown[], value: unknown]>;
  selected?: string[];
  url?: string;
}

function html(children: ReactNode, { info = serverInfo(), state = [ready()], data = [], selected = [], url = '/' }: Server = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
  const put = (key: unknown[], value: unknown) => {
    if (value instanceof Error) client.getQueryCache().build(client, { queryKey: ['v2', ...key] }).setState({ status: 'error', error: value, fetchStatus: 'idle' });
    else client.setQueryData(['v2', ...key], value, { updatedAt: NOW });
  };
  put(['server-info'], info);
  put(['clusters'], { items: [cluster(EAST), cluster(WEST)] });
  put(['workloads', {}], scanOf([]));
  put(['consolidation', selected], state instanceof Error ? state : { items: state });
  for (const [key, value] of data) put(key, value);
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[url]}>
        <ServerProvider>{children}</ServerProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}
const strip = (s: string) => s.replace(/<[^>]+>/g, ' ').replace(/&#x27;/g, "'").replace(/\s+/g, ' ');
const text = (...args: Parameters<typeof html>) => strip(html(...args));
const paged = (...items: object[]) => ({ pages: [{ items, total: items.length }], pageParams: [undefined] });
const list = (items: Blocker[], filters: object = {}): [unknown[], unknown] => [['consolidation-blockers', { cluster: [], ...filters }], paged(...items)];
const nodes = (items: BlockedNode[], filters: object = {}): [unknown[], unknown] => [['consolidation-nodes', { cluster: [], ...filters }], paged(...items)];

describe('an empty list says nothing by itself', () => {
  const away = (name: string, state: ClusterNodes['state']): ClusterNodes => ({ cluster: name, state });

  test('it is good news only when every cluster was checked completely', () => {
    expect(whyNoBlockers([ready(EAST, EMPTY)]).title).toBe('Nothing holds the nodes');
    for (const other of [away(WEST, 'off'), ready(WEST, { partial: true }), ready(WEST, { missing: ['Pod'] }), ready(WEST, { autoscalers: [] }), { ...ready(WEST), state: 'disconnected' as const }]) {
      const why = whyNoBlockers([ready(EAST, EMPTY), other]);
      expect(why.kind).toBe('partial');
      expect(why.text).toContain(`only certain for ${EAST}`);
    }
    expect(whyNoBlockers([ready(EAST, { partial: true })]).text).toContain('isn’t certain');
  });

  test('without a report it says what is missing', () => {
    expect(whyNoBlockers([]).title).toBe('No clusters yet');
    expect(whyNoBlockers([away(EAST, 'pending'), away(WEST, 'off')]).title).toBe('The first check is running');
    expect(whyNoBlockers([away(EAST, 'off'), away(WEST, 'noAgent')]).title).toBe('The nodes aren’t checked');
    expect(whyNoBlockers([away(EAST, 'failed')]).title).toBe('There is no report yet');
    expect(whyNoBlockers([ready(EAST, { autoscalers: [] })]).title).toBe('Nothing removes nodes here');
  });

  test('on the page', () => {
    expect(text(<BlockersPage />, { state: [ready(EAST, EMPTY)], data: [list([])] })).toContain('Nothing holds the nodes');
    const off = text(<BlockersPage />, { state: [{ cluster: EAST, state: 'off', message: 'Set the switch in the chart.' }] });
    expect(off).toMatch(/Off Set the switch in the chart\..*The nodes aren’t checked/);
    expect(off).not.toContain('Effect');
    expect(text(<BlockersPage />, { data: [list([], { effect: ['none'] })], url: '/?effect=none' })).toContain('No blockers like this');
  });
});

describe('notes about the clusters', () => {
  test('nothing when all is well, the same thing once, old numbers first', () => {
    expect(clusterNotes([ready()], NOW)).toEqual([]);
    const notes = clusterNotes(
      [
        { cluster: 'a', state: 'off', message: 'Turn it on.' },
        { cluster: 'b', state: 'off', message: 'Turn it on.' },
        { ...ready('c', { collectedAt: '2026-01-02T12:00:00Z' }), state: 'disconnected' },
        { cluster: 'd', state: 'fromTheFuture' as ClusterNodes['state'] },
      ],
      NOW,
    );
    expect(notes.map((n) => [n.clusters.join(), n.label, n.reportAge])).toEqual([
      ['c', 'Agent disconnected', '3 days ago'],
      ['a,b', 'Off', undefined],
      ['d', 'fromTheFuture', undefined],
    ]);
  });

  test('what a report lacks', () => {
    expect(clusterNotes([ready(EAST, { partial: true })], NOW)[0].texts).toEqual(['The report isn’t complete.']);
    const said = 'These kinds couldn\'t be read: PersistentVolume.';
    expect(clusterNotes([ready(EAST, { partial: true, missing: ['PersistentVolume'], notes: [said] })], NOW)[0].texts).toEqual([said]);
    expect(clusterNotes([ready(EAST, { partial: true, missing: ['PersistentVolume'], notes: ['Check the pool.'] })], NOW)[0].texts).toEqual(['The agent couldn’t read: PersistentVolume.', 'Check the pool.']);
  });
});

describe('amounts', () => {
  test('nodes without a price are named, and no price is never 0', () => {
    expect(savingText(NONE, 'USD')).toBeUndefined();
    expect(savingText({ nodes: 3, withoutPrice: 1, perMonth: 442 }, 'USD')).toEqual({ amount: '$442 a month', nodes: '3 nodes, 1 without a price' });
    expect(savingText({ nodes: 1, withoutPrice: 1, perMonth: 0 }, 'USD')).toEqual({ nodes: '1 node without a price' });
  });

  test('different currencies are never added, and own prices without one are the same everywhere', () => {
    const own = { pricing: { source: 'own' as const } };
    const totals = totalsByCurrency([ready('a'), ready('b'), ready('c', { pricing: { source: 'list', currency: 'EUR' } }), ready('d', own), ready('e', own), ready('f', { autoscalers: [] })]);
    expect(totals.map((t) => [t.clusters.join(), t.currency, t.perMonth, t.nodes])).toEqual([
      ['d,e', undefined, 1176, 4],
      ['a,b', 'USD', 1176, 4],
      ['c', 'EUR', 588, 2],
    ]);
  });

  test('nodes that can’t be judged aren’t said to stay', () => {
    const items = [ready(EAST, { totals: { nodes: 4, blocked: 2, removable: NONE, outcomes: { notSure: 3 } } })];
    expect(text(<NodeTotals items={items} now={NOW} />)).toMatch(/Not known 3 nodes can’t be judged/);
  });

  test('the total is the one of the server, not the sum of the rows', () => {
    const rows = [blocker(), blocker({ id: 'b2', alone: { nodes: 2, withoutPrice: 0, perMonth: 500 }, together: { nodes: 2, withoutPrice: 0, perMonth: 500 } })];
    const t = text(<BlockersPage />, { data: [list(rows)] });
    expect(t).toMatch(/If all is fixed \$588 a month 2 nodes/);
    expect(t).not.toContain('$794');
    expect(t).toContain('don’t add it to them');
  });

  test('what goes only together with others is said apart', () => {
    expect(togetherText(blocker())).toBeUndefined();
    expect(togetherText(blocker({ together: { nodes: 2, withoutPrice: 0, perMonth: 588 } }))).toBe('With the other blockers of its nodes: $588 a month, 2 nodes');
  });
});

describe('Blockers', () => {
  const row = (over: Partial<Blocker>) => text(<BlockersPage />, { data: [list([blocker(over)])] });

  test('what, where, fix with its risk, and the nodes', () => {
    const raw = html(<BlockersPage />, { data: [list([blocker()])] });
    for (const shown of ['PodDisruptionBudget shop/cart', 'The only pod can never move.', 'Holds pods of Deployment shop/cart', 'Run 2 replicas.', 'A second pod costs something.', '$294 a month']) expect(strip(raw)).toContain(shown);
    expect(raw).toContain('/node-blockers/nodes?cluster=example-east&amp;blocker=b1');
  });

  test('why there is no amount, also for what the UI does not know', () => {
    const none = { alone: NONE, together: NONE };
    expect(row({ ...none, reason: 'noRoom' })).toContain('the pods fit nowhere else');
    expect(row({ ...none, reason: 'later' as Blocker['reason'], code: 'newCode' as Blocker['code'], effect: 'odd' as Blocker['effect'] })).toMatch(/newCode odd.*No amount: later/);
    const others = [{ id: 'b2', code: 'doNotDisrupt' as const, effect: 'blocks' as const, object: { kind: 'Deployment', namespace: 'shop', name: 'web' } }];
    expect(row({ ...none, reason: 'otherBlockers', otherBlockers: others, otherBlockerCount: 5 })).toContain('only together with Deployment shop/web and 4 more');
    expect(row({ ...none, effect: 'temporary', reason: 'temporary', fix: undefined })).toMatch(/Temporary.*Goes by itself/);
    expect(row({ ...none, effect: 'mayBlock', reason: 'notSure', fix: undefined })).toMatch(/May block.*No fix known/);
  });

  test('a match in the workloads that are not listed is explained', () => {
    const many = blocker({ workloadCount: 31 });
    expect(hiddenMatch(many, 'worker-29')).toBe(true);
    expect(hiddenMatch(many, 'CART')).toBe(false);
    expect(hiddenMatch(blocker(), 'worker-29')).toBe(false);
    expect(row({ workloadCount: 31 })).toContain('Deployment shop/cart and 30 more');
  });

  test('those that are gone have no nodes to look at, and saved nothing for sure', () => {
    const raw = html(<BlockersPage />, { data: [list([blocker({ resolvedAt: '2026-01-04T10:00:00Z' })], { resolved: true })], url: '/?resolved=true' });
    expect(strip(raw)).toContain('not what was saved');
    expect(raw).not.toContain('blocker=b1');
  });

  test('text of the server is only text', () => {
    expect(html(<BlockersPage />, { data: [list([blocker({ message: '<img src=x>' })])] })).not.toContain('<img');
  });

  test('servers that can not do it', () => {
    const info = serverInfo({ missing: [{ feature: 'consolidation', reason: 'It needs agents.' }] });
    expect(text(<BlockersPage />, { info })).toMatch(/can't check the nodes It needs agents\./);
    expect(html(<Layout>x</Layout>, { info })).not.toContain('href="/node-blockers"');
    expect(html(<Layout>x</Layout>)).toContain('href="/node-blockers"');
    expect(text(<BlockersPage />, { state: new ProblemError('x', 501, 'not_implemented') })).toContain('needs a newer version of Sartor');
    expect(text(<BlockersPage />, { state: new ProblemError('There is nothing at this path', 404, 'not_found') })).toContain('needs a newer version of Sartor');
  });
});

describe('Nodes', () => {
  test('what holds a node, its use and its price', () => {
    const t = text(<NodesPage />, { data: [nodes([node(), node({ name: 'node-2', outcome: 'goesAnyway', blockers: [], price: undefined, noPrice: 'spot', spot: true, savingPerMonth: 0 })])] });
    expect(t).toMatch(/node-1.*Could go without its blockers.*PodDisruptionBudget shop\/cart 34% CPU 50% memory 3 pods \$294 \$294/);
    expect(t).toMatch(/node-2.*Spot.*Goes by itself.*Nothing.*Spot, no fixed price —/);
  });

  test('the nodes of one blocker', () => {
    const t = text(<NodesPage />, { selected: [EAST], data: [nodes([node()], { cluster: [EAST], blocker: 'b1' })], url: `/?cluster=${EAST}&blocker=b1` });
    expect(t).toContain('Held by PodDisruptionBudget cart');
  });
});

describe('on other pages', () => {
  const w = { cluster: EAST, namespace: 'shop', group: 'apps', kind: 'Deployment', name: 'cart' };
  const card = (value: unknown, state?: ClusterNodes[]) => text(<NodeBlockersCard workload={w} />, { selected: [EAST], state, data: [[['workload-blockers', w], value]] });

  test('a workload shows its blockers, and nothing without one', () => {
    expect(card({ items: [blocker()], total: 1 })).toMatch(/Keeps nodes from being removed.*aren’t part of the savings.*\$294 a month/);
    expect(card({ items: [], total: 0 })).toBe('');
    expect(card(new ProblemError('x', 501, 'not_implemented'))).toBe('');
    expect(card(new ProblemError('boom', 500, 'internal'))).toContain('boom');
    expect(card({ items: [blocker()], total: 1 }, [{ ...ready(EAST, { collectedAt: '2026-01-02T12:00:00Z' }), state: 'disconnected', message: 'It is away.' }])).toContain('This is from 3 days ago. It is away.');
  });

  test('the clusters show it apart from the savings, and only where a report exists', () => {
    const t = text(<Clusters />, { state: [ready(), { cluster: WEST, state: 'off' }] });
    expect(t).toMatch(/Node blockers.*2 of 4 nodes blocked \$588 a month, 2 nodes could go/);
    expect(t).toMatch(/Never reported.*Off/);
    expect(text(<Clusters />, { state: [{ cluster: WEST, state: 'off' }] })).not.toContain('Node blockers');
  });
});
