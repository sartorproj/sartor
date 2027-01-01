import { describeAnalysis } from './analytics';
import { notReadyCause } from './api';
import { pluralCount, type Tone } from './format';
import { workloadSummary } from './v2/adapters';
import type { Schemas } from './v2/client';

/** The first thing to know about a workload, the most serious first. */
export type WorkloadStateId = 'memory' | 'failing' | 'notReady' | 'short' | 'conflict' | 'paused' | 'waiting' | 'fine';

export interface WorkloadState {
  id: WorkloadStateId;
  label: string;
  tone: Tone;
  /** Why, as a sentence or as the server said it. */
  why?: string;
}

/** The states that somebody should look at. */
export const ATTENTION_STATES: readonly WorkloadStateId[] = ['memory', 'failing', 'notReady', 'short', 'conflict'];

export const STATE_LABELS: Record<WorkloadStateId, string> = {
  memory: 'Runs out of memory',
  failing: "Can't be analyzed",
  notReady: 'Not ready',
  short: 'Requests too low',
  conflict: 'Autoscaler conflict',
  paused: 'Paused',
  waiting: 'Not analyzed yet',
  fine: 'Fine',
};

const TONES: Record<WorkloadStateId, Tone> = { memory: 'bad', failing: 'warn', notReady: 'warn', short: 'warn', conflict: 'warn', paused: 'neutral', waiting: 'info', fine: 'good' };

const state = (id: WorkloadStateId, why?: string): WorkloadState => ({ id, label: STATE_LABELS[id], tone: TONES[id], why });

const REASONS: Record<string, string> = {
  NoData: 'The metrics have no usage of it.',
  TargetNotFound: 'It is no longer in the cluster.',
};

/** A reason of the server in words; one that this UI doesn't know stays as it is. */
const reasonText = (reason: string | undefined) => (reason && Object.hasOwn(REASONS, reason) ? REASONS[reason] : reason && `Reason: ${reason}.`);

export function workloadState(w: Schemas['Workload']): WorkloadState {
  const kills = w.signals?.oomKills ?? 0;
  if (kills > 0) return state('memory', `Killed ${w.signals?.oomKillsAtLeast ? 'at least ' : ''}${pluralCount(kills, 'time')} for lack of memory in the analyzed time.`);
  const summary = workloadSummary(w);
  const analysis = describeAnalysis(summary);
  if (analysis.kind === 'failing') return state('failing', analysis.message ?? reasonText(analysis.reason));
  if (w.ready?.status === 'False') {
    const cause = notReadyCause(summary);
    return state('notReady', cause?.message ?? reasonText(cause?.reason));
  }
  if (w.provisioning === 'underProvisioned') return state('short', 'It uses more than it requests, or is throttled.');
  if (w.autoscalerConflicts > 0) return state('conflict', `The recommendation and its autoscaler get in each other's way in ${pluralCount(w.autoscalerConflicts, 'place')}.`);
  if (w.paused) return state('paused');
  if (analysis.kind === 'pending') return state('waiting');
  return state('fine', analysis.kind === 'warning' ? analysis.message : undefined);
}
