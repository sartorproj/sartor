import { describe, expect, test } from 'bun:test';
import { normalizeAmounts } from './api';
import { excludedRow, exampleRow, increaseRow } from './testFixtures';
import { scanOfRows } from './v2/testFixtures';
import { parseWorkloadViewState } from './workloadQuery';
import { sortRows, sumSavings, workloadReport } from './workloadReport';

const state = (query = '') => parseWorkloadViewState(new URLSearchParams(query)).state;
const rows = [exampleRow({ tailoring: 'a' }), increaseRow('b', 1, 1), excludedRow({ tailoring: 'c' })];

describe('sumSavings', () => {
  test('counts included rows only, and increases against the savings', () => {
    const { cpu } = sumSavings(rows);
    expect(cpu.reclaimableCores).toBe(1.5);
    expect(cpu.netCores).toBe(cpu.reclaimableCores - cpu.increaseCores);
    expect(cpu.netPercent).toBeCloseTo((100 * cpu.netCores) / cpu.totalRequestedCores!);
  });

  test('nothing to sum is zero without a percentage or a price', () => {
    const totals = sumSavings([]);
    expect(totals.cpu).toMatchObject({ netCores: 0, totalRequestedCores: 0 });
    expect(totals.cpu.netPercent).toBeUndefined();
    expect(totals.cost).toBeUndefined();
  });
});

test('rows without a value come last in both directions', () => {
  for (const order of ['asc', 'desc'] as const) expect(sortRows(rows, 'cpu.netCores', order).at(-1)?.tailoring).toBe('c');
  expect(sortRows(rows, 'cpu.netCores', 'desc')[0].tailoring).toBe('a');
  expect(sortRows([...rows].reverse(), 'tailoring', 'asc').map((r) => r.tailoring)).toEqual(['a', 'b', 'c']);
});

describe('workloadReport', () => {
  test('one page, with the totals of everything that matches', () => {
    const report = workloadReport(scanOfRows(rows), state('limit=1&offset=1'));
    expect(report.workloads).toHaveLength(1);
    expect(report).toMatchObject({ total: 3, available: 3, included: 2 });
    expect(report.totals.cpu.reclaimableCores).toBe(1.5);
  });

  test('filters change the totals', () => {
    const report = workloadReport(scanOfRows(rows), state('cluster=nowhere'));
    expect(report).toMatchObject({ total: 0, workloads: [] });
    expect(report.totals.cpu.netCores).toBe(0);
  });

  test('when not all could be read, the numbers are those of the server', () => {
    const totals = normalizeAmounts({ cpu: { netCores: 900 } });
    const report = workloadReport(scanOfRows(rows, { total: 20_000, truncated: true, totals }), state());
    expect(report).toMatchObject({ total: 20_000, available: 3, totals });
    expect(report.included).toBeUndefined();
  });
});
