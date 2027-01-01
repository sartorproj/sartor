import type { DiscoveryReport, GPUNode, GPURecommendation, GPUReport, GPUWorkload, Tailoring } from './api';
import { confidenceView, type ConfidenceView } from './confidence';
import { formatCount, pluralCount } from './format';
import { gpuModelName } from './gpuModels';
import { formatMoney } from './pricing';
import type { SummaryWarning } from './tailoringDetail';

/** With one of these, the server can't tell which nodes of the cluster could go. */
const NOT_ASSESSED = new Set(['readFailed', 'noNodes', 'noRequests', 'mixedClusters', 'unmatchedGPUs']);

/** The clusters whose savings are unknown, which is not the same as none. */
export const unassessedClusters = (report: GPUReport): string[] => report.clusters.filter((c) => c.warnings.some((w) => NOT_ASSESSED.has(w.code))).map((c) => c.name);

export interface GPUSavingsView {
  state: 'amount' | 'noPrice' | 'unknown' | 'none';
  /** Amounts of different currencies are not added up. */
  amounts: string[];
  /** What the amounts depend on, or why there are none. */
  detail: string;
}

/** Nodes that can go but have no price: the server counts their GPUs as GPU hours, not as savings. */
const unpricedFreedNodes = (report: GPUReport) => report.nodes.filter((n) => n.outcome === 'freed' && n.perMonth === undefined);

/** A node is only replaced by a cheaper one, which can't be looked for without its price. The server then says that it found none. */
export const notCompared = (node: GPUNode): boolean => node.outcome === 'stays' && node.priceBasis === undefined && node.blockedBy.some((b) => b.code === 'stillNeeded');

/** What GPU hours that become free are worth, in one cluster or in all. */
export const gpuHoursNote = (report: GPUReport, inCluster: (node: GPUNode) => boolean = () => true): string =>
  unpricedFreedNodes(report).some(inCluster) ? 'free on nodes that stay or have no price; only removing a node lowers the bill' : "free on nodes that stay; this doesn't lower the bill";

const be = (n: number) => (n === 1 ? 'is' : 'are');

export function gpuSavings(report: GPUReport): GPUSavingsView {
  const amounts = report.amounts.filter((a) => a.perMonth > 0).map((a) => formatMoney(a.perMonth, a.currency));
  const priced = report.nodes.filter((n) => n.perMonth !== undefined);
  const freed = priced.filter((n) => n.outcome === 'freed').length;
  const smaller = priced.length - freed;
  const unpricedFreed = unpricedFreedNodes(report).length;
  const uncompared = report.nodes.filter(notCompared).length;
  const total = report.clusters.length;
  const unassessed = unassessedClusters(report).length;
  const missing = unassessed > 0 ? [`unknown for ${formatCount(unassessed)} of ${pluralCount(total, 'cluster')}`] : [];

  if (amounts.length > 0) {
    const once = [freed > 0 && `${pluralCount(freed, 'node')} ${be(freed)} removed`, smaller > 0 && `${pluralCount(smaller, 'node')} ${be(smaller)} replaced by a smaller type`].filter(Boolean).join(' and ');
    const more = unpricedFreed > 0 ? [`${formatCount(unpricedFreed)} more without a price can be removed`] : [];
    return { state: 'amount', amounts, detail: [`once ${once}`, ...more, ...missing].join('; ') };
  }
  if (unpricedFreed > 0) {
    return { state: 'noPrice', amounts, detail: [`${pluralCount(unpricedFreed, 'node')} without a price can be removed`, ...missing].join('; ') };
  }
  if (unassessed === total) return { state: 'unknown', amounts, detail: "the metrics don't tell which nodes could be removed or replaced" };
  if (uncompared > 0) {
    return { state: 'unknown', amounts, detail: [`${pluralCount(uncompared, 'node')} without a price could not be compared with smaller types`, ...missing].join('; ') };
  }
  return { state: 'none', amounts, detail: unassessed > 0 ? missing[0] : 'no node can be removed or replaced by a smaller one' };
}

/** "730 GPU hours". */
export function formatGPUHours(hours: number): string {
  const text = hours > 0 && hours < 0.5 ? '<1' : formatCount(hours);
  return `${text} GPU hour${text === '1' ? '' : 's'}`;
}

export interface GPUEfficiencyView {
  state: 'hours' | 'unknown' | 'none';
  detail: string;
}

export function gpuEfficiency(report: GPUReport): GPUEfficiencyView {
  const unknown = gpuRows(report).filter((r) => r.hoursUnknown && !r.confidence?.held).length;
  const missing = unknown > 0 ? [`unknown for ${pluralCount(unknown, 'workload')}`] : [];
  if (report.gpuHoursPerMonth > 0) return { state: 'hours', detail: [gpuHoursNote(report), ...missing].join('; ') };
  if (unknown > 0) return { state: 'unknown', detail: `the metrics don't tell how many GPUs ${unknown === 1 ? 'a workload requests' : `${formatCount(unknown)} workloads request`}` };
  return { state: 'none', detail: 'no GPU becomes free on a node that stays' };
}

/** Savings and hours that only low-confidence recommendations would bring; empty without any. */
export function gpuLowConfidence(report: GPUReport): string[] {
  return [
    ...report.amounts.filter((a) => a.lowConfidencePerMonth > 0).map((a) => formatMoney(a.lowConfidencePerMonth, a.currency)),
    ...(report.lowConfidenceGPUHoursPerMonth > 0 ? [formatGPUHours(report.lowConfidenceGPUHoursPerMonth)] : []),
  ];
}

/** The server's warnings; those of one cluster start with its name when there are several. */
export function gpuWarnings(report: GPUReport): SummaryWarning[] {
  const several = report.clusters.length > 1;
  return [
    ...report.warnings.map((w, i) => ({ key: `all-${i}`, title: '', detail: w.message })),
    ...report.clusters.flatMap((c) =>
      c.warnings.map((w, i) => (several ? { key: `${c.name}-${i}`, title: c.name, detail: `: ${w.message}` } : { key: `${c.name}-${i}`, title: '', detail: w.message })),
    ),
  ];
}

export function gpuRecommendationLabel(r: GPURecommendation): string {
  switch (r.kind) {
    case 'idle':
      return 'Idle, remove the GPU';
    case 'mostlyIdle':
      return 'Mostly idle';
    case 'fewerGPUs':
      return `${formatCount(r.gpusPerPod)} per pod`;
    case 'smallerGPU':
      return r.model ? `Smaller GPU, ${gpuModelName(r.model)}` : 'Smaller GPU';
    case 'mig':
      return r.migProfile ? `MIG ${r.migProfile}` : 'MIG';
    case 'timeSlicing':
      return r.podsPerGPU ? `Time-slicing, ${formatCount(r.podsPerGPU)} pods per GPU` : 'Time-slicing';
    case 'neverRan':
      return 'Never ran';
    case 'notMeasured':
      return 'Not measured';
    case 'fits':
      return 'No change';
    default:
      return r.message || r.kind;
  }
}

/** undefined when the server doesn't score the recommendation. */
export const gpuConfidence = (r: GPURecommendation): ConfidenceView | undefined => confidenceView(r.confidence);

export interface GPURow {
  key: string;
  workload: GPUWorkload;
  confidence?: ConfidenceView;
  /** The low confidence keeps its amount and hours out of the totals. */
  notCounted: boolean;
  /**
   * money: what the bill is lower. unknown: the metrics can't tell. seeNodes: its nodes have no single price.
   * noPrice: GPUs become free, but a node of the cluster has no price, so that isn't a "none".
   */
  saving: 'money' | 'unknown' | 'seeNodes' | 'noPrice' | 'none';
  /** Something becomes free, but the metrics don't tell how many GPUs. */
  hoursUnknown: boolean;
}

const NO_CHANGE = new Set(['fits', 'notMeasured']);

export function gpuRows(report: GPUReport): GPURow[] {
  const unassessed = new Set(unassessedClusters(report));
  const unpriced = new Set([...unpricedFreedNodes(report), ...report.nodes.filter(notCompared)].map((n) => n.cluster));
  return report.workloads.map((workload) => {
    const confidence = gpuConfidence(workload.recommendation);
    const changes = !NO_CHANGE.has(workload.recommendation.kind);
    const saving = (): GPURow['saving'] => {
      if (workload.perMonth !== undefined) return 'money';
      if (workload.nodes.length > 0) return 'seeNodes';
      if (changes && unassessed.has(workload.cluster ?? '')) return 'unknown';
      return workload.gpuHoursPerMonth > 0 && unpriced.has(workload.cluster) ? 'noPrice' : 'none';
    };
    return {
      key: `${workload.cluster ?? ''}/${workload.kind}/${workload.namespace}/${workload.name}`,
      workload,
      confidence,
      notCounted: confidence?.held === true && (workload.perMonth !== undefined || workload.gpuHoursPerMonth > 0),
      saving: saving(),
      hoursUnknown: changes && workload.gpusPerPod === undefined && workload.gpuHoursPerMonth === 0 && workload.perMonth === undefined,
    };
  });
}

/** Nodes that go, get smaller, or stay although their workloads need less. */
export const changedNodes = (report: GPUReport): GPUNode[] => report.nodes.filter((n) => n.outcome !== 'stays' || n.blockedBy.length > 0);

/** Why a node stays, and what else there is to know about it. */
export const gpuNodeNotes = (node: GPUNode): string[] => [
  ...node.blockedBy.map((b) => (b.code === 'stillNeeded' && notCompared(node) ? "Other pods still need a GPU there. Without its price, it can't be compared with smaller types." : b.message)),
  ...node.notes,
];

export function gpuOutcome(node: GPUNode): string {
  if (node.target) return `Replace by ${formatCount(node.target.count)} × ${node.target.machine}`;
  return node.outcome === 'freed' ? 'Can be removed' : node.outcome === 'smaller' ? 'Replace by a smaller type' : 'Stays';
}

/** What has to happen before the bill is lower, or that it won't be; undefined when nothing becomes free. */
export function gpuEffect(row: GPURow, report: GPUReport): string | undefined {
  const { workload: w } = row;
  const steps = w.nodes.map((name) => {
    const node = report.nodes.find((n) => n.name === name && n.cluster === w.cluster);
    if (node?.target) return `${name} is replaced by ${formatCount(node.target.count)} × ${node.target.machine}`;
    return node?.outcome === 'freed' ? `${name} is removed` : `${name} is removed or replaced`;
  });
  const parts = [];
  if (w.perMonth !== undefined) parts.push(`${formatMoney(w.perMonth, w.currency)} per month once ${steps.length > 0 ? `node ${steps.join(' and ')}` : 'its nodes are removed or replaced'}.`);
  else if (row.saving === 'unknown') parts.push("Savings are unknown, because the metrics don't tell which nodes could be removed or replaced.");
  if (w.gpuHoursPerMonth > 0) parts.push(`${formatGPUHours(w.gpuHoursPerMonth)} a month become ${gpuHoursNote(report, (n) => n.cluster === w.cluster)}.`);
  return parts.length > 0 ? parts.join(' ') : undefined;
}

/** "0%", "<1%", "47%"; undefined when it was not measured. */
export function gpuShare(share: number | undefined): string | undefined {
  if (share === undefined) return undefined;
  return share > 0 && share < 0.01 ? '<1%' : `${Math.round(share * 100)}%`;
}

export const gpuBusy = ({ usage, recommendation }: GPUWorkload) => (recommendation.kind === 'notMeasured' ? undefined : gpuShare(usage?.busyShare));

export const gpuModels = (w: GPUWorkload): string | undefined => [...new Set(w.models.map(gpuModelName))].join(', ') || undefined;

/** The GPUs of the workload a Tailoring targets. */
export function tailoringGPUs(report: DiscoveryReport | undefined, tailoring: Pick<Tailoring, 'metadata' | 'spec'>): GPURow | undefined {
  if (!report?.gpu) return undefined;
  const { kind, name, namespace, cluster } = tailoring.spec.target;
  const wantedCluster = cluster || report.cluster;
  return gpuRows(report.gpu).find(
    ({ workload: w }) =>
      w.name === name &&
      w.namespace === (namespace || tailoring.metadata.namespace) &&
      w.kind.toLowerCase() === kind.toLowerCase() &&
      // Without a cluster label, the metrics are of one cluster.
      (w.cluster === undefined || w.cluster === wantedCluster),
  );
}
