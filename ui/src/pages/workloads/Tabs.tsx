import { useQuery } from '@tanstack/react-query';
import { PageTabs } from '@/components/Page';
import { withClusters } from '@/lib/paths';
import { inClusters, useSelectedClusters } from '@/lib/server';
import { workloadsQuery } from '@/lib/v2/queries';
import { useDiscovered } from './useDiscovered';

/** The three lists with how many are in each. No workload is in two of them. */
export function WorkloadTabs() {
  const [selected] = useSelectedClusters();
  const { data: followed } = useQuery(workloadsQuery());
  const { data: others } = useDiscovered();
  const count = followed && (selected.length === 0 ? followed.total : followed.items.filter((w) => inClusters(selected, w.cluster)).length);
  const scanned = others && others.reports.length > 0;
  return (
    <PageTabs
      label="Workloads"
      tabs={[
        { to: withClusters('/workloads', selected), label: 'Followed', count, end: true },
        { to: withClusters('/workloads/not-followed', selected), label: 'Not followed yet', count: scanned ? others.notFollowed.length : undefined },
        { to: withClusters('/workloads/left-out', selected), label: 'Left out', count: scanned ? others.leftOut.length : undefined },
      ]}
    />
  );
}

