import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { normalizeAmounts, normalizeWorkloadRow, type WorkloadSavingsRow } from '@/lib/api';
import { RUNNING_TIME_NOTE } from '@/lib/runningTime';
import { exampleRow, excludedRow, increaseRow, jobRow } from '@/lib/testFixtures';
import { clusterBreakdown, savingsGroups } from '@/lib/workloadFacets';
import { EMPTY_FILTERS, parseWorkloadViewState } from '@/lib/workloadQuery';
import { workloadRowKey } from '@/lib/workloadDisplay';
import { scanOfRows } from '@/lib/v2/testFixtures';
import { workloadReport, type WorkloadSavingsReport } from '@/lib/workloadReport';
import { RunningTimeNote } from '../RunningTimeNote';
import { ClusterBars } from './ClusterBars';
import { ConvertedTotals } from './ConvertedTotals';
import { SavingsHeadline } from './SavingsHeadline';
import { SavingsMap } from './SavingsMap';
import { WorkloadTable } from './WorkloadTable';

const BROKEN = ['NaN', 'undefined', 'null', '[object Object]', 'Infinity'];

function expectClean(html: string) {
  const text = html.replace(/<[^>]*>/g, ' ');
  for (const bad of BROKEN) expect(text).not.toMatch(new RegExp(`(^|[^A-Za-z])${bad.replace(/[[\]]/g, '\\$&')}([^A-Za-z]|$)`));
}

const wrap = (node: React.ReactNode, client = new QueryClient()) =>
  renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter>{node}</MemoryRouter>
    </QueryClientProvider>,
  );

const report = (rows: unknown[], extra: Partial<WorkloadSavingsReport> = {}): WorkloadSavingsReport => ({
  ...workloadReport(scanOfRows(rows.map(normalizeWorkloadRow)), parseWorkloadViewState(new URLSearchParams()).state),
  ...extra,
});

const tableProps = { sort: 'cpu.netCores', order: 'desc' as const, onSort: () => {}, onToggle: () => {}, expanded: new Set<string>() };

describe('SavingsHeadline', () => {
  test('shows requested → recommended with the change of requests, green for savings', () => {
    const html = renderToStaticMarkup(<SavingsHeadline report={report([exampleRow()])} />);
    expect(html).toContain('3.0');
    expect(html).toContain('1.5');
    expect(html).toContain('−50.0%');
    expect(html).toContain('text-good');
    expect(html).toContain('−1.5');
    expectClean(html);
  });

  test('a null netPercent is a dash and an increase is amber', () => {
    const html = renderToStaticMarkup(
      <SavingsHeadline
        report={report([], {
          totals: normalizeAmounts({ cpu: { reclaimableCores: 0, increaseCores: 2, netCores: -2, totalRequestedCores: 0 }, memory: { reclaimableGiB: 0, increaseGiB: 0, netGiB: 0 } }),
        })}
      />,
    );
    expect(html).toContain('—');
    expect(html).toContain('+2.0');
    expect(html).toContain('text-warn');
    expectClean(html);
  });

  test('very large totals stay short', () => {
    const html = renderToStaticMarkup(
      <SavingsHeadline report={report([], { totals: normalizeAmounts({ cpu: { reclaimableCores: 3e5, increaseCores: 0, netCores: 3e5, totalRequestedCores: 4.9e5, netPercent: 61 }, memory: { reclaimableGiB: 0, increaseGiB: 0, netGiB: 0 } }) })} />,
    );
    expect(html).toContain('490K');
    expect(html).toContain('−300K');
  });

  test('loading shows skeletons, an error without data shows dashes', () => {
    expect(renderToStaticMarkup(<SavingsHeadline loading />)).toContain('animate-pulse');
    const html = renderToStaticMarkup(<SavingsHeadline />);
    expect(html).not.toContain('animate-pulse');
    expect(html).toContain('—');
    expectClean(html);
  });

  test('garbage totals render without broken text', () => {
    const html = renderToStaticMarkup(<SavingsHeadline report={report([], { totals: normalizeAmounts('x') })} />);
    expectClean(html);
  });
});

describe('WorkloadTable', () => {
  const rows: WorkloadSavingsRow[] = [
    exampleRow({ autoscalerKinds: ['HPA', 'VPA'], autoscalerConflicts: 2 }),
    excludedRow(),
    increaseRow('example-grower', 1, 0.5),
    exampleRow({ tailoring: 'example-' + 'x'.repeat(200), workloadName: 'example-' + 'x'.repeat(200), replicas: null }),
  ];

  test('rows link to the Tailoring and show the change of requests', () => {
    const html = wrap(<WorkloadTable rows={rows} {...tableProps} />);
    expect(html).toContain('href="/clusters/example-cluster-a/namespaces/example-namespace/workloads/Deployment/example-app"');
    expect(html).toContain('−50.0%');
    expect(html).toContain('>HPA<');
    expect(html).toContain('>VPA<');
    expect(html).toContain('aria-label="2 autoscaler conflicts; open the workload for details"');
    expect(html).toContain('aria-sort="descending"');
    expectClean(html);
  });

  test('excluded rows show their reason instead of numbers', () => {
    const html = wrap(<WorkloadTable rows={[excludedRow()]} {...tableProps} />);
    expect(html).toContain('Excluded · No replica count');
    expect(html).toContain('>KEDA<');
    expectClean(html);
    const unknown = wrap(<WorkloadTable rows={[excludedRow({ excludedReason: 'noMetrics' }), excludedRow({ excludedReason: null })]} {...tableProps} />);
    expect(unknown).toContain('Excluded · noMetrics');
    expect(unknown).toContain('>Excluded<');
  });

  describe('jobs', () => {
    const table = (row: unknown, open = false) => {
      const rows = report([row]).workloads;
      return wrap(<WorkloadTable rows={rows} {...tableProps} expanded={new Set(open ? [workloadRowKey(rows[0], 0)] : [])} />);
    };

    test('show the running time instead of replicas', () => {
      const html = table(jobRow(30000), true);
      expect(html).toContain('title="0.35 pods on average">8h 20m/day<');
      expect(html).toContain('>8h 20m</span>');
      expect(html).toContain('>0.35</span>');
      expect(html).toContain('>On average<');
      expect(html).not.toContain('All replicas');
      expectClean(html);
    });

    test('count more than a day when several pods run at once, and very short times', () => {
      expect(table(jobRow(133200))).toContain('title="1.5 pods on average">37h/day<');
      const short = table(jobRow(7));
      expect(short).toContain('>7s/day<');
      expect(short).toContain('&gt;−0.001');
      expectClean(short);
    });

    test('say so when no other run is expected', () => {
      const html = table(jobRow(0), true);
      expect(html).toContain('>0s/day<');
      expect(html).toContain('there is nothing to save');
      expectClean(html);
    });

    test('without runs or a running time have a dash and the reason', () => {
      const job = { workloadKind: 'CronJob', autoscalerKinds: [] };
      expect(table(excludedRow({ ...job, excludedReason: 'noAnalysis' }))).toContain('Excluded · No analysis yet');
      const html = table(excludedRow(job));
      expect(html).toContain('Excluded · No running time');
      expect(html).toContain('title="Not known how long its pods run">—<');
    });

    test('ignore a running time that is not one', () => {
      for (const bad of ['soon', -5, null, NaN, {}]) expect(report([{ ...jobRow(60), podSecondsPerDay: bad }]).workloads[0].podSecondsPerDay).toBeUndefined();
    });

    test('are explained below the table, and only then', () => {
      const text = (rows: unknown[]) => renderToStaticMarkup(<RunningTimeNote rows={report(rows).workloads} />);
      expect(text([exampleRow(), jobRow(60)])).toContain(RUNNING_TIME_NOTE);
      expect(text([exampleRow(), excludedRow()])).toBe('');
      expect(text([])).toBe('');
    });
  });

  test('rows of other kinds have no running time', () => {
    const rows = [exampleRow()];
    const html = wrap(<WorkloadTable rows={rows} {...tableProps} expanded={new Set([workloadRowKey(rows[0], 0)])} />);
    expect(html).toContain('All replicas');
    expect(html).not.toContain('Running time');
    expect(html).not.toContain('/day');
  });

  test('has what is possible a month only when there are prices', () => {
    const priced = exampleRow({ cost: { reclaimablePerHour: 1, increasePerHour: 0, netPerHour: 1, reclaimablePerMonth: 730, increasePerMonth: 0, netPerMonth: 730 } });
    const html = wrap(<WorkloadTable rows={[priced, exampleRow({ tailoring: 'example-b' })]} {...tableProps} currency="EUR" />);
    expect(html).toContain('A month');
    expect(html).toContain('€730');
    expectClean(html);
    expect(wrap(<WorkloadTable rows={[exampleRow()]} {...tableProps} />)).not.toContain('A month');
  });

  test('increases are amber with a plus sign', () => {
    const html = wrap(<WorkloadTable rows={[increaseRow('example-grower', 1, 0.5)]} {...tableProps} />);
    expect(html).toMatch(/text-warn[^>]*>\+/);
  });

  test('an expanded row shows per-pod sizing, autoscalers and the excluded reason', () => {
    const expanded = new Set([workloadRowKey(rows[0], 0), workloadRowKey(rows[1], 1)]);
    const html = wrap(<WorkloadTable rows={rows} {...tableProps} expanded={expanded} />);
    expect(html).toContain('CPU per pod');
    expect(html).toContain('Current → recommended');
    expect(html).toContain('No replica count');
    expect(html).toContain('Open the workload');
    expect(html).toContain('aria-expanded="true"');
    expectClean(html);
  });

  test('garbage rows render without broken text', () => {
    const garbage = [null, 'x', { cluster: { a: 1 }, included: true, cpu: { netCores: 'NaN', netPercent: Infinity }, memory: [], replicas: -1 }].map(normalizeWorkloadRow);
    const expanded = new Set(garbage.map((r, i) => workloadRowKey(r, i)));
    expectClean(wrap(<WorkloadTable rows={garbage} {...tableProps} expanded={expanded} />));
  });
});

test('the totals with converted targets replace the others', () => {
  const totals = normalizeAmounts({ cpu: { netCores: 12.5 }, memory: { netGiB: -3 }, cost: { netPerMonth: 420 } });
  const text = renderToStaticMarkup(<ConvertedTotals totals={totals} currency="USD" />).replace(/<[^>]+>/g, '');
  expect(text).toContain('−12.5 cores and +3.0 GiB, net savings of $420 a month');
  expect(text).toContain('isn’t added');
  expect(text).not.toContain('Converting requests more');
  const more = normalizeAmounts({ cpu: { netCores: 20 }, memory: { netGiB: -3 }, cost: { netPerMonth: 700 } });
  const worse = renderToStaticMarkup(<ConvertedTotals totals={totals} normal={more} currency="USD" />).replace(/<[^>]+>/g, '');
  expect(worse).toContain('which costs $280 a month more than the recommendations');
  expect(worse).toContain('Converting requests more');
  expect(worse).not.toContain('savings');
  expect(renderToStaticMarkup(<ConvertedTotals />)).toBe('');
});

describe('SavingsMap and ClusterBars', () => {
  const rows = [exampleRow(), increaseRow('example-grower', 1, 0.5, { workloadNamespace: 'example-other' }), exampleRow({ cluster: 'example-cluster-b', tailoring: 'example-b' })];
  const mapProps = { resource: 'cpu' as const, onResource: () => {}, view: 'treemap' as const, onView: () => {}, onDrill: () => {} };

  test('tiles are green for savings and amber for increases', () => {
    const { groups, level } = savingsGroups(rows, EMPTY_FILTERS, 'cpu');
    const html = wrap(<SavingsMap {...mapProps} groups={groups} level={level} />);
    expect(html).toContain('var(--color-good) ');
    expect(html).toContain('var(--color-warn) ');
    expect(html).toContain('example-cluster-a / example-namespace');
    expectClean(html);
    expectClean(wrap(<SavingsMap {...mapProps} view="bars" groups={groups} level={level} />));
  });

  test('narrowed to one namespace the map links to workloads', () => {
    const filters = { ...EMPTY_FILTERS, clusters: ['example-cluster-a'], namespaces: ['example-namespace'] };
    const { groups, level } = savingsGroups(rows, filters, 'memory');
    expect(level).toBe('workload');
    expect(wrap(<SavingsMap {...mapProps} groups={groups} level={level} />)).toContain('href="/clusters/example-cluster-a/namespaces/example-namespace/workloads/Deployment/example-app"');
  });

  test('empty, loading and error states', () => {
    expect(wrap(<SavingsMap {...mapProps} groups={[]} level="namespace" />)).toContain('No request changes');
    expect(wrap(<SavingsMap {...mapProps} groups={[]} level="namespace" loading />)).toContain('animate-pulse');
    expect(wrap(<SavingsMap {...mapProps} groups={[]} level="namespace" error="example failure" />)).toContain('example failure');
  });

  test('more than ten clusters are all listed', () => {
    const many = Array.from({ length: 14 }, (_, i) => exampleRow({ cluster: `example-cluster-${i}`, tailoring: `example-${i}` }));
    const html = renderToStaticMarkup(<ClusterBars clusters={clusterBreakdown(many, EMPTY_FILTERS)} selected={['example-cluster-3']} onToggle={() => {}} canFilter={() => true} />);
    expect(html.match(/<li/g)).toHaveLength(14);
    expect(html).toContain('aria-pressed="true"');
    expect(html).toContain('−50.0%');
    expectClean(html);
  });
});
