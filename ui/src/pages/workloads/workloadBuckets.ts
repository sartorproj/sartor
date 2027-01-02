import { withClusters } from '@/lib/paths';

export type WorkloadBucket = 'followed' | 'not-followed' | 'left-out';

export const BUCKET_FROM_PATH: Record<string, WorkloadBucket> = {
  '/workloads': 'followed',
  '/workloads/not-followed': 'not-followed',
  '/workloads/left-out': 'left-out',
};

export function bucketFromLocation(pathname: string, params: URLSearchParams): WorkloadBucket {
  const fromQuery = params.get('bucket')?.trim();
  if (fromQuery === 'not-followed' || fromQuery === 'left-out' || fromQuery === 'followed') return fromQuery;
  return BUCKET_FROM_PATH[pathname] ?? 'followed';
}

/** Workloads list address for a bucket and the current cluster filter. */
export function workloadsHref(bucket: WorkloadBucket, selected: string[], chip?: string): string {
  const base = bucket === 'followed' ? '/workloads' : `/workloads/${bucket}`;
  const search = new URLSearchParams();
  if (bucket !== 'followed') search.set('bucket', bucket);
  if (chip) search.set('chip', chip);
  const qs = search.toString();
  return withClusters(qs ? `${base}?${qs}` : base, selected);
}