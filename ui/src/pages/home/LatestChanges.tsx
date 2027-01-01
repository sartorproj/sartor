import { useInfiniteQuery } from '@tanstack/react-query';
import { Link } from 'react-router';
import { ApiProblem } from '@/components/ApiProblem';
import { PhasePill } from '@/components/changes/PhasePill';
import { Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import type { Tailoring } from '@/lib/api';
import { isInCluster } from '@/lib/applying';
import { changeHistory } from '@/lib/changeHistory';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';
import { changeRecord } from '@/lib/v2/adapters';
import type { Schemas } from '@/lib/v2/client';
import { allChangesQuery } from '@/lib/v2/queries';

const SHOWN = 5;

/** "10:31" today, and the day before that. */
function when(time: string, now: number): string {
  const date = new Date(time);
  return date.toDateString() === new Date(now).toDateString()
    ? date.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' })
    : date.toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
}

function ChangeRow({ change, now }: { change: Schemas['Change']; now: number }) {
  const { showClusters } = useServer();
  const [selected] = useSelectedClusters();
  const [view] = changeHistory({ status: { changes: [changeRecord(change)] } } as unknown as Pick<Tailoring, 'status'>);
  const { workload } = change;
  return (
    <li className="relative flex items-start gap-3 border-t border-border px-4 py-2.5 hover:bg-accent/50">
      <time dateTime={change.createdAt} title={new Date(change.createdAt).toLocaleString()} className="w-14 shrink-0 pt-0.5 font-mono text-xs text-muted-foreground">
        {when(change.createdAt, now)}
      </time>
      <div className="min-w-0 flex-1">
        <Link to={withClusters(`/changes/${encodeURIComponent(change.id)}`, selected)} className="font-medium after:absolute after:inset-0 focus-visible:outline-none focus-visible:after:outline-2 focus-visible:after:-outline-offset-2 focus-visible:after:outline-ring [overflow-wrap:anywhere]">
          {workload.name}
        </Link>
        <p className="text-13 text-muted-foreground [overflow-wrap:anywhere]">
          {[showClusters && workload.cluster, workload.namespace].filter(Boolean).join(', ')} · {view.title}
        </p>
        {view.total && <p className="text-13 text-muted-foreground">{view.total}</p>}
      </div>
      <PhasePill phase={change.phase} inCluster={isInCluster(change)} />
    </li>
  );
}

export function LatestChanges() {
  const [selected] = useSelectedClusters();
  const { data, error, refetch, dataUpdatedAt } = useInfiniteQuery(allChangesQuery({ clusters: selected }));
  const changes = data?.pages[0].items.slice(0, SHOWN);
  return (
    <Panel
      title="Latest changes"
      flush
      note={
        <Link to={withClusters('/changes', selected)} className="text-primary hover:underline">
          All changes
        </Link>
      }
    >
      {changes ? (
        changes.length > 0 ? (
          <ul>
            {changes.map((change) => (
              <ChangeRow key={change.id} change={change} now={dataUpdatedAt} />
            ))}
          </ul>
        ) : (
          <State kind="empty" title="No changes yet">
            When Sartor writes a recommendation to Git, or an agent applies one, it is here.
          </State>
        )
      ) : error ? (
        <div className="p-4">
          <ApiProblem error={error} what="the changes" onRetry={refetch} />
        </div>
      ) : (
        <Loading what="the changes" />
      )}
    </Panel>
  );
}
