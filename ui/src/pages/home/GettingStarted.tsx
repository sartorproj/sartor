import { useQuery } from '@tanstack/react-query';
import { Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { useSelectedClusters } from '@/lib/server';
import { savingsQuery } from '@/lib/v2/queries';
import { NothingFollowed } from '../workloads/NothingFollowed';
import type { Missing } from './firstStart';
import { StartSteps } from './StepList';
import type { Start } from './useStart';

function FirstSteps({ missing, start, main }: { missing: Missing; start: Start; main: boolean }) {
  if (start.steps) return <StartSteps steps={start.steps} main={main} />;
  if (!start.failed) return <Loading what="what is set up" />;
  if (missing === 'workloads') return <NothingFollowed />;
  return (
    <Panel flush>
      <State kind="empty" title="No workload is analyzed yet">
        The first recommendations are here as soon as there is usage to analyze.
      </State>
    </Panel>
  );
}

/** On Home until the installation follows workloads and has data, whatever clusters are picked. */
export function GettingStarted({ missing, start, main }: { missing?: Missing; start: Start; /** Whether nothing above has the main button of the page. */ main: boolean }) {
  const [selected] = useSelectedClusters();
  const picked = useQuery(savingsQuery(selected));
  if (missing) return <FirstSteps missing={missing} start={start} main={main} />;
  return picked.data?.tailorings.total === 0 ? <NothingFollowed /> : null;
}
