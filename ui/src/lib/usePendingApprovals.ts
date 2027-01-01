import { useQuery } from '@tanstack/react-query';
import { isApprover, keepsApprovals } from './approval';
import { useServer } from './server';
import { pendingApprovalsQuery } from './v2/queries';

/** How many changes wait for an approval, for those who can give one. */
export function usePendingApprovals(): number {
  const { info, signIn } = useServer();
  const enabled = keepsApprovals(info, signIn) && isApprover(info);
  const { data } = useQuery({ ...pendingApprovalsQuery(), enabled });
  return (enabled && data?.total) || 0;
}
