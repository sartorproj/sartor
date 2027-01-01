import { notReadyCause, tailoringAnalysisState, type TailoringSummary } from './api';

/** The parts of a query result the analytics views render from. */
export interface QueryView<T> {
  data?: T;
  error?: unknown;
  isLoading: boolean;
  refetch?: () => void;
}

const numberFormat = (maximumFractionDigits: number) =>
  new Intl.NumberFormat('en-US', { maximumFractionDigits, minimumFractionDigits: 0 });

export const NO_PERCENT = '—';

/** Formats a percentage, e.g. "-4.9%", "< 0.1%"; undefined (no total to relate to) becomes a dash. */
export function formatPercent(value: number | undefined): string {
  if (value === undefined || !Number.isFinite(value)) return NO_PERCENT;
  if (value === 0) return '0%';
  const abs = Math.abs(value);
  if (abs < 0.05) return value < 0 ? '> -0.1%' : '< 0.1%';
  return `${value < 0 ? '-' : ''}${numberFormat(1).format(abs)}%`;
}

/** part as a percentage of total, undefined when the total is not positive (as the server's netPercent). */
export function percentOf(part: number, total: number | undefined): number | undefined {
  if (total === undefined || !(total > 0) || !Number.isFinite(part)) return undefined;
  return (part / total) * 100;
}

export const UNNAMED_CLUSTER_LABEL = '(default)';

/** Display name for a cluster; the server reports "" when no cluster label is configured. */
export function clusterLabel(cluster: string): string {
  return cluster.trim() || UNNAMED_CLUSTER_LABEL;
}

/** Analyzed with one of these reasons means the analysis succeeded with a caveat. */
export const WARNING_REASONS = new Set(['FitProfileFallback', 'InvalidAnalysisWindow']);

export type AnalysisKind = 'analyzed' | 'warning' | 'failing' | 'pending';

export interface AnalysisDescription {
  kind: AnalysisKind;
  lastAnalysis?: Date;
  reason?: string;
  message?: string;
  consecutiveFailures: number;
  nextAnalysis?: { at: Date; overdue: boolean };
}

export const UNKNOWN_REASON = 'Unknown';

export function describeAnalysis(summary: TailoringSummary, now: Date = new Date()): AnalysisDescription {
  const state = tailoringAnalysisState(summary);
  const last = summary.lastAnalysis ? new Date(summary.lastAnalysis) : undefined;
  const lastAnalysis = last && !Number.isNaN(last.getTime()) ? last : undefined;
  // A failure before the analysis, such as a missing target, leaves the Analyzed condition as it was.
  const failedEarlier = state.status !== 'False' && state.consecutiveFailures > 0;
  let kind: AnalysisKind;
  if (state.status === 'False' || failedEarlier) kind = 'failing';
  else if (state.status === 'True' && state.reason && WARNING_REASONS.has(state.reason)) kind = 'warning';
  else if (state.status === 'True' || lastAnalysis) kind = 'analyzed';
  else kind = 'pending';
  const cause = kind === 'failing' ? notReadyCause(summary) : undefined;
  return {
    kind,
    lastAnalysis,
    reason: cause?.reason ?? (failedEarlier ? (summary.targetFound === false ? 'TargetNotFound' : UNKNOWN_REASON) : kind === 'failing' ? state.reason ?? UNKNOWN_REASON : state.reason),
    message: cause?.message ?? (failedEarlier ? 'The last analysis failed. Open the workload to see why.' : state.message),
    consecutiveFailures: state.consecutiveFailures,
    nextAnalysis: state.nextAnalysisTime
      ? { at: state.nextAnalysisTime, overdue: state.nextAnalysisTime.getTime() <= now.getTime() }
      : undefined,
  };
}

export interface ReasonCount {
  reason: string;
  count: number;
}

export interface AnalysisHealth {
  analyzed: number;
  /** Analyzed with a caveat, see WARNING_REASONS. */
  warning: number;
  pending: number;
  failing: number;
  /** Per reason, most common first. */
  warningByReason: ReasonCount[];
  failingByReason: ReasonCount[];
}

function byCount(reasons: Map<string, number>): ReasonCount[] {
  return [...reasons.entries()]
    .map(([reason, count]) => ({ reason, count }))
    .sort((a, b) => b.count - a.count || a.reason.localeCompare(b.reason));
}

export function analysisHealth(summaries: TailoringSummary[], now: Date = new Date()): AnalysisHealth {
  const health: AnalysisHealth = { analyzed: 0, warning: 0, pending: 0, failing: 0, warningByReason: [], failingByReason: [] };
  const failing = new Map<string, number>();
  const warning = new Map<string, number>();
  for (const summary of summaries) {
    const d = describeAnalysis(summary, now);
    health[d.kind] += 1;
    const reasons = d.kind === 'failing' ? failing : d.kind === 'warning' ? warning : undefined;
    if (reasons) {
      const reason = d.reason ?? UNKNOWN_REASON;
      reasons.set(reason, (reasons.get(reason) ?? 0) + 1);
    }
  }
  health.failingByReason = byCount(failing);
  health.warningByReason = byCount(warning);
  return health;
}
