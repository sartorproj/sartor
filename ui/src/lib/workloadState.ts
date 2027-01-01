import { describeAnalysis } from './analytics';
import { notReadyCause } from './api';
import { pluralCount, type Tone } from './format';
import { serverText } from './serverText';
import { workloadSummary } from './v2/adapters';
import type { Schemas } from './v2/client';

/** The first thing to know about a workload, the most serious first. */
export type WorkloadStateId = 'memory' | 'gone' | 'failing' | 'notReady' | 'short' | 'conflict' | 'noPods' | 'paused' | 'waiting' | 'fine';

export interface WorkloadState {
  id: WorkloadStateId;
  label: string;
  tone: Tone;
  /** Why, as a sentence or as the server said it. */
  why?: string;
}

/**
 * The states that somebody should look at. A workload has one state, its most serious, so the counts of
 * these add up. Home, Workloads and Clusters all count this way, each workload once per cluster.
 */
export const ATTENTION_STATES: readonly WorkloadStateId[] = ['memory', 'gone', 'failing', 'notReady', 'short', 'conflict'];

export const STATE_LABELS: Record<WorkloadStateId, string> = {
  memory: 'Runs out of memory',
  gone: 'Not in the cluster',
  failing: "Can't be analyzed",
  notReady: 'Not ready',
  short: 'Requests too low',
  conflict: 'Autoscaler conflict',
  noPods: 'No pods',
  paused: 'Paused',
  waiting: 'Not analyzed yet',
  fine: 'Fine',
};

/** What is the case, after the name of one workload or after how many there are. */
export const ATTENTION_TEXT: Partial<Record<WorkloadStateId, { one: string; many: string }>> = {
  memory: { one: 'runs out of memory', many: 'run out of memory' },
  gone: { one: 'is no longer in the cluster', many: 'are no longer in the cluster' },
  failing: { one: "can't be analyzed", many: "can't be analyzed" },
  notReady: { one: "isn't ready", many: "aren't ready" },
  short: { one: 'requests too little', many: 'request too little' },
  conflict: { one: 'has an autoscaler conflict', many: 'have an autoscaler conflict' },
};

const TONES: Record<WorkloadStateId, Tone> = { memory: 'bad', gone: 'warn', failing: 'warn', notReady: 'warn', short: 'warn', conflict: 'warn', noPods: 'neutral', paused: 'neutral', waiting: 'info', fine: 'good' };

const state = (id: WorkloadStateId, why?: string): WorkloadState => ({ id, label: STATE_LABELS[id], tone: TONES[id], why });

const REASONS: Record<string, string> = {
  NoData: 'The metrics have no usage of it.',
};

/** A reason of the server in words; one that this UI doesn't know stays as it is. */
const reasonText = (reason: string | undefined) => (reason && Object.hasOwn(REASONS, reason) ? REASONS[reason] : reason && `Reason: ${reason}.`);

/** Why there is nothing to size, although that doesn't mean that the workload was deleted. */
const ABSENT: Record<string, { id: WorkloadStateId; why: string }> = {
  TargetHasNoPods: { id: 'noPods', why: 'It has no pods now, for example because it is scaled to zero.' },
  TargetNotReported: { id: 'failing', why: "The metrics don't have it. It was deleted, or kube-state-metrics doesn't report it." },
};

/** Whether the server found nothing to size when it last looked. The last recommendation is from before. */
export const isAbsent = (w: Pick<Schemas['Workload'], 'targetFound'>): boolean => w.targetFound === false;

/** The state of a workload that is absent, with why. Only the cluster itself can say that one is gone. */
export function absentState(w: Pick<Schemas['Workload'], 'ready'>): { id: WorkloadStateId; why: string } {
  const reason = w.ready?.reason ?? '';
  return Object.hasOwn(ABSENT, reason) ? ABSENT[reason] : { id: 'gone', why: "Sartor didn't find it when it last looked." };
}

export function workloadState(w: Schemas['Workload']): WorkloadState {
  // First, because what the last analysis found is no longer true.
  if (isAbsent(w)) {
    const { id, why } = absentState(w);
    return state(id, `${why} ${w.lastAnalysis ? 'The recommendation is from before and not counted in the savings.' : 'It was never analyzed.'}`);
  }
  const kills = w.signals?.oomKills ?? 0;
  if (kills > 0) return state('memory', `Killed ${w.signals?.oomKillsAtLeast ? 'at least ' : ''}${pluralCount(kills, 'time')} for lack of memory in the analyzed time.`);
  const summary = workloadSummary(w);
  const analysis = describeAnalysis(summary);
  if (analysis.kind === 'failing') return state('failing', (analysis.message && serverText(analysis.message).short) ?? reasonText(analysis.reason));
  if (w.ready?.status === 'False') {
    const cause = notReadyCause(summary);
    return state('notReady', (cause?.message && serverText(cause.message).short) ?? reasonText(cause?.reason));
  }
  if (w.provisioning === 'underProvisioned') return state('short', 'It uses more than it requests, or is throttled.');
  if (w.autoscalerConflicts > 0) return state('conflict', `The recommendation and its autoscaler get in each other's way in ${pluralCount(w.autoscalerConflicts, 'place')}.`);
  if (w.paused) return state('paused');
  if (analysis.kind === 'pending') return state('waiting');
  return state('fine', analysis.kind === 'warning' ? analysis.message : undefined);
}
