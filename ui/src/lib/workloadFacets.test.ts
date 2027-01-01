import { describe, expect, test } from 'bun:test';
import { EMPTY_FILTERS, type WorkloadFilters } from './workloadQuery';
import { attentionCounts, clusterBreakdown, matchesWorkloadFilters, savingsGroups, shortNames, workloadFacets } from './workloadFacets';
import { exampleRow, excludedRow, increaseRow } from './testFixtures';

const filters = (f: Partial<WorkloadFilters>): WorkloadFilters => ({ ...EMPTY_FILTERS, ...f });

const rows = [
  exampleRow({ tailoring: 'example-api', workloadName: 'example-api' }),
  exampleRow({ tailoring: 'example-db', workloadName: 'example-db', workloadKind: 'StatefulSet', autoscalerKinds: ['VPA'], cluster: 'example-cluster-b' }),
  increaseRow('example-batch', 1, 2, { workloadNamespace: 'example-jobs', autoscalerConflicts: 2, autoscalerKinds: ['HPA', 'VPA'] }),
  excludedRow({ workloadNamespace: 'example-jobs' }),
];

describe('matchesWorkloadFilters', () => {
  test('applies each filter like the server', () => {
    const names = (f: Partial<WorkloadFilters>) => rows.filter((r) => matchesWorkloadFilters(r, filters(f))).map((r) => r.tailoring);
    expect(names({})).toHaveLength(4);
    expect(names({ clusters: ['example-cluster-b'] })).toEqual(['example-db']);
    expect(names({ namespaces: ['example-jobs'] })).toEqual(['example-batch', 'example-worker']);
    expect(names({ kinds: ['statefulset'] })).toEqual(['example-db']);
    expect(names({ directions: ['under'] })).toEqual(['example-batch']);
    expect(names({ directions: ['over', 'under'] })).toEqual(['example-api', 'example-db', 'example-batch']);
    expect(names({ autoscalers: ['none'] })).toEqual([]);
    expect(names({ autoscalers: ['VPA'] })).toEqual(['example-db', 'example-batch', 'example-worker']);
    expect(names({ conflicts: true })).toEqual(['example-batch', 'example-worker']);
    expect(names({ included: false })).toEqual(['example-worker']);
    expect(names({ search: 'BATCH' })).toEqual(['example-batch']);
    expect(names({ directions: ['over'], clusters: ['example-cluster-a'] })).toEqual(['example-api']);
  });

  test('"none" matches workloads without autoscalers', () => {
    const plain = exampleRow({ autoscalerKinds: [] });
    expect(matchesWorkloadFilters(plain, filters({ autoscalers: ['none'] }))).toBe(true);
    expect(matchesWorkloadFilters(plain, filters({ autoscalers: ['HPA'] }))).toBe(false);
  });

  test('a target that can be converted', () => {
    const some = [exampleRow({ convertible: true }), exampleRow({ convertible: false }), exampleRow()];
    expect(some.map((r) => matchesWorkloadFilters(r, filters({ convertible: true })))).toEqual([true, false, false]);
    expect(some.map((r) => matchesWorkloadFilters(r, filters({ convertible: false })))).toEqual([false, true, true]);
    expect(workloadFacets(some, filters({ convertible: true })).convertible).toEqual({ yes: 1, no: 2 });
  });

  test('search matches the Tailoring or the workload name', () => {
    const row = exampleRow({ tailoring: 'example-tailoring', workloadName: 'example-target' });
    expect(matchesWorkloadFilters(row, filters({ search: 'tailoring' }))).toBe(true);
    expect(matchesWorkloadFilters(row, filters({ search: 'target' }))).toBe(true);
    expect(matchesWorkloadFilters(row, filters({ search: 'other' }))).toBe(false);
  });
});

describe('workloadFacets', () => {
  test('counts each value under every other filter', () => {
    const facets = workloadFacets(rows, filters({ clusters: ['example-cluster-a'] }));
    // The cluster facet ignores its own selection.
    expect(facets.clusters).toEqual([
      { value: 'example-cluster-a', count: 3 },
      { value: 'example-cluster-b', count: 1 },
    ]);
    expect(facets.kinds).toEqual([{ value: 'Deployment', count: 3 }]);
    expect(facets.directions).toEqual([
      { value: 'over', count: 1 },
      { value: 'under', count: 1 },
      { value: 'unchanged', count: 0 },
      { value: 'mixed', count: 0 },
    ]);
    expect(facets.autoscalers).toEqual([
      { value: 'HPA', count: 2 },
      { value: 'KEDA', count: 1 },
      { value: 'VPA', count: 2 },
      { value: 'none', count: 0 },
    ]);
    expect(facets.conflicts).toEqual({ yes: 2, no: 1 });
    expect(facets.included).toEqual({ yes: 2, no: 1 });
  });

  test('keeps a selected value that matches nothing', () => {
    const facets = workloadFacets(rows, filters({ namespaces: ['example-gone'], kinds: ['CronJob'] }));
    expect(facets.namespaces.find((n) => n.value === 'example-gone')).toEqual({ value: 'example-gone', count: 0 });
    expect(facets.kinds.find((k) => k.value === 'CronJob')).toEqual({ value: 'CronJob', count: 0 });
  });

  test('an empty scan has zero counts', () => {
    const facets = workloadFacets([], EMPTY_FILTERS);
    expect(facets.clusters).toEqual([]);
    expect(facets.directions.every((d) => d.count === 0)).toBe(true);
  });
});

describe('savingsGroups', () => {
  test('groups by cluster / namespace, largest change first, leaving out excluded rows', () => {
    const { level, groups } = savingsGroups(rows, EMPTY_FILTERS, 'cpu');
    expect(level).toBe('namespace');
    expect(groups.map((g) => [g.label, g.net])).toEqual([
      ['example-cluster-a / example-namespace', 1.5],
      ['example-cluster-b / example-namespace', 1.5],
      ['example-cluster-a / example-jobs', -1],
    ]);
    expect(groups[2]).toMatchObject({ cluster: 'example-cluster-a', namespace: 'example-jobs', conflicts: 1 });
  });

  test('drills down to workloads in one namespace', () => {
    const { level, groups } = savingsGroups(rows, filters({ clusters: ['example-cluster-a'], namespaces: ['example-namespace'] }), 'memory');
    expect(level).toBe('workload');
    expect(groups.map((g) => g.label)).toEqual(['example-api']);
    expect(groups[0]).toMatchObject({ row: { tailoring: 'example-api', namespace: 'example-namespace' } });
  });

  test('labels namespaces alone when there is one cluster', () => {
    const one = [exampleRow(), exampleRow({ tailoring: 'b', workloadNamespace: 'example-other' })];
    expect(savingsGroups(one, EMPTY_FILTERS, 'cpu').groups.map((g) => g.label).sort()).toEqual(['example-namespace', 'example-other']);
  });

  test('workloads with the same name are told apart', () => {
    const same = [exampleRow({ tailoring: 'a', workloadName: 'x' }), exampleRow({ tailoring: 'b', workloadName: 'x', workloadKind: 'StatefulSet' }), exampleRow({ tailoring: 'c', workloadName: 'x', workloadKind: 'StatefulSet' }), exampleRow({ tailoring: 'd', workloadName: 'y' })];
    expect(savingsGroups(same, EMPTY_FILTERS, 'cpu').groups.map((g) => g.label).sort()).toEqual(['x (Deployment)', 'x (StatefulSet) (b)', 'x (StatefulSet) (c)', 'y']);
  });

  test('ignores garbage amounts and rows without a change', () => {
    const garbage = exampleRow({ cpu: { ...exampleRow().cpu!, netCores: null, totalRequestedCores: null } });
    expect(savingsGroups([garbage], EMPTY_FILTERS, 'cpu').groups).toEqual([]);
    expect(savingsGroups([], EMPTY_FILTERS, 'cpu')).toEqual({ level: 'namespace', groups: [] });
  });
});

describe('clusterBreakdown', () => {
  test('sums included rows per cluster, ignoring the cluster filter', () => {
    const clusters = clusterBreakdown(rows, filters({ clusters: ['example-cluster-b'] }));
    expect(clusters.map((c) => c.cluster)).toEqual(['example-cluster-a', 'example-cluster-b']);
    expect(clusters[0]).toMatchObject({ requestedCores: 5, recommendedCores: 4.5, netCores: 0.5, workloads: 2 });
    expect(clusters[0].cpuChangePercent).toBeCloseTo(-10);
  });

  test('handles many clusters and a cluster with nothing requested', () => {
    const many = Array.from({ length: 14 }, (_, i) => exampleRow({ cluster: `example-cluster-${String(i).padStart(2, '0')}` }));
    many.push(exampleRow({ cluster: 'example-empty', cpu: { ...exampleRow().cpu!, totalRequestedCores: 0, netCores: 0 } }));
    const clusters = clusterBreakdown(many, EMPTY_FILTERS);
    expect(clusters).toHaveLength(15);
    expect(clusters.find((c) => c.cluster === 'example-empty')?.cpuChangePercent).toBeNull();
  });
});

describe('attentionCounts', () => {
  test('counts growing requests and conflicts in the filtered view', () => {
    expect(attentionCounts(rows, EMPTY_FILTERS)).toEqual({ under: 1, conflicts: 2 });
    expect(attentionCounts(rows, filters({ included: true }))).toEqual({ under: 1, conflicts: 1 });
  });
});

describe('shortNames', () => {
  const short = (...names: string[]) => [...shortNames(names).values()];

  test('leaves out the words that all names start with', () => {
    expect(short('example-cluster-1', 'example-cluster-2', 'example-cluster-long-name')).toEqual(['…1', '…2', '…long-name']);
  });
  test('cuts only after a separator', () => {
    expect(short('production', 'prototype')).toEqual(['production', 'prototype']);
    expect(short('eu-west1', 'eu-west2')).toEqual(['…west1', '…west2']);
  });
  test('keeps names that have nothing in common, a single name, and a name that the others start with', () => {
    expect(short('alpha', 'beta')).toEqual(['alpha', 'beta']);
    expect(short('example-cluster-1', 'example-cluster-1')).toEqual(['example-cluster-1']);
    expect(short('example-', 'example-1')).toEqual(['example-', 'example-1']);
    expect(short()).toEqual([]);
  });
});
