import { useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';
import { mayReadNodes, nodeBlockersMissing } from '@/lib/access';
import { clusterViews } from '@/lib/clusters';
import { useServer } from '@/lib/server';
import { clustersQuery, consolidationQuery, savingsQuery, workloadsQuery } from '@/lib/v2/queries';

const WAITING_MS = 5_000;

/** The clusters with what their workloads say about them. An agent that is expected is noticed soon. */
export function useClusterViews() {
  const { info } = useServer();
  const clusters = useQuery({
    ...clustersQuery(),
    refetchInterval: ({ state }) => (state.data?.items.some((c) => c.agent?.state === 'waiting') ? WAITING_MS : 60_000),
  });
  const savings = useQuery(savingsQuery());
  const scan = useQuery(workloadsQuery());
  const report = useQuery({ ...consolidationQuery(), enabled: !!info && nodeBlockersMissing(info) === undefined && mayReadNodes(info) }).data;
  const nodes = useMemo(() => new Map(report?.items.map((n) => [n.cluster, n])), [report]);
  const now = Math.max(scan.dataUpdatedAt, clusters.dataUpdatedAt);
  const views = useMemo(() => clusters.data && clusterViews(clusters.data.items, scan.data, now, savings.data, clusters.data.agentsUnavailable), [clusters.data, scan.data, savings.data, now]);
  return { clusters, savings, scan, nodes, now, views };
}
