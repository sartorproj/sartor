import { useQuery } from '@tanstack/react-query';
import { mayReadNodes, nodeBlockersMissing } from './access';
import type { WorkloadRef } from './paths';
import { useServer } from './server';
import { workloadBlockersQuery } from './v2/queries';

/** What keeps nodes from being removed because of a workload, only asked where the server knows. */
export function useWorkloadBlockers(workload: WorkloadRef) {
  const { info } = useServer();
  return useQuery({ ...workloadBlockersQuery(workload), enabled: !!info && nodeBlockersMissing(info) === undefined && mayReadNodes(info) });
}
