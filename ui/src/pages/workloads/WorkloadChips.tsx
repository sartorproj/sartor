import { useQuery } from '@tanstack/react-query';
import { useSearchParams } from 'react-router';
import { WorkloadChipBar } from '@/components/workloads/WorkloadChipBar';
import { inClusters, useSelectedClusters } from '@/lib/server';
import { workloadsQuery } from '@/lib/v2/queries';
import { matchingPlaces, parseFollowedView, placesOf, rowsOf } from './followedRows';
import { useDiscovered } from './useDiscovered';
import { useWorkloadBucket } from './useWorkloadBucket';

/** Chip and bucket bar with live counts for the workloads pages. */
export function WorkloadChips() {
  const bucket = useWorkloadBucket();
  const [params] = useSearchParams();
  const [selected] = useSelectedClusters();
  const followed = useQuery(workloadsQuery());
  const discovered = useDiscovered();
  const places = followed.data?.items.filter((w) => inClusters(selected, w.cluster));
  const view = parseFollowedView(params);
  const matching = places && matchingPlaces(placesOf(places), view);
  const rows = matching && rowsOf(matching);

  const followedCount =
    followed.data && (selected.length === 0 ? followed.data.total : followed.data.items.filter((w) => inClusters(selected, w.cluster)).length);
  const scanned = discovered.data && discovered.data.reports.length > 0;

  return (
    <WorkloadChipBar
      bucket={bucket}
      rows={bucket === 'followed' ? rows : undefined}
      followedCount={followedCount}
      notFollowedCount={scanned ? discovered.data!.notFollowed.length : undefined}
      leftOutCount={scanned ? discovered.data!.leftOut.length : undefined}
    />
  );
}