import type { WorkloadSavingsRow } from './api';

/**
 * Example workload rows for tests, shaped like the server's response. Only
 * placeholder names are used.
 */
export function exampleRow(overrides: Partial<WorkloadSavingsRow> = {}): WorkloadSavingsRow {
  return {
    cluster: 'example-cluster-a',
    path: '/clusters/example-cluster-a/namespaces/example-namespace/workloads/Deployment/example-app',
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
    autoscalerKinds: ['HPA'],
    autoscalerConflicts: 0,
    ...overrides,
  };
}

export function excludedRow(overrides: Partial<WorkloadSavingsRow> = {}): WorkloadSavingsRow {
  return exampleRow({
    tailoring: 'example-worker',
    workloadName: 'example-worker',
    included: false,
    excludedReason: 'noReplicas',
    replicas: null,
    direction: null,
    cpu: null,
    memory: null,
    autoscalerKinds: ['KEDA', 'VPA'],
    autoscalerConflicts: 1,
    ...overrides,
  });
}

/** A job: requests of 1 core and 1 GiB per pod, halved, for the time its pods run. */
export function jobRow(podSecondsPerDay: number, overrides: Partial<WorkloadSavingsRow> = {}): WorkloadSavingsRow {
  const pods = podSecondsPerDay / 86400;
  const saved = pods / 2;
  return exampleRow({
    tailoring: 'example-report',
    workloadKind: 'CronJob',
    workloadName: 'example-report',
    replicas: null,
    podSecondsPerDay,
    cpu: { ...exampleRow().cpu!, totalRequestedCores: pods, totalRecommendedCores: saved, reclaimableCores: saved, netCores: saved },
    memory: { ...exampleRow().memory!, totalRequestedGiB: pods, totalRecommendedGiB: saved, reclaimableGiB: saved, netGiB: saved },
    autoscalerKinds: [],
    ...overrides,
  });
}

/** An increase: requests grow by `cores` cores and `gib` GiB over 2 replicas. */
export function increaseRow(name: string, cores: number, gib: number, overrides: Partial<WorkloadSavingsRow> = {}): WorkloadSavingsRow {
  return exampleRow({
    tailoring: name,
    workloadName: name,
    direction: 'under',
    replicas: 2,
    cpu: {
      currentPerPodCores: 1,
      recommendedPerPodCores: 1 + cores / 2,
      totalRequestedCores: 2,
      totalRecommendedCores: 2 + cores,
      reclaimableCores: 0,
      increaseCores: cores,
      netCores: -cores,
      netPercent: -(cores / 2) * 100,
    },
    memory: {
      currentPerPodGiB: 1,
      recommendedPerPodGiB: 1 + gib / 2,
      totalRequestedGiB: 2,
      totalRecommendedGiB: 2 + gib,
      reclaimableGiB: 0,
      increaseGiB: gib,
      netGiB: -gib,
      netPercent: -(gib / 2) * 100,
    },
    autoscalerKinds: [],
    ...overrides,
  });
}
