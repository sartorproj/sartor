import { Boxes } from 'lucide-react';
import type { Area } from '@/areas/types';
import { pullRequestAttention, workloadAttention } from './attention';

export const workloads: Area = {
  id: 'workloads',
  nav: {
    group: 'optimise',
    label: 'Workloads',
    icon: Boxes,
    to: '/workloads',
    words: ['tailorings', 'deployments', 'recommendations'],
    tabs: [
      { to: '/workloads', label: 'Followed' },
      { to: '/workloads/not-followed', label: 'Not followed yet', words: ['discovery', 'scan', 'gpu'] },
      { to: '/workloads/left-out', label: 'Left out', words: ['skipped', 'discovery'] },
    ],
  },
  routes: {
    '/workloads': () => import('./Followed'),
    '/workloads/not-followed': () => import('./NotFollowed'),
    '/workloads/left-out': () => import('./LeftOut'),
    '/clusters/:cluster/namespaces/:namespace/workloads/:kind/:name/:tab?': () => import('./Workload'),
    // Where only the Tailoring is known.
    '/clusters/:cluster/tailorings/:namespace/:name': () => import('../TailoringRedirect'),
    '/tailorings/:namespace/:name': () => import('../TailoringRedirect'),
  },
  redirects: { '/tailorings': '/workloads', '/discovery': '/workloads/not-followed' },
  attention: [workloadAttention, pullRequestAttention],
};
