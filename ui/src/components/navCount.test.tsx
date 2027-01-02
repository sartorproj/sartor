import { expect, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { Bell, Boxes, GitPullRequest, House, Network } from 'lucide-react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { useNavCounts, type NavCounts } from '@/areas/navCounts';
import type { NavArea } from '@/areas/navigation';
import type { AreaCount } from '@/areas/types';
import { NavList, PhoneBar } from './Layout';

const area = (id: string, icon: NavArea['nav']['icon'], count?: AreaCount, group?: NavArea['nav']['group']): NavArea => ({
  id,
  nav: { label: id, icon, to: `/${id}`, count, group },
  routes: {},
});
const count = (over: Partial<AreaCount> = {}): AreaCount => ({ what: 'waiting for your approval', load: async () => 0, ...over });
const areas = (of?: AreaCount) => [
  area('home', House),
  area('alerts', Bell, undefined, 'respond'),
  area('changes', GitPullRequest, of, 'respond'),
  area('workloads', Boxes, undefined, 'optimise'),
  area('clusters', Network, undefined, 'manage'),
];

function counts(of: AreaCount, answer?: number, failed = false): NavCounts {
  const client = new QueryClient();
  const key = ['v2', 'nav-count', 'changes', []];
  if (answer !== undefined) client.setQueryData(key, answer);
  if (failed) client.getQueryCache().build(client, { queryKey: key }).setState({ status: 'error', error: new Error('HTTP 500') });
  let seen: NavCounts = {};
  function Probe() {
    seen = useNavCounts(areas(of));
    return null;
  }
  renderToStaticMarkup(<QueryClientProvider client={client}><MemoryRouter><Probe /></MemoryRouter></QueryClientProvider>);
  return seen;
}

test('only a number that is known and not 0 is shown', () => {
  expect(counts(count(), 3)).toEqual({ changes: { count: 3, what: 'waiting for your approval' } });
  expect(counts(count(), 0)).toEqual({});
  expect(counts(count())).toEqual({});
  expect(counts(count(), 3, true)).toEqual({});
  expect(counts(count({ shown: () => false }), 3)).toEqual({});
});

const text = (html: string) => html.replace(/<svg.*?<\/svg>/g, '').replace(/<[^>]+>/g, '');
const show = (n: number, part: typeof NavList | typeof PhoneBar) => {
  const Part = part;
  return renderToStaticMarkup(<MemoryRouter><Part areas={areas()} counts={{ changes: { count: n, what: 'waiting for your approval' } }} /></MemoryRouter>);
};

test('the link has the number, and screen readers get all of it', () => {
  expect(show(3, NavList)).toContain('<span aria-hidden="true">3</span><span class="sr-only">3 waiting for your approval</span>');
  expect(show(99, NavList)).toContain('>99</span>');
  expect(show(1204, NavList)).toContain('<span aria-hidden="true">99+</span><span class="sr-only">1,204 waiting for your approval</span>');
  expect(show(3, NavList).match(/sr-only/g)).toHaveLength(1);
});

test('on phones "More" has the number of what is in there', () => {
  expect(text(show(3, PhoneBar))).toBe('homealertsworkloadsMore33 waiting for your approval');
});
