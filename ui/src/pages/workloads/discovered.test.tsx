import { describe, expect, test } from 'bun:test';
import type { ReactNode } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { normalizeDiscoveryReport } from '@/lib/api';
import { containerSizes, discoveryRows, filterRows, reportWarnings } from '@/lib/discovery';
import { RUNNING_TIME_NOTE } from '@/lib/runningTime';
import { DISCOVERY_REPORT_RESPONSE } from '@/lib/serverContract.fixtures';
import type { Schemas } from '@/lib/v2/client';
import { workload } from '@/lib/v2/testFixtures';
import { LeftOutList } from './LeftOut';
import { NotFollowedList } from './NotFollowed';
import { MissingScans, ScanPanel } from './ScanPanel';
import { discovered, type Discovered } from './useDiscovered';

const { data } = DISCOVERY_REPORT_RESPONSE;
const [API, REPORTS, LEGACY, WORKER] = data.workloads;
const report = (changes: object = {}) => normalizeDiscoveryReport({ ...data, ...changes });

const CLUSTER = 'example-east';
type V1Workload = (typeof data.workloads)[number] & { podSecondsPerDay?: number; reason?: string };

const toV2 = (w: V1Workload, over: Partial<Schemas['DiscoveredWorkload']> = {}): Schemas['DiscoveredWorkload'] => ({
  cluster: CLUSTER,
  group: 'apps',
  namespace: w.namespace,
  kind: w.kind,
  name: w.name,
  replicas: w.replicas,
  podSecondsPerDay: w.podSecondsPerDay,
  containers: w.containers,
  provisioning: w.provisioning,
  reason: w.reason,
  message: w.message,
  protected: w.protected,
  signals: w.signals,
  confidence: w.confidence,
  notes: w.notes,
  savings: { cpuCores: w.cpuCores, memoryGiB: w.memoryGiB, requestedCpuCores: w.requestedCpuCores, requestedMemoryGiB: w.requestedMemoryGiB, cost: w.cost },
  ...over,
});

const scan = (over: Partial<Schemas['ClusterDiscovery']> = {}): Schemas['ClusterDiscovery'] => ({
  cluster: CLUSTER,
  state: 'ready',
  generatedAt: data.generatedAt,
  window: data.window,
  comparisonWindow: data.comparisonWindow,
  partial: false,
  metricsSource: data.metricsSource,
  totals: data.totals,
  pricing: data.pricing,
  warnings: [],
  ...over,
});

const skippedV2: Schemas['SkippedWorkload'][] = data.skipped.map((s) => ({
  workload: { cluster: CLUSTER, group: 'apps', namespace: s.namespace, kind: s.kind, name: s.name },
  reason: s.reason,
  message: (s as { message?: string }).message,
}));

const NOW = new Date('2026-12-29T02:08:14Z');
const found = (over: { scans?: Schemas['ClusterDiscovery'][]; workloads?: Schemas['DiscoveredWorkload'][]; skipped?: Schemas['SkippedWorkload'][]; followed?: Schemas['Workload'][] } = {}): Discovered =>
  discovered(over.scans ?? [scan()], over.workloads ?? data.workloads.map((w) => toV2(w)), over.skipped ?? skippedV2, over.followed ?? []);

const html = (node: ReactNode, url = '/') => renderToStaticMarkup(<MemoryRouter initialEntries={[url]}>{node}</MemoryRouter>);
const plain = (markup: string) => markup.replace(/<[^>]+>/g, ' ').replace(/&#x27;/g, "'").replace(/\s+/g, ' ');
const list = (of: Discovered = found(), url?: string) => html(<NotFollowedList data={of} now={NOW} />, url);
const scans = (of: Discovered = found()) => plain(html(<ScanPanel reports={of.reports} scans={of.scans} now={NOW} />));
const missing = (items: Schemas['ClusterDiscovery'][], reason?: string) => plain(html(<MissingScans scans={items} missing={reason} now={NOW} />));
const row = (name: string, of?: Discovered) =>
  list(of)
    .split('<tr')
    .find((tr) => tr.includes(`>${name}<`))
    ?.split('</tr>')[0] ?? '';
const names = (of: Discovered) => of.notFollowed.map((r) => `${r.cluster}/${r.workload.name}`);

describe('what Sartor follows is not listed again', () => {
  const api = { name: 'example-api', namespace: 'apps' };

  test('by what the scan says and by the list of the followed ones, also when the scan is older', () => {
    expect(names(found())).toContain('example-east/example-api');
    expect(names(found({ followed: [workload(api)] }))).not.toContain('example-east/example-api');
    expect(names(found({ workloads: [toV2(API, { tailoring: { namespace: 'apps', name: 'api' } })] }))).toEqual([]);
    const [skipped] = skippedV2;
    expect(found({ followed: [workload({ name: skipped.workload.name, namespace: skipped.workload.namespace, kind: skipped.workload.kind })] }).leftOut).toHaveLength(skippedV2.length - 1);
  });

  test('only the same one: another cluster, kind or component stays', () => {
    for (const other of [{ cluster: 'west' }, { kind: 'StatefulSet' }, { group: 'example.com' }, { component: 'worker' }, { namespace: 'other' }]) {
      expect(names(found({ followed: [workload({ ...api, ...other })] }))).toContain('example-east/example-api');
    }
  });

  test('keeps the totals of the scan, which are of all workloads', () => {
    expect(found({ followed: [workload(api)] }).reports[0].totals).toEqual(found().reports[0].totals);
    expect(scans()).toContain('Of every workload in a cluster, also those that Sartor follows');
  });

  test('says so when nothing is left', () => {
    expect(plain(list(found({ workloads: [] })))).toContain('Nothing is left to follow');
  });
});

describe('without a scan', () => {
  test('explains how to turn discovery on', () => {
    const t = missing([{ cluster: CLUSTER, state: 'off' }]);
    for (const part of ['Discovery is off', '--auto-discover ', '--auto-discover-cluster', 'prometheus.clusterLabel', 'metricsSource.clickhouse.clusterAttribute']) expect(t).toContain(part);
    expect(missing([{ cluster: CLUSTER, state: 'off' }], 'started without --auto-discover')).toContain('started without --auto-discover');
  });

  test('a running first scan is not an error, a failed one is', () => {
    expect(missing([{ cluster: CLUSTER, state: 'pending' }])).toContain('The first scan of example-east is running');
    const failed = missing([{ cluster: CLUSTER, state: 'failed', message: 'connection refused.', failedAt: '2026-12-29T00:08:14Z' }]);
    expect(failed).toContain('There is no report for example-east connection refused. This was about 2 hours ago.');
    expect(failed).not.toContain('is running');
  });

  test('names a cluster without a scan next to one with a report, and a state of a newer server', () => {
    const t = missing([scan(), { cluster: 'west', state: 'off' }, { cluster: 'north', state: 'resting' as never }]);
    expect(t).toContain('Discovery is off for west');
    const agents = missing([scan(), { cluster: 'west', state: 'off', message: 'Only clusters with an agent are scanned' }, { cluster: 'south', state: 'off', message: 'Only clusters with an agent are scanned' }]);
    expect(agents).toContain('Discovery is off for west and south');
    expect(agents).toContain('Only clusters with an agent are scanned.');
    expect(agents).not.toContain('--auto-discover');
    const chosen = missing([{ cluster: 'west', state: 'off', message: 'Only clusters with an agent are scanned' }]);
    expect(chosen).toContain('Only clusters with an agent are scanned.');
    expect(chosen).not.toContain('--auto-discover');
    expect(t).toContain('There is no report for north The server says: resting.');
    expect(missing([scan()])).toBe('');
  });
});

describe('the list', () => {
  test('the largest saving is first, and the address filters it', () => {
    const order = [...list().matchAll(/<p[^>]*title="(example-[^"]+)"/g)].map((m) => m[1]);
    expect(order[0]).toBe('example-api');
    expect(order).toHaveLength(data.workloads.length);
    const t = plain(list(found(), '/?namespace=data&search=example'));
    expect(t).toContain(`1 of ${data.workloads.length} workloads`);
    expect(t).toContain('example-legacy');
    expect(plain(list(found(), '/?search=nothing-like-it'))).toContain('No workload matches');
    expect(plain(list(found(), '/?show=lowConfidence'))).toContain('example-reports');
    expect(plain(list(found(), '/?show=untailored'))).toContain('example-api');
  });

  test('keeps the clusters apart when their currencies differ', () => {
    const west = scan({ cluster: 'west', pricing: { ...data.pricing, currency: 'EUR' } });
    const of = found({ scans: [scan(), west], workloads: [toV2(WORKER), toV2(API, { cluster: 'west', name: 'example-west' })] });
    const t = plain(list(of));
    expect(t.indexOf('example-worker')).toBeLessThan(t.indexOf('example-west'));
    expect(t).toContain('€');
  });

  test('keeps low confidence apart', () => {
    expect(plain(row('example-reports'))).toMatch(/Low 34 .*not counted/);
    expect(row('example-reports')).not.toMatch(/text-good[^>]*>[$−]/);
    expect(row('example-api')).toMatch(/text-good[^>]*>\$/);
    expect(plain(row('example-api'))).not.toContain('not counted');
  });

  test('never shows unknown signals as healthy', () => {
    expect(plain(row('example-legacy'))).toContain('OOM kills and throttling unknown');
    expect(plain(row('example-worker'))).toMatch(/2 OOM kills 41% throttled/);
  });

  test('shows how long jobs run instead of replicas', () => {
    const job: V1Workload = { ...API, kind: 'CronJob', name: 'example-report', replicas: 0 };
    const withJob = (podSecondsPerDay?: number) => found({ workloads: [toV2(API), toV2({ ...job, podSecondsPerDay })] });
    expect(plain(row('example-report', withJob(30000)))).toContain('8h 20m/day');
    expect(plain(row('example-report', withJob(0)))).toContain('0s/day');
    expect(plain(row('example-report', withJob()))).toContain('—');
    expect(plain(row('example-api', withJob(30000)))).not.toContain('/day');
    expect(plain(list(withJob(30000)))).toContain(RUNNING_TIME_NOTE);
    expect(plain(list())).not.toContain(RUNNING_TIME_NOTE);
  });

  test('shows thousands in parts', () => {
    const many = Array.from({ length: 3000 }, (_, i) => toV2(API, { name: `example-${i}` }));
    const markup = list(found({ workloads: many }));
    expect(markup.match(/Show details of/g)).toHaveLength(100);
    expect(plain(markup)).toContain('Show 100 more of 2,900');
  });
});

describe('the scans', () => {
  test('show net savings, prices and what the usage was compared with', () => {
    const t = scans();
    expect(t).toContain('about 2 hours ago');
    expect(t).toMatch(/Net savings a month .* \$49 /);
    expect(t).toMatch(/Low confidence, not counted .* \$15 in 1 /);
    expect(t).toContain('AWS on-demand list prices for eu-west-1');
    expect(t).toContain('Usage of the last 7 days from Atelier default, compared with the last 30 days.');
    expect(t).toContain('the bill only drops when the freed capacity is removed');
    expect(t).toContain('signals unknown for 1');
  });

  test('say so when no workload could be compared with a longer window', () => {
    expect(scans(found({ scans: [scan({ comparisonWindow: undefined })] }))).toContain('No workload could be compared with a longer window');
    expect(scans()).not.toContain('No workload could be compared');
  });

  test('without prices there are CPU and memory only', () => {
    const strip = (o: object) => ({ ...o, cost: undefined });
    const of = found({
      scans: [scan({ pricing: undefined, totals: { ...strip(data.totals), lowConfidence: strip(data.totals.lowConfidence) } as Schemas['ClusterDiscovery']['totals'] })],
      workloads: data.workloads.map((w) => toV2(w, { savings: { cpuCores: w.cpuCores, memoryGiB: w.memoryGiB, requestedCpuCores: w.requestedCpuCores, requestedMemoryGiB: w.requestedMemoryGiB } })),
    });
    const t = plain(list(of));
    expect(t).toContain('There are no prices');
    expect(t).toContain('0.40 cores, 1.0 GiB in 1');
    expect(t).not.toContain('Net savings');
    expect(t).not.toContain('$');
  });

  test('show the note of the prices', () => {
    expect(scans(found({ scans: [scan({ pricing: { ...data.pricing, note: 'memory has no price' } })] }))).toContain('memory has no price');
  });

  test('of several clusters are rows, never one sum', () => {
    const t = scans(found({ scans: [scan(), scan({ cluster: 'west' })] }));
    expect(t.match(/\$49/g)).toHaveLength(2);
    expect(t).not.toContain('$98');
  });

  test('that failed keep the report before and say when', () => {
    const t = scans(found({ scans: [scan({ failedAt: '2026-12-28T00:08:14Z', message: 'connection refused' })] }));
    expect(t).toContain('The scan of example-east needs a look');
    expect(t).toContain('The last scan failed 1 day ago: connection refused These are the numbers of the scan before it.');
    expect(t).toMatch(/\$49/);
  });
});

describe('what the scans left out', () => {
  const left = (workloads = found().leftOut, url?: string) => plain(html(<LeftOutList workloads={workloads} showCluster />, url));

  test('has the reason, first what a complete report would have', () => {
    expect(left()).toMatch(/example-old apps · Deployment · example-east Scaled to zero/);
    const of = [{ namespace: 'apps', kind: 'CronJob', name: 'a', reason: 'suspended' }, { namespace: 'apps', kind: 'Deployment', name: 'b', reason: 'timeout', message: 'It took too long.' }, { namespace: 'apps', kind: 'Pod', name: 'c', reason: 'somethingNew' }];
    const t = left(of);
    expect(t.indexOf('Not scanned in time It took too long.')).toBeLessThan(t.lastIndexOf('Suspended'));
    expect(t).toContain('somethingNew');
    expect(left(of, '/?reason=suspended')).toContain('1 of 3 workloads');
    expect(left(of, '/?search=zzz')).toContain('No workload matches');
    expect(left([])).toContain('The scans left nothing out');
  });
});

describe('reportWarnings', () => {
  test('a complete report has none', () => expect(reportWarnings(report())).toEqual([]));

  test('names an incomplete report, a newer format and the warnings of the server', () => {
    const skipped = [...data.skipped, { namespace: 'apps', kind: 'Deployment', name: 'example-slow', reason: 'timeout' }];
    const warnings = reportWarnings(report({ partial: true, skipped, schemaVersion: 2, warnings: ['This report is out of date'] }));
    expect(warnings[0]).toContain('not complete: 1 workload could not be analyzed');
    expect(warnings[1]).toContain('newer report format');
    expect(warnings[2]).toBe('This report is out of date');
    const slow = { workload: { cluster: CLUSTER, group: 'apps', namespace: 'apps', kind: 'Deployment', name: 'example-slow' }, reason: 'timeout' };
    expect(scans(found({ scans: [scan({ partial: true })], skipped: [...skippedV2, slow] }))).toContain('The totals only cover the rest');
  });
});

describe('discoveryRows', () => {
  const row = (workload: object) => discoveryRows(report({ workloads: [workload] }))[0];

  test('a low confidence keeps decreases out, never increases', () => {
    expect(row(REPORTS).notCounted).toBe('all');
    expect(row({ ...REPORTS, memoryGiB: -1 }).notCounted).toBe('decreases');
    expect(row({ ...WORKER, confidence: REPORTS.confidence }).notCounted).toBeUndefined();
    expect(row(API).notCounted).toBeUndefined();
  });

  test('a container without signals makes the workload unknown', () => {
    expect(row({ ...API, signals: [API.signals![0]] }).sizing?.unknown).toBeDefined();
    expect(row(API).sizing?.unknown).toBeUndefined();
  });

  test('filters by view and by name', () => {
    const rows = discoveryRows(report());
    const names = (...args: [Parameters<typeof filterRows>[1], string?]) => filterRows(rows, args[0], args[1] ?? '').map((r) => r.workload.name);
    expect(names('under')).toEqual([WORKER.name]);
    expect(names('lowConfidence')).toEqual([REPORTS.name]);
    expect(names('signalsUnknown')).toEqual([LEGACY.name]);
    expect(names('all', ' DATA/ ')).toEqual([LEGACY.name]);
  });

  test('compares the values of a pod', () => {
    const [app] = containerSizes(row(API).workload);
    expect(app.values.map((v) => [v.label, v.current, v.recommended])).toEqual([
      ['CPU request', '1000m', '510m'],
      ['Memory request', '1Gi', '1Gi'],
      ['Memory limit', '2Gi', '1Gi'],
    ]);
  });
});
