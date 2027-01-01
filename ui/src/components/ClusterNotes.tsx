import { formatDistanceStrict } from 'date-fns';
import { useQuery } from '@tanstack/react-query';
import { Link } from 'react-router';
import { agentState, isAway } from '@/lib/agent';
import { formatCount } from '@/lib/format';
import { inClusters, useServer } from '@/lib/server';
import { clustersQuery } from '@/lib/v2/queries';
import { Banner } from './Banner';

const SHOWN = 3;

/** What makes the numbers of these clusters incomplete or old; no clusters means all. */
export function ClusterNotes({ clusters: selected }: { clusters: string[] }) {
  const { clusters, agentsUnavailable } = useServer();
  const { dataUpdatedAt: now } = useQuery(clustersQuery());
  if (clusters.length === 0) return null;
  const unknown = selected.filter((name) => !clusters.some((c) => c.name === name));
  const away = clusters.filter((c) => inClusters(selected, c.name) && isAway(c.agent));
  return (
    <>
      {unknown.length > 0 && (
        <Banner tone="warn">
          {agentsUnavailable
            ? `${unknown.join(', ')} can't be shown while the server can't use its database.`
            : `There is no cluster ${unknown.join(', ')}, or you may not see it.`}
        </Banner>
      )}
      {away.length > 0 && (
        <Banner tone="warn">
          {away.slice(0, SHOWN).map((c, i) => (
            <span key={c.name}>
              {i > 0 && ', '}
              {c.name} ({c.agent && agentState(c.agent).label.toLowerCase()}
              {c.agent?.lastSeenAt && `, last contact ${formatDistanceStrict(new Date(c.agent.lastSeenAt), now)} ago`})
            </span>
          ))}
          {away.length > SHOWN && ` and ${formatCount(away.length - SHOWN)} more`}: the numbers here include what the server last knew.{' '}
          <Link to="/clusters" className="underline underline-offset-2">
            Clusters
          </Link>
        </Banner>
      )}
    </>
  );
}
