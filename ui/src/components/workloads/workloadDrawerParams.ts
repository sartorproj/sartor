import type { SetURLSearchParams } from 'react-router';
import { withParams } from '@/lib/params';

export function openWorkloadDrawer(key: string, setParams: SetURLSearchParams) {
  setParams((p) => withParams(p, { drawer: key }), { replace: true });
}