import { useLocation, useSearchParams } from 'react-router';
import { bucketFromLocation, type WorkloadBucket } from './workloadBuckets';

export function useWorkloadBucket(): WorkloadBucket {
  const { pathname } = useLocation();
  const [params] = useSearchParams();
  return bucketFromLocation(pathname, params);
}