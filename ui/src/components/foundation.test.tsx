import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import type { ReactNode } from 'react';
import { cn } from '@/lib/utils';
import { FilterBar } from './FilterBar';
import { Facts, Page, PageTabs, Panel, ValueChange } from './Page';
import { Loading, State, type StateKind } from './State';
import { EventList, Timeline } from './Timeline';

const html = (node: ReactNode, at = '/') => renderToStaticMarkup(<MemoryRouter initialEntries={[at]}>{node}</MemoryRouter>);
const text = (node: ReactNode) => html(node).replace(/<[^>]+>/g, '');

test('our own text sizes stay next to a colour', () => {
  expect(cn('text-13 text-foreground')).toBe('text-13 text-foreground');
  expect(cn('text-foreground text-title')).toBe('text-foreground text-title');
  expect(cn('text-sm text-13')).toBe('text-13');
  expect(cn('text-title text-xs')).toBe('text-xs');
});

describe('Page', () => {
  test('has one heading, the pages above and marks the open tab', () => {
    const out = html(
      <Page title="checkout-api" sentence="Fits." crumbs={[{ label: 'Workloads', to: '/workloads' }]} tabs={<PageTabs label="Workload" tabs={[{ to: '/w', label: 'Timeline', end: true }, { to: '/w/sizing', label: 'Sizing', count: 2 }]} />}>
        <Panel title="Memory">x</Panel>
      </Page>,
      '/w/sizing',
    );
    expect(out.match(/<h1/g)).toHaveLength(1);
    expect(out).toContain('href="/workloads"');
    expect(out.match(/aria-current="page"/g)).toHaveLength(1);
    expect(out).toMatch(/aria-current="page"[^>]*href="\/w\/sizing"/);
    expect(out).toContain('aria-label="Memory"');
  });

  test('leaves out what it was not given', () => {
    const out = html(<Page title="Home">x</Page>);
    expect(out).not.toContain('<nav');
    expect(out).not.toContain('undefined');
  });
});

test('facts are a list of terms in both layouts', () => {
  for (const layout of ['line', 'rows'] as const) {
    expect(html(<Facts layout={layout} facts={[{ label: 'Memory', value: '1 GiB', note: 'too low' }]} />)).toMatch(/<dl.*<dt.*Memory.*<dd.*1 GiB.*too low/);
  }
});

test('a changed value is a sentence for screen readers', () => {
  expect(text(<ValueChange from="1.2 GiB" to="1.7 GiB" />)).toBe('from 1.2 GiB to 1.7 GiB');
});

describe('State', () => {
  test('only what changes under the user is announced', () => {
    const role = (kind: StateKind) => html(<State kind={kind} title="x" />).match(/role="(\w+)"/)?.[1];
    expect(role('away')).toBe('alert');
    expect(role('noMatch')).toBe('status');
    expect(role('empty')).toBeUndefined();
    expect(role('forbidden')).toBeUndefined();
  });

  test('loading says what comes, and shows its shape only after a moment', () => {
    expect(html(<Loading what="the changes" />)).toContain('invisible');
    expect(html(<Loading what="the changes" delay={0} />)).not.toContain('invisible');
    expect(text(<Loading what="the changes" />)).toBe('Loading the changes');
  });
});

test('the filter bar says how many hidden filters are in use, and offers to clear only then', () => {
  const idle = html(<FilterBar more={<i />}>x</FilterBar>);
  expect(idle).not.toContain('in use');
  expect(idle).not.toContain('Clear filters');
  expect(text(<FilterBar more={<i />} moreActive={2} onClear={() => {}} result="3 of 51">x</FilterBar>)).toBe('xMore filters2 in useClear filters3 of 51');
});

describe('Timeline', () => {
  const rows = [
    { id: 'alerts', label: 'Alerts', events: [{ id: '1', time: 80, label: 'Firing', tone: 'bad' as const }] },
    { id: 'deploys', label: 'Deployments', events: [], gaps: [{ from: 10, to: 60, reason: 'The agent was not running.' }] },
    { id: 'git', label: 'Git', events: [], state: 'Not connected' },
  ];

  test('names each row, says what was not recorded and what is not connected', () => {
    const out = html(<Timeline label="Timeline of cart" from={0} to={100} rows={rows} focus={{ time: 80, label: 'Alert fired' }} />);
    expect(out).toContain('aria-label="Timeline of cart"');
    expect(out).toContain('Not recorded');
    expect(out).toContain('Not connected');
    expect(out).toContain('Alert fired');
    expect(out).toMatch(/<button[^>]*aria-label="Firing, /);
  });

  test('the chart describes itself', () => {
    const chart = { label: 'Memory', format: (v: number) => `${v} GiB`, points: [{ time: 0, value: 1 }, { time: 50, value: null }, { time: 90, value: 3 }], limit: [{ time: -10, value: 4 }] };
    expect(html(<Timeline label="x" from={0} to={100} rows={[]} chart={chart} />)).toContain('aria-label="Memory, now 3 GiB, highest 3 GiB, limit 4 GiB"');
    const both = html(<Timeline label="x" from={0} to={100} rows={[]} chart={{ ...chart, request: [{ time: 0, value: 2 }] }} />);
    expect(both).toContain('limit 4 GiB, request 2 GiB"');
    expect(both).toContain('Request 2 GiB');
    expect(html(<Timeline label="x" from={0} to={100} rows={[]} chart={{ ...chart, request: chart.limit }} />)).toContain('Request and limit 4 GiB');
  });

  test('a chart without values and a time of no length do not break', () => {
    const chart = { label: 'Memory', format: String, points: [] };
    expect(html(<Timeline label="x" from={0} to={100} rows={[]} chart={chart} />)).toContain('aria-label="Memory"');
    expect(html(<Timeline label="x" from={5} to={5} rows={rows} chart={chart} />)).toBe('');
  });

  test('the list has gaps too, links and a limit', () => {
    const out = html(<EventList from={0} to={100} rows={[{ ...rows[0], events: [{ ...rows[0].events[0], to: '/alerts/1' }] }, rows[1]]} />);
    expect(out).toContain('href="/alerts/1"');
    expect(out).toContain('The agent was not running.');
    const many = [{ id: 'p', label: 'Pods', events: Array.from({ length: 80 }, (_, i) => ({ id: String(i), time: i, label: 'Restart' })) }];
    expect(html(<EventList from={0} to={100} rows={many} />)).toContain('Show all 80');
    expect(html(<EventList from={0} to={100} rows={[]} />)).toContain('Nothing happened in this time');
  });
});
