import { Link } from 'react-router';
import { Button } from '@/components/ui/button';
import { mayRenewTokens } from '@/lib/access';
import type { ClusterProblem } from '@/lib/clusterProblems';
import { clusterPath, withClusters } from '@/lib/paths';
import { useServer } from '@/lib/server';

/** The one thing that helps with a problem of a cluster. On its own page there is no link to it. */
export function ClusterProblemAction({ cluster, problem, here = false, primary = false }: { cluster: string; problem: ClusterProblem; here?: boolean; primary?: boolean }) {
  const { info } = useServer();
  const [to, label] =
    problem.help === 'token' && mayRenewTokens(info, cluster)
      ? [`${clusterPath(cluster)}/bootstrap-token`, 'Get a new token']
      : problem.help === 'failing' || problem.help === 'gone'
        ? [withClusters(`/workloads?state=${problem.help}`, [cluster]), 'See the workloads']
        : [here ? undefined : clusterPath(cluster), 'See what helps'];
  if (!to) return null;
  return (
    <Button asChild variant={primary ? 'default' : 'outline'}>
      <Link to={to}>{label}</Link>
    </Button>
  );
}
