import type { Tone } from './format';

/** Phases of a change after its merge, in the order they are offered as filters. */
const PHASES: Record<string, { label: string; tone: Tone }> = {
  Regressed: { label: 'Regressed', tone: 'bad' },
  Verified: { label: 'Verified', tone: 'good' },
  Observing: { label: 'Observing', tone: 'info' },
  AwaitingRollout: { label: 'Awaiting rollout', tone: 'neutral' },
  Inconclusive: { label: 'Inconclusive', tone: 'warn' },
};

export const PHASE_ORDER = Object.keys(PHASES);

/** Phases a newer server may add keep their name. */
export function phaseLabel(phase: string): { label: string; tone: Tone } {
  return Object.hasOwn(PHASES, phase) ? PHASES[phase] : { label: phase, tone: 'neutral' };
}
