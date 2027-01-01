import { useQuery } from '@tanstack/react-query';
import { beyondOneChange, isAnalyzed } from '@/lib/effective';
import type { WorkloadRef } from '@/lib/paths';
import type { ContainerSignals } from '@/lib/provisioning';
import type { ContainerResources } from '@/lib/tailoringDetail';
import { isMissing, isUnavailable } from '@/lib/v2/client';
import { effectiveSettingsQuery } from '@/lib/v2/queries';
import { EffectiveSettingsCard } from './EffectiveSettingsCard';
import { OverrideCard } from './OverrideCard';
import { InlineNote } from './primitives';
import { errorMessage } from './usageQueries';
import { WritesCard } from './WritesCard';

/** Whether there are pull requests for the workload (`writes`), or what decides how it is sized (`settings`). */
export function WorkloadSettings({ workload, part, containers, signals }: { workload: WorkloadRef; part: 'writes' | 'settings'; containers?: ContainerResources[]; signals?: ContainerSignals[] }) {
  const { data, error } = useQuery(effectiveSettingsQuery(workload));
  if (!data) {
    // Older servers have no policies, so nothing is missing there.
    if (part === 'settings' || !error || isUnavailable(error) || isMissing(error)) return null;
    return <InlineNote>Could not load the settings of this workload: {errorMessage(error)}</InlineNote>;
  }
  if (part === 'writes') return <WritesCard settings={data} workload={workload} beyond={beyondOneChange(data.guardrails, containers ?? [], signals)} />;
  return (
    <>
      <OverrideCard key={JSON.stringify(workload)} workload={workload} hasTailoring={!!data.tailoring} analyzed={isAnalyzed(data.writes.blockedBy)} />
      <EffectiveSettingsCard settings={data} />
    </>
  );
}
