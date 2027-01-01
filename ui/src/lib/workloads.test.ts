import { describe, expect, test } from 'bun:test';
import { normalizeAutoscalerKinds, normalizeWorkloadRow } from './api';

// The example rows of the server's API reference.
const included = {
  cluster: 'example-cluster',
  namespace: 'example-namespace',
  tailoring: 'example-app',
  workloadKind: 'Deployment',
  workloadName: 'example-app',
  workloadNamespace: 'example-namespace',
  included: true,
  excludedReason: null,
  replicas: 3,
  direction: 'over',
  cpu: {
    currentPerPodCores: 1,
    recommendedPerPodCores: 0.5,
    totalRequestedCores: 3,
    totalRecommendedCores: 1.5,
    reclaimableCores: 1.5,
    increaseCores: 0,
    netCores: 1.5,
    netPercent: 50,
  },
  memory: {
    currentPerPodGiB: 1,
    recommendedPerPodGiB: 0.5,
    totalRequestedGiB: 3,
    totalRecommendedGiB: 1.5,
    reclaimableGiB: 1.5,
    increaseGiB: 0,
    netGiB: 1.5,
    netPercent: 50,
  },
  cost: { reclaimablePerHour: 0.0675, increasePerHour: 0, netPerHour: 0.0675, reclaimablePerMonth: 49.275, increasePerMonth: 0, netPerMonth: 49.275 },
  autoscalerKinds: ['HPA'],
  autoscalerConflicts: 0,
};
const excluded = {
  cluster: 'example-cluster',
  namespace: 'example-namespace',
  tailoring: 'example-worker',
  workloadKind: 'Deployment',
  workloadName: 'example-worker',
  workloadNamespace: 'example-namespace',
  included: false,
  excludedReason: 'noReplicas',
  replicas: null,
  direction: null,
  cpu: null,
  memory: null,
  autoscalerKinds: ['KEDA', 'VPA'],
  autoscalerConflicts: 1,
};

describe('normalizeWorkloadRow', () => {
  test('keeps an included row as the server sent it', () => {
    expect(normalizeWorkloadRow(included)).toEqual(included as never);
  });

  test('keeps an excluded row with null cpu, memory, replicas and direction', () => {
    expect(normalizeWorkloadRow(excluded)).toEqual(excluded as never);
  });

  test('replaces garbage in every field with empty values', () => {
    const row = normalizeWorkloadRow({
      cluster: { a: 1 },
      namespace: 42,
      tailoring: ['x'],
      workloadKind: null,
      workloadName: '   ',
      workloadNamespace: true,
      included: 'true',
      excludedReason: { reason: 'x' },
      replicas: -4,
      direction: 'sideways',
      cpu: { currentPerPodCores: 'abc', netCores: Infinity, netPercent: '12.5', totalRequestedCores: {} },
      memory: 'lots',
      cost: [1, 2],
      autoscalerKinds: 'HPA',
      autoscalerConflicts: 'many',
    });
    expect(row).toEqual({
      cluster: '',
      namespace: '',
      tailoring: '',
      workloadKind: '',
      workloadName: '',
      workloadNamespace: '',
      included: false,
      excludedReason: null,
      replicas: null,
      direction: null,
      cpu: {
        currentPerPodCores: null,
        recommendedPerPodCores: null,
        totalRequestedCores: null,
        totalRecommendedCores: null,
        reclaimableCores: null,
        increaseCores: null,
        netCores: null,
        netPercent: 12.5,
      },
      memory: null,
      autoscalerKinds: [],
      autoscalerConflicts: 0,
    });
  });

  test.each([[null], [undefined], ['x'], [7], [[]]])('a row that is %p becomes an empty excluded row', (raw) => {
    const row = normalizeWorkloadRow(raw);
    expect(row.included).toBe(false);
    expect(row.cpu).toBeNull();
    expect(JSON.stringify(row)).not.toMatch(/NaN|Infinity|\[object/);
  });

  test('rounds replicas and keeps very large and very small numbers', () => {
    const row = normalizeWorkloadRow({ ...included, replicas: 2.6, cpu: { ...included.cpu, netCores: 1e300, currentPerPodCores: 1e-9 } });
    expect(row.replicas).toBe(3);
    expect(row.cpu?.netCores).toBe(1e300);
    expect(row.cpu?.currentPerPodCores).toBe(1e-9);
  });
});

describe('normalizeAutoscalerKinds', () => {
  test('orders known kinds like the server, canonicalizes case and drops duplicates and garbage', () => {
    expect(normalizeAutoscalerKinds(['vpa', 'Custom', 'HPA', 'hpa', 3, null, { k: 1 }, '', 'keda'])).toEqual(['HPA', 'KEDA', 'VPA', 'Custom']);
    expect(normalizeAutoscalerKinds('HPA')).toEqual([]);
  });
});

