import { useQuery } from '@tanstack/react-query';
import { comingWorkloads } from '@/lib/coming';
import { pluralCount } from '@/lib/format';
import { useServer } from '@/lib/server';
import { clustersQuery, policiesQuery, workloadsQuery } from '@/lib/v2/queries';
import { Banner } from './Banner';

/** Says that workloads are missing because the server adds those of a policy step by step. */
export function ComingWorkloads() {
  const { info } = useServer();
  const { data: policies } = useQuery({ ...policiesQuery(), enabled: info?.database === 'ready' });
  const { data: clusters, dataUpdatedAt: now } = useQuery(clustersQuery());
  const { data: scan } = useQuery(workloadsQuery());
  if (!policies || !clusters || !scan) return null;
  const coming = comingWorkloads(policies.items, clusters.items, scan.total, now);
  if (coming === 0) return null;
  const away = clusters.items.some(({ agent }) => agent && agent.state !== 'connected' && agent.state !== 'waiting');
  return (
    <Banner>
      Recommendations are still coming: policies select at least {pluralCount(coming, 'more workload')}. Sartor adds them step by step, so many at once can take a while.{away && ' Those in clusters whose agent is away follow once it is back.'} The numbers here grow until then.
    </Banner>
  );
}
