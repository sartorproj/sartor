import { useQuery } from '@tanstack/react-query';
import { clusterNotes } from '@/lib/consolidation';
import { formatCount } from '@/lib/format';
import type { WorkloadRef } from '@/lib/paths';
import { useWorkloadBlockers } from '@/lib/useWorkloadBlockers';
import { isMissing, isUnavailable } from '@/lib/v2/client';
import { consolidationQuery } from '@/lib/v2/queries';
import { BlockerList } from '../nodes/BlockerParts';
import { Panel } from '../Page';
import { State } from '../State';
import { errorMessage } from './usageQueries';

/** What keeps nodes from being removed because of this workload. Without a blocker there is nothing to show. */
export function NodeBlockersCard({ workload }: { workload: WorkloadRef }) {
  const { data, error } = useWorkloadBlockers(workload);
  const items = data?.items ?? [];
  const { data: clusters, dataUpdatedAt } = useQuery({ ...consolidationQuery([workload.cluster]), enabled: items.length > 0 });
  if (!data) {
    if (!error || isUnavailable(error) || isMissing(error)) return null;
    return (
      <Panel flush>
        <State kind="away" title="What this workload does to its nodes can't be loaded">
          {errorMessage(error)}
        </State>
      </Panel>
    );
  }
  if (items.length === 0) return null;
  const old = clusterNotes(clusters?.items ?? [], dataUpdatedAt).find((n) => n.reportAge);
  return (
    <Panel id="node-blockers" title="Keeps nodes from being removed" flush>
      <p className="px-4 pb-3 text-13 text-muted-foreground">
        Fixing this can remove whole nodes. The amounts aren’t part of the savings of this workload.
        {old && ` This is from ${old.reportAge}. ${old.texts[0]}`}
      </p>
      <div className="border-t border-border">
        <BlockerList blockers={items} />
      </div>
      {data.total > items.length && <p className="px-4 pb-3 text-xs text-muted-foreground">And {formatCount(data.total - items.length)} more.</p>}
    </Panel>
  );
}
