import { changePhase } from '@/lib/changePhase';
import { Pill } from '../ops';

export function PhasePill({ phase, inCluster }: { phase: string; /** The agent applies it, without Git. */ inCluster?: boolean }) {
  const { label, tone, hint } = changePhase(phase, inCluster);
  return (
    <Pill tone={tone} title={hint}>
      {label}
    </Pill>
  );
}
