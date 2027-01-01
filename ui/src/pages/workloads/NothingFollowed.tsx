import { Link } from 'react-router';
import { Panel } from '@/components/Page';
import { State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';
import { listed } from '@/lib/words';
import { FollowAction } from './FollowAction';
import { useFollowing } from './useFollowing';

/** The first step of a new installation. */
export function NothingFollowed() {
  const [selected] = useSelectedClusters();
  const { by, to } = useFollowing();
  return (
    <Panel flush>
      <State
        kind="empty"
        title={selected.length > 0 ? `Sartor follows no workload in ${listed(selected)}` : 'Sartor follows no workload yet'}
        action={
          <>
            <FollowAction />
            <Button asChild variant="outline">
              <Link to={withClusters('/workloads/not-followed', selected)}>See what is in the clusters</Link>
            </Button>
          </>
        }
      >
        {to
          ? `${by === 'policy' ? 'A policy says which workloads it follows. It then measures them' : 'A Tailoring names a workload that it follows. It then measures it'} and recommends requests, and writes to Git only where you allow it.`
          : 'Someone with an admin key can choose workloads with a policy.'}
      </State>
    </Panel>
  );
}
