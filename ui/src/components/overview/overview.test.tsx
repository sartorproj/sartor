import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { normalizeFleet } from '@/lib/api';
import { fleetQueryFor, parseFleetView } from '@/lib/fleet';
import { FLEET_RESPONSE, FLEET_UNSUPPORTED_RESPONSE } from '@/lib/serverContract.fixtures';
import { FleetOverview } from './FleetOverview';
import { FleetHeadline } from './FleetHeadline';
import { FleetSection } from './FleetSection';
import { TrendSection } from './TrendSection';

const page = (client: QueryClient, url = '/') =>
  renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[url]}>
        <FleetOverview />
      </MemoryRouter>
    </QueryClientProvider>,
  );

const text = (html: string) => html.replace(/<[^>]*>/g, ' ').replace(/\s+/g, ' ');

function expectClean(html: string) {
  expect(text(html)).not.toMatch(/\b(NaN|undefined|null|Infinity)\b|\[object Object\]/);
}

const report = (over: Record<string, unknown> = {}) => normalizeFleet({ ...FLEET_RESPONSE.data, ...over });
const view = parseFleetView(new URLSearchParams());

describe('Over time', () => {
  test('shows the totals and the charts', () => {
    const client = new QueryClient();
    client.setQueryData(['v2', 'fleet', fleetQueryFor(view)], report());
    const html = page(client);
    expect(html).toContain('Managed workloads (142)');
    expect(html).toContain('CPU requested went from 121 cores');
    expect(html).toContain('href="/changes"');
    expectClean(html);
  });

  test('says which filters of the page it follows', () => {
    const picked = parseFleetView(new URLSearchParams('namespace=apps&namespace=data'));
    const client = new QueryClient();
    client.setQueryData(['v2', 'fleet', fleetQueryFor(picked)], report());
    const html = text(page(client, '/?namespace=apps&namespace=data&search=ignored'));
    expect(html).toContain('Only apps and data.');
    expect(html).toContain('$894 merged');
  });

  test('without any Tailoring it shows all workloads and says so', () => {
    const client = new QueryClient();
    client.setQueryData(['v2', 'fleet', fleetQueryFor(view)], report({ workloads: 0 }));
    client.setQueryData(['v2', 'fleet', fleetQueryFor(view, 'all')], report({ workloads: 0, scope: 'all' }));
    const html = page(client);
    expect(html).toContain('There are no numbers for managed workloads yet, so this shows all workloads.');
    expect(html).toMatch(/aria-pressed="true"[^>]*>All workloads/);
    const picked = page(client, '/?scope=managed');
    expect(picked).toMatch(/aria-pressed="true"[^>]*>Managed workloads/);
  });

  test('says that it is reading while nothing has arrived', () => {
    const html = page(new QueryClient());
    expect(html).toContain('The first load of a large fleet can take a minute.');
    expectClean(html);
  });
});

const inRouter = (node: React.ReactNode) => renderToStaticMarkup(<MemoryRouter>{node}</MemoryRouter>);

const events = (n: number, over: Record<string, unknown> = {}) =>
  Array.from({ length: n }, (_, i) => ({ ...FLEET_RESPONSE.data.events[0], tailoring: `example-${i}`, number: i + 1, ...over }));

describe('monthly savings', () => {
  const headline = (r: ReturnType<typeof report>) => text(renderToStaticMarkup(<FleetHeadline report={r} pricing={r.savings?.pricing} />));

  test('show what was merged, in the currency of the prices', () => {
    expect(headline(report())).toContain('$894 merged a month, by the changes merged in this window');
    const savings = { ...FLEET_RESPONSE.data.savings, pricing: { source: 'opencost', cpuPricePerCoreHour: 0.03 } };
    expect(headline(report({ savings }))).toContain('894');
    expect(headline(report({ savings }))).not.toContain('$');
  });

  test('are zero before anything merged, and left out without a price', () => {
    expect(headline(report({ events: [], savings: { ...FLEET_RESPONSE.data.savings, costPerMonth: [] } }))).toContain('$0 merged');
    const unpriced = { ...FLEET_RESPONSE.data.savings, costPerMonth: undefined, pricing: undefined };
    expect(headline(report({ savings: unpriced }))).not.toContain('Saved by merged changes');
    expect(text(renderToStaticMarkup(<TrendSection report={report({ savings: unpriced })} />))).not.toContain('Monthly savings');
  });

  test('have a trend that says which prices it uses', () => {
    const html = text(renderToStaticMarkup(<TrendSection report={report()} />));
    expect(html).toContain('$894 a month');
    expect(html).toContain('uses today’s prices');
  });
});

describe('verified savings', () => {
  const verifiedEvents = [
    { ...FLEET_RESPONSE.data.events[0], verification: 'Verified', rolledOutAt: '2026-12-28T13:10:00Z' },
    { ...FLEET_RESPONSE.data.events[0], tailoring: 'example-web', cpuCores: -10, memoryGiB: -8, verification: 'Observing' },
  ];
  const verified = report({ events: verifiedEvents, savings: { ...FLEET_RESPONSE.data.savings, basis: 'verified' } });
  const page = (r: ReturnType<typeof report>) => text(inRouter(<><FleetHeadline report={r} pricing={r.savings?.pricing} /><TrendSection report={r} /></>));

  test('are called verified, while the merged changes keep their full size', () => {
    const html = page(verified);
    expect(html).toContain('−32.3 cores · −90.0 GiB');
    expect(html).toContain('$894 verified');
    expect(html).toContain('Monthly savings from verified merges');
    expect(html).toContain('CPU freed by verified merges');
    expect(html).toContain('22.3 cores less requested');
    expect(html).toContain('Regressed and reverted changes do not count');
    expect(html).not.toContain('$894 merged');
    expect(html).not.toContain('deployed yet');
  });

  test('are not claimed by a server that counts from the merge', () => {
    const html = page(report());
    expect(html).toContain('$894 merged');
    expect(html).toContain('Memory freed by merges');
    expect(html).not.toMatch(/verified/i);
  });

});

describe('TrendSection', () => {
  test('shows what merges freed and the efficiency', () => {
    const html = text(renderToStaticMarkup(<TrendSection report={report()} />));
    expect(html).toContain('22.3 cores less requested');
    expect(html).toContain('82.0 GiB less requested');
    expect(html).toContain('CPU 40.6%');
    expect(html).toContain('whether or not the change is deployed yet');
    expectClean(html);
  });

  test('without recorded changes only the efficiency is left', () => {
    const html = renderToStaticMarkup(<TrendSection report={report({ savings: undefined })} />);
    expect(html).not.toContain('freed by merges');
    expect(html).toContain('Efficiency');
    expect(renderToStaticMarkup(<TrendSection report={report({ savings: undefined, cpu: {}, memory: {} })} />)).toBe('');
  });
});

describe('FleetSection', () => {
  test('markers are buttons that name the change', () => {
    const html = inRouter(<FleetSection report={report({ events: events(3, { time: '2026-12-28T12:10:00Z', cpuCores: -4 }) })} />);
    expect(html).toMatch(/<button[^>]*><span class="sr-only">[^<]*: 3 merged, −12\.0 cores</);
    expect(html).toContain('Recommended');
    expect(renderToStaticMarkup(<FleetSection report={report({ events: undefined, cpu: { requested: [1, 1, 1] }, memory: undefined })} />)).not.toContain('Recommended');
  });

  test('a partial report draws what arrived and shows the progress', () => {
    const timestamps = Array.from({ length: 168 }, (_, i) => 1798416000 + i * 3600);
    const requested = timestamps.map((_, i) => (i < 96 ? null : 100));
    const html = inRouter(<FleetSection report={report({ partial: true, dataFrom: undefined, timestamps, cpu: { requested }, memory: undefined })} />);
    expect(html).toContain('3 of 7 days so far');
    expect(html).toContain('CPU requested went from 100 cores');
    expectClean(html);
  });

  test('explains missing values, an unsupported source, an empty window and a failure', () => {
    expect(text(inRouter(<FleetSection report={report()} />))).toContain('Some values could not be read: Memory average usage.');
    expect(renderToStaticMarkup(<FleetSection report={normalizeFleet(FLEET_UNSUPPORTED_RESPONSE.data)} />)).toContain('does not provide totals over all workloads');
    expect(renderToStaticMarkup(<FleetSection report={report({ cpu: {}, memory: {} })} />)).toContain('No requests or usage recorded');
    const failed = renderToStaticMarkup(<FleetSection error={new Error('no Atelier found')} onRetry={() => {}} />);
    expect(failed).toContain('no Atelier found');
    expect(failed).toContain('Retry');
    expect(inRouter(<FleetSection report={report()} error={new Error('timed out')} />)).toContain('The last refresh failed');
  });
});

describe('FleetHeadline', () => {
  test('says since when changes are recorded, when that is later than the window', () => {
    expect(text(renderToStaticMarkup(<FleetHeadline report={report({ eventsFrom: '2026-12-28T13:05:00Z' })} />))).toMatch(/Merged changes .* since Dec 28/);
    expect(text(renderToStaticMarkup(<FleetHeadline report={report({ events: [] })} />))).toContain('Merged changes 0 in this window');
    expect(renderToStaticMarkup(<FleetHeadline report={report({ events: undefined })} />)).not.toContain('Merged changes');
  });

  test('compares requests with the start of the window, green for a decrease', () => {
    const html = renderToStaticMarkup(<FleetHeadline report={report()} />);
    expect(html).toContain('−18.5%');
    expect(html).toContain('text-good');
    expect(html).toContain('35.3% used');
    expect(html).toContain('−22.3 cores · −82.0 GiB');
    expectClean(html);
  });

  test('gives no change while older days are missing', () => {
    const html = renderToStaticMarkup(<FleetHeadline report={report({ partial: true, cpu: { requested: [null, 5, 4] }, memory: { requested: [null, 5, 4] } })} />);
    expect(html).toContain('reading older days…');
    expect(html).not.toContain('%');
    expectClean(html);
  });
});
