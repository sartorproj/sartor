import { describe, expect, test } from 'bun:test';
import { normalizeDiscoveryReport, normalizeGPUReport, type GPUReport } from './api';
import { gpuEffect, gpuEfficiency, gpuLowConfidence, gpuNodeNotes, gpuRows, gpuSavings, gpuShare, gpuWarnings, tailoringGPUs, unassessedClusters } from './gpuReport';
import { gpuModelName } from './gpuModels';
import { DISCOVERY_REPORT_RESPONSE, GPU_REPORT, GPU_REPORT_PARTIAL, GPU_REPORT_WITHOUT_PRICES } from './serverContract.fixtures';

const read = (raw: object, changes: object = {}): GPUReport => normalizeGPUReport({ ...raw, ...changes })!;
const priced = read(GPU_REPORT);
const unpriced = read(GPU_REPORT_WITHOUT_PRICES);
const partial = read(GPU_REPORT_PARTIAL);
const row = (report: GPUReport, name: string) => gpuRows(report).find((r) => r.workload.name === name)!;

const CLUSTER = { name: '', machines: 'labels', warnings: [] };
const NODE = { name: 'gpu-1', model: 'NVIDIA A10G', gpus: 4, machine: 'g5.12xlarge', priceBasis: 'machineType', outcome: 'stays', blockedBy: [], notes: [] };
const STILL_NEEDED = { code: 'stillNeeded', message: 'Other pods still need a GPU there, and no cheaper machine was found for them.' };
const small = (changes: object = {}) => read({ clusters: [CLUSTER], warnings: [], savings: { amounts: [] }, efficiency: {}, nodes: [NODE], workloads: [], ...changes });

describe('normalizeGPUReport', () => {
  test('is undefined without GPUs, on older servers and for malformed values', () => {
    expect(normalizeDiscoveryReport(DISCOVERY_REPORT_RESPONSE.data).gpu).toBeUndefined();
    for (const raw of [undefined, null, '', 'gpu', 1, []]) expect(normalizeGPUReport(raw)).toBeUndefined();
  });

  test('takes an empty or incomplete block', () => {
    expect(read({})).toEqual({ clusters: [], warnings: [], amounts: [], gpuHoursPerMonth: 0, lowConfidenceGPUHoursPerMonth: 0, nodes: [], workloads: [] });
    const odd = read({ clusters: 'x', nodes: [null], workloads: [{ name: 'a', recommendation: null }], savings: null });
    expect(odd.nodes[0]).toMatchObject({ name: '', outcome: 'stays', gpus: 0 });
    expect(gpuRows(odd)[0]).toMatchObject({ saving: 'none', notCounted: false });
  });

  test('reads what a server sends', () => {
    expect(priced.amounts).toEqual([{ currency: 'USD', perMonth: 5506.8791, lowConfidencePerMonth: 987.6607999999997 }]);
    expect(priced.nodes[0]).toMatchObject({ name: 'gpu-2', cluster: 'east', target: { machine: 'g5.2xlarge', count: 1 }, perMonth: 3634.4583 });
    expect(priced.workloads.find((w) => w.name === 'notebook')?.recommendation.alternatives[0].kind).toBe('timeSlicing');
  });

  test('zero GPUs per pod means unknown', () => {
    expect(partial.workloads[0].gpusPerPod).toBeUndefined();
  });
});

describe('gpuSavings', () => {
  test('an amount needs a node that is removed or replaced', () => {
    expect(gpuSavings(priced)).toEqual({ state: 'amount', amounts: ['$5,507'], detail: 'once 2 nodes are removed and 1 node is replaced by a smaller type; unknown for 1 of 3 clusters' });
  });

  test('different currencies are not added up', () => {
    const report = small({
      savings: { amounts: [{ currency: 'USD', perMonth: 100, lowConfidencePerMonth: 0 }, { perMonth: 50, lowConfidencePerMonth: 5 }] },
      nodes: [{ ...NODE, outcome: 'freed', perMonth: 100, currency: 'USD' }],
    });
    expect(gpuSavings(report).amounts).toHaveLength(2);
    expect(gpuSavings(report).detail).toBe('once 1 node is removed');
    expect(gpuLowConfidence(report)).toHaveLength(1);
  });

  test('says that nodes without a price can go too', () => {
    const report = small({
      savings: { amounts: [{ currency: 'USD', perMonth: 100 }] },
      nodes: [{ ...NODE, outcome: 'freed', perMonth: 100, currency: 'USD' }, { ...NODE, name: 'gpu-2', priceBasis: undefined, outcome: 'freed' }],
    });
    expect(gpuSavings(report).detail).toBe('once 1 node is removed; 1 more without a price can be removed');
  });

  test('without prices it names the nodes, not an amount', () => {
    expect(gpuSavings(unpriced)).toEqual({ state: 'noPrice', amounts: [], detail: '2 nodes without a price can be removed; unknown for 1 of 3 clusters' });
  });

  test('is unknown when no cluster can be assessed', () => {
    expect(unassessedClusters(partial)).toEqual(['']);
    expect(gpuSavings(partial)).toMatchObject({ state: 'unknown', amounts: [] });
    for (const code of ['readFailed', 'noNodes', 'noRequests', 'mixedClusters', 'unmatchedGPUs']) {
      expect(gpuSavings(small({ clusters: [{ ...CLUSTER, warnings: [{ code, message: 'x' }] }] })).state).toBe('unknown');
    }
  });

  test('is unknown when a node could not be compared without its price', () => {
    const blockedBy = [STILL_NEEDED];
    expect(gpuSavings(small({ nodes: [{ ...NODE, priceBasis: undefined, blockedBy }] }))).toMatchObject({ state: 'unknown', detail: '1 node without a price could not be compared with smaller types' });
    expect(gpuSavings(small({ nodes: [{ ...NODE, blockedBy }] })).state).toBe('none');
  });

  test('is none when Sartor looked and found nothing, also with estimated machine types', () => {
    expect(gpuSavings(small())).toEqual({ state: 'none', amounts: [], detail: 'no node can be removed or replaced by a smaller one' });
    expect(gpuSavings(small({ clusters: [{ ...CLUSTER, warnings: [{ code: 'noNodeLabels', message: 'x' }] }] })).state).toBe('none');
  });

  test('none names the clusters it does not cover', () => {
    const clusters = [
      { ...CLUSTER, name: 'east' },
      { ...CLUSTER, name: 'west', warnings: [{ code: 'noNodes', message: 'x' }] },
    ];
    expect(gpuSavings(small({ clusters })).detail).toBe('unknown for 1 of 2 clusters');
  });
});

describe('gpuEfficiency', () => {
  test("GPU hours don't lower the bill", () => {
    expect(gpuEfficiency(priced)).toEqual({ state: 'hours', detail: "free on nodes that stay; this doesn't lower the bill; unknown for 1 workload" });
  });

  test('the hours of nodes that can go without a price are not said to stay', () => {
    expect(gpuEfficiency(unpriced).detail).toStartWith('free on nodes that stay or have no price; only removing a node lowers the bill');
  });

  test('unknown is not none', () => {
    expect(gpuEfficiency(partial)).toEqual({ state: 'unknown', detail: "the metrics don't tell how many GPUs a workload requests" });
    expect(gpuEfficiency(small()).state).toBe('none');
  });
});

describe('gpuRows', () => {
  test('savings of each kind', () => {
    const savings = (r: GPUReport) => Object.fromEntries(gpuRows(r).map((x) => [x.workload.name, x.saving]));
    expect(savings(priced)).toMatchObject({ embedder: 'money', 'old-model': 'money', ranker: 'none', notebook: 'none', detector: 'unknown', chat: 'none' });
    expect(savings(unpriced)).toMatchObject({ embedder: 'noPrice', demo: 'noPrice', detector: 'unknown', training: 'none', chat: 'none' });
  });

  test('low confidence is not counted', () => {
    expect(row(priced, 'batch-server').notCounted).toBe(true);
    expect(row(priced, 'embedder').notCounted).toBe(false);
    expect(gpuLowConfidence(priced)).toEqual(['$988']);
    expect(gpuLowConfidence(unpriced)).toEqual(['1,460 GPU hours']);
  });

  test('the effect names the nodes or says that the bill stays', () => {
    const effect = (r: GPUReport, name: string) => gpuEffect(row(r, name), r);
    expect(effect(priced, 'embedder')).toBe('$3,634 per month once node gpu-2 is replaced by 1 × g5.2xlarge.');
    // gpu-2 of the other cluster is replaced.
    expect(effect(priced, 'demo')).toBe('$885 per month once node gpu-2 is removed.');
    expect(effect(priced, 'ranker')).toBe("730 GPU hours a month become free on nodes that stay; this doesn't lower the bill.");
    expect(effect(unpriced, 'old-model')).toBe('730 GPU hours a month become free on nodes that stay or have no price; only removing a node lowers the bill.');
    expect(effect(partial, 'detector')).toStartWith('Savings are unknown');
    expect(effect(priced, 'chat')).toBeUndefined();
  });
});

test('a node without a price is not said to have no cheaper machine', () => {
  const note = (r: GPUReport) => gpuNodeNotes(r.nodes.find((n) => n.blockedBy.length > 0)!)[0];
  expect(note(priced)).toBe(STILL_NEEDED.message);
  expect(note(unpriced)).toBe("Other pods still need a GPU there. Without its price, it can't be compared with smaller types.");
});

test('warnings start with the cluster when there are several', () => {
  expect(gpuWarnings(priced).map((w) => w.title)).toEqual(['edge', 'edge', 'west']);
  expect(gpuWarnings(partial).map((w) => w.title)).toEqual(['', '']);
});

test('names and shares', () => {
  expect(['a100-80gb', 'NVIDIA A10G', 'Tesla T4', 'NVIDIA Tesla V100', 'constructor'].map(gpuModelName)).toEqual(['A100 80 GB', 'A10G', 'T4', 'V100', 'constructor']);
  expect([undefined, 0, 0.004, 0.126].map(gpuShare)).toEqual([undefined, '0%', '<1%', '13%']);
});

describe('tailoringGPUs', () => {
  const report = normalizeDiscoveryReport({ ...DISCOVERY_REPORT_RESPONSE.data, cluster: 'east', gpu: GPU_REPORT });
  const find = (target: object, r = report) => tailoringGPUs(r, { metadata: { name: 't', namespace: 'ml' }, spec: { target } } as unknown as Parameters<typeof tailoringGPUs>[1])?.workload.name;

  test('matches the workload in its cluster', () => {
    expect(find({ kind: 'Deployment', name: 'embedder' })).toBe('embedder');
    expect(find({ kind: 'Deployment', name: 'demo', cluster: 'west' })).toBe('demo');
    expect(find({ kind: 'Deployment', name: 'notebook', namespace: 'apps' })).toBe('notebook');
  });

  test('takes no other cluster, kind or namespace', () => {
    expect(find({ kind: 'Deployment', name: 'demo' })).toBeUndefined();
    expect(find({ kind: 'StatefulSet', name: 'embedder' })).toBeUndefined();
    expect(find({ kind: 'Deployment', name: 'notebook' })).toBeUndefined();
  });

  test('without a cluster label every workload is of the one cluster', () => {
    const one = normalizeDiscoveryReport({ ...DISCOVERY_REPORT_RESPONSE.data, gpu: GPU_REPORT_PARTIAL });
    expect(find({ kind: 'Deployment', name: 'detector', namespace: 'vision' }, one)).toBe('detector');
    expect(find({ kind: 'Deployment', name: 'embedder' }, normalizeDiscoveryReport(DISCOVERY_REPORT_RESPONSE.data))).toBeUndefined();
  });
});
