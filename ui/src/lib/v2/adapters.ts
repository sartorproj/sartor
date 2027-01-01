import {
  normalizeDiscoveryReport,
  normalizeTailoring,
  normalizeWorkloadRow,
  type AtelierSummary,
  type DiscoveryReport,
  type FitProfile,
  type Strategy,
  type Tailoring,
  type TailoringSummary,
  type WorkloadSavingsRow,
} from '../api';
import { workloadPath, type WorkloadRef } from '../paths';
import { isConvertible } from '../scalingTargets';
import type { Schemas } from './client';
import type { Settings } from './settings';

// Workloads without a Tailoring go by their own name.
const tailoringRef = (w: Schemas['Workload']) => w.tailoring ?? { namespace: w.namespace, name: w.name };

export const workloadRef = ({ cluster, namespace, group, kind, name, component }: WorkloadRef): WorkloadRef => ({ cluster, namespace, group, kind, name, component });

/** A workload as the Tailorings list shows it. */
export function workloadSummary(w: Schemas['Workload']): TailoringSummary {
  return {
    name: tailoringRef(w).name,
    namespace: tailoringRef(w).namespace,
    cluster: w.cluster,
    path: workloadPath(w),
    otherTailorings: w.otherTailorings,
    targetKind: w.kind,
    targetName: w.name,
    targetNamespace: w.namespace,
    targetComponent: w.component,
    fitProfile: w.fitProfile,
    strategy: w.strategy,
    managedBy: w.tailoring ? 'Tailoring' : 'Policy',
    paused: w.paused,
    targetFound: w.targetFound === true,
    lastAnalysis: w.lastAnalysis,
    containerCount: w.containers,
    readyCondition: w.ready?.status ?? '',
    notReadyReason: w.ready?.status === 'True' ? undefined : w.ready?.reason,
    notReadyMessage: w.ready?.status === 'True' ? undefined : w.ready?.message,
    prState: w.pullRequest?.state,
    prNumber: w.pullRequest?.number,
    prUrl: w.pullRequest?.url,
    gitProvider: w.pullRequest?.provider,
    gitOps: w.gitOps,
    analyzedCondition: w.analyzed?.status,
    analyzedReason: w.analyzed?.reason,
    analyzedMessage: w.analyzed?.message,
    nextAnalysisTime: w.nextAnalysis,
    consecutiveFailures: w.consecutiveFailures,
    autoscalerKinds: w.autoscalers,
    autoscalerConflicts: w.autoscalerConflicts,
    convertible: isConvertible(w.autoscaling),
    provisioning: w.provisioning,
    oomKills: w.signals?.oomKills,
    oomKillsAtLeast: w.signals?.oomKillsAtLeast,
    maxCpuThrottledPercent: w.signals?.maxCpuThrottledPercent,
    noCPULimit: w.signals?.noCpuLimit,
    signalsUnknown: w.signals?.incomplete,
    workloadPattern: w.profileFit?.pattern,
    recommendedStrategy: w.profileFit?.strategy,
    profileConfidence: w.profileFit?.confidence,
    profileMatchesActive: w.profileFit?.matchesActive,
    confidenceScore: w.confidence?.score,
    confidenceLevel: w.confidence?.level,
  };
}

/** A workload as the analytics count it. */
export function workloadRow(w: Schemas['Workload']): WorkloadSavingsRow {
  const row = normalizeWorkloadRow({
    ...w.savings,
    cluster: w.cluster,
    path: workloadPath(w),
    namespace: tailoringRef(w).namespace,
    tailoring: tailoringRef(w).name,
    workloadKind: w.kind,
    workloadName: w.component ? `${w.name}/${w.component}` : w.name,
    workloadNamespace: w.namespace,
    replicas: w.replicas,
    podSecondsPerDay: w.podSecondsPerDay,
    autoscalerKinds: w.autoscalers,
    autoscalerConflicts: w.autoscalerConflicts,
  });
  return { ...row, ref: workloadRef(w), convertible: isConvertible(w.autoscaling) };
}

const VERDICTS: Record<string, Schemas['ChangePhase']> = { Verified: 'verified', Regressed: 'regressed', Inconclusive: 'inconclusive' };

/** Older servers only say what became of the pull request, so the phase comes from that and what was seen after it. */
export function withPhase<T extends Schemas['Change']>(change: T): T {
  if ((change.phase as string | undefined) || !change.state) return change;
  const verdict = VERDICTS[change.verification?.phase ?? ''];
  const phase = change.state === 'open' ? 'opened' : change.state === 'closed' ? 'closed' : (verdict ?? (change.rolledOutAt ? 'rolledOut' : 'merged'));
  return { ...change, phase };
}

/** What to check before merging the open pull request. */
export const pullRequestWarning = ({ pullRequest }: Pick<Schemas['Workload'], 'pullRequest'>): string | undefined => pullRequest?.warning?.trim() || undefined;

/** The workload and its recommendation in the form of a Tailoring, which the detail page is made for. */
export function tailoringOf(w: Schemas['WorkloadDetail'], r: Schemas['Recommendation'], ownCluster?: string): Tailoring {
  const usage = new Map(r.usage?.map((u) => [u.name, u]));
  return normalizeTailoring({
    metadata: tailoringRef(w),
    spec: {
      target: { kind: w.kind, name: w.name, namespace: w.namespace, component: w.component, cluster: w.cluster === ownCluster ? undefined : w.cluster },
      fitProfileRef: { name: w.fitProfile, namespace: w.fitProfileNamespace !== w.namespace ? w.fitProfileNamespace : undefined },
      fitProfileMode: w.fitProfileMode,
      fitProfileMinConfidence: w.fitProfileMinConfidence,
      writeBack: w.writeBack,
      paused: w.paused,
    },
    status: {
      conditions: w.conditions,
      provisioning: w.provisioning,
      profileRecommendation: w.profileRecommendation,
      autoscalers: w.autoscalerDetails,
      scaling: w.scaling,
      gitOps: w.gitOps,
      gitProvider: w.pullRequest?.provider,
      prState: w.pullRequest?.state,
      prNumber: w.pullRequest?.number,
      prUrl: w.pullRequest?.url,
      branchName: w.pullRequest?.branch,
      prWarning: pullRequestWarning(w),
      lastAnalysis: r.analyzedAt && {
        timestamp: r.analyzedAt,
        analysisWindow: r.analysisWindow,
        containers: r.containers.map((c) => {
          const u = usage.get(c.name);
          return u ? { ...c, p95CPU: u.p95CPU, p99CPU: u.p99CPU, p95Memory: u.p95Memory, p99Memory: u.p99Memory } : c;
        }),
        replicas: w.replicas,
        podSecondsPerDay: w.podSecondsPerDay,
        runs: r.runs,
        signals: w.containerSignals,
        confidence: r.confidence || r.confidenceWindows ? { ...r.confidence, ...(r.confidenceWindows && { windows: r.confidenceWindows }) } : undefined,
        explanation: r.explanation,
      },
    },
  });
}

/** A change as in status.changes of a Tailoring, which changeHistory() reads. */
export function changeRecord(c: Schemas['Change']): Record<string, unknown> {
  return { ...c, prNumber: c.number, prUrl: c.url, mergeCommitSHA: c.mergeCommit };
}

/** The scan of a cluster with the workloads and skipped ones the API v2 sent, in the form the Discovery page is made for. */
export function discoveryReport(item: Schemas['ClusterDiscovery'], workloads: Schemas['DiscoveredWorkload'][] = [], skipped: Schemas['SkippedWorkload'][] = []): DiscoveryReport {
  const report = normalizeDiscoveryReport({
    generatedAt: item.generatedAt,
    cluster: item.cluster,
    window: item.window,
    comparisonWindow: item.comparisonWindow,
    partial: item.partial === true,
    metricsSource: item.metricsSource,
    totals: item.totals,
    coverage: item.coverage,
    pricing: item.pricing,
    warnings: item.warnings,
    gpu: item.gpu,
    workloads: workloads.map((w) => ({
      namespace: w.namespace,
      kind: w.kind,
      name: w.name,
      replicas: w.replicas,
      podSecondsPerDay: w.podSecondsPerDay,
      provisioning: w.provisioning,
      protected: w.protected,
      message: w.message ?? w.reason,
      notes: w.notes,
      containers: w.containers,
      signals: w.signals,
      confidence: w.confidence,
      ...w.savings,
    })),
    skipped: skipped.map((s) => ({ ...s.workload, reason: s.reason, message: s.message })),
  });
  return {
    ...report,
    failedAt: item.failedAt,
    workloads: report.workloads.map((w, i) => ({
      ...w,
      cluster: workloads[i]?.cluster ?? item.cluster,
      group: workloads[i]?.group,
      component: workloads[i]?.component,
      tailoringRef: workloads[i]?.tailoring,
    })),
    skipped: report.skipped.map((s, i) => ({ ...s, cluster: skipped[i]?.workload.cluster })),
  };
}

/** A Fit Profile as the pages are made for, which have the fields of the Kubernetes object. */
export function fitProfile(f: Schemas['FitProfile']): FitProfile {
  return {
    metadata: { name: f.name, namespace: f.namespace, creationTimestamp: f.createdAt, labels: f.labels },
    spec: {
      strategy: f.strategy,
      displayName: f.displayName,
      description: f.description,
      parameters: f.parameters as FitProfile['spec']['parameters'],
      priority: f.priority,
      labels: f.labels,
      safetyRailsOverride: f.safetyRails,
    },
    status: {
      strategyValid: f.validation?.strategyValid,
      parametersValid: f.validation?.parametersValid,
      validationMessage: f.validation?.message,
      usageCount: f.workloads,
      lastValidated: f.validation?.checkedAt,
    },
  };
}

/** A strategy as the YAML generator reads it. */
export function strategy(s: Schemas['Strategy']): Strategy {
  return { name: s.name, displayName: s.displayName, description: s.description, parametersSchema: s.parametersSchema, exampleParameters: s.exampleParameters };
}

/** The settings as the Atelier page reads them; the count comes from the workloads, which the settings do not name. */
export function atelierSummary(s: Settings, managedTailorings = 0): AtelierSummary {
  const prometheus = s.metricsSource.type === 'prometheus';
  return {
    name: s.name,
    metricsSource: s.metricsSource,
    prometheusUrl: prometheus ? s.metricsSource.url : '',
    prometheusConnected: prometheus ? s.metricsSource.connected : false,
    gitProviderType: s.gitProvider.type,
    gitProviderConnected: s.gitProvider.connected,
    gitProviderReason: s.gitProvider.reason,
    gitProviderMessage: s.gitProvider.message,
    argoCDEnabled: s.argoCD.enabled,
    argoCDConnected: s.argoCD.connected === true,
    fluxEnabled: s.flux.enabled,
    openCostEnabled: s.openCost.enabled,
    openCostConnected: s.openCost.connected === true,
    openCostUrl: s.openCost.url,
    managedTailorings,
    batchMode: false,
  };
}
