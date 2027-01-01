import { useMemo } from 'react';
import { useQuery } from '@tanstack/react-query';
import { discoveryRows, type DiscoveryRow } from '@/lib/discovery';
import type { DiscoveryReport, DiscoverySkipped } from '@/lib/api';
import { useSelectedClusters, useServer } from '@/lib/server';
import { discoveryReport } from '@/lib/v2/adapters';
import type { Schemas } from '@/lib/v2/client';
import { discoveredWorkloadsQuery, discoveryQuery, skippedWorkloadsQuery, workloadsQuery } from '@/lib/v2/queries';
import { identityOf } from './followedRows';

export interface Discovered {
  scans: Schemas['ClusterDiscovery'][];
  /** Of the clusters with a scan. Their totals are of all workloads, and their list only of those that Sartor doesn't follow. */
  reports: DiscoveryReport[];
  /** What the scans found and Sartor doesn't follow. */
  notFollowed: DiscoveryRow[];
  /** What the scans left out and Sartor doesn't follow either. */
  leftOut: DiscoverySkipped[];
}

/** A workload is in one of the lists only: what Sartor follows is never listed again. */
export function discovered(scans: Schemas['ClusterDiscovery'][], workloads: Schemas['DiscoveredWorkload'][], skipped: Schemas['SkippedWorkload'][], followed: Schemas['Workload'][]): Discovered {
  const known = new Set(followed.map(identityOf));
  const others = workloads.filter((w) => !w.tailoring && !known.has(identityOf(w)));
  const left = skipped.filter(({ workload }) => !known.has(identityOf(workload)));
  const ready = scans.filter((s) => s.state === 'ready');
  const reports = ready.map((scan) =>
    discoveryReport(
      scan,
      others.filter((w) => w.cluster === scan.cluster),
      skipped.filter((s) => s.workload.cluster === scan.cluster),
    ),
  );
  return { scans, reports, notFollowed: reports.flatMap((r) => discoveryRows(r)), leftOut: left.map(({ workload: { cluster, namespace, kind, name }, reason, message }) => ({ cluster, namespace, kind, name, reason, message })) };
}

/** What is in the clusters besides the followed workloads, as far as the scans know it. */
export function useDiscovered() {
  const [selected] = useSelectedClusters();
  const { info } = useServer();
  const followed = useQuery(workloadsQuery());
  // The list of the followed ones comes first; the rest only adds to it.
  const scans = useQuery({ ...discoveryQuery(selected), enabled: !followed.isPending });
  const ready = useMemo(() => scans.data?.items.filter((s) => s.state === 'ready').map((s) => s.cluster) ?? [], [scans.data]);
  const workloads = useQuery({ ...discoveredWorkloadsQuery(ready), enabled: ready.length > 0 });
  const skipped = useQuery({ ...skippedWorkloadsQuery(ready), enabled: ready.length > 0 });

  const known = followed.data?.items;
  const complete = ready.length === 0 || (workloads.data !== undefined && skipped.data !== undefined);
  const data = useMemo(
    () => (scans.data && known && complete ? discovered(scans.data.items, workloads.data?.items ?? [], skipped.data?.items ?? [], known) : undefined),
    [scans.data, workloads.data, skipped.data, known, complete],
  );
  const error = followed.error ?? scans.error ?? workloads.error ?? skipped.error;
  return {
    data,
    error,
    refetch: () => void Promise.all([followed, scans, workloads, skipped].filter((q) => q.error).map((q) => q.refetch())),
    updatedAt: Math.max(scans.dataUpdatedAt, scans.errorUpdatedAt),
    /** Why the server has no discovery; undefined when it has. */
    missing: info?.missing.find((f) => f.feature === 'discovery')?.reason,
    /** Not all could be read, so a list can miss some, or show one that Sartor follows. */
    truncated: { followed: followed.data?.truncated === true, workloads: workloads.data?.truncated ? workloads.data : undefined, skipped: skipped.data?.truncated ? skipped.data : undefined },
  };
}
