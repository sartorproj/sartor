import { useQuery } from '@tanstack/react-query';
import { WorkloadSettings } from '@/components/detail/WorkloadSettings';
import { DeployedBy } from '@/components/GitOps';
import { Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { gitOpsView } from '@/lib/gitops';
import type { WorkloadRef } from '@/lib/paths';
import { isMissing, isUnavailable } from '@/lib/v2/client';
import { effectiveSettingsQuery } from '@/lib/v2/queries';
import type { WorkloadView } from './view';

/** What decides how the workload is sized, and whether and how that gets to it. */
export function SettingsTab({ workload, view }: { workload: WorkloadRef; view?: WorkloadView }) {
  const { isPending, error, data } = useQuery(effectiveSettingsQuery(workload));
  return (
    <>
      <WorkloadSettings workload={workload} part="writes" containers={view?.containers} signals={view?.signals} />
      {view && <DeployedBy view={gitOpsView(view.tailoring.status.gitOps)} />}
      {isPending && (
        <Panel flush>
          <Loading what="the settings" />
        </Panel>
      )}
      {!data && error && (isUnavailable(error) || isMissing(error)) && (
        <Panel flush>
          <State kind="outdated" title="This server doesn't tell the settings of a workload">
            It has no policies and no overrides. What the Tailoring says applies.
          </State>
        </Panel>
      )}
      <WorkloadSettings workload={workload} part="settings" />
    </>
  );
}
