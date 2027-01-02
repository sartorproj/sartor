import { Network } from 'lucide-react';
import type { Area } from '@/areas/types';
import { acceptsAgents } from '@/lib/access';
import { clusterAttention } from './attention';

export const clusters: Area = {
  id: 'clusters',
  nav: { group: 'manage', label: 'Clusters', icon: Network, to: '/clusters', words: ['agents'] },
  shown: ({ info, showClusters }) => !!info && (showClusters || (acceptsAgents(info) && !info.caller.clusters)),
  routes: {
    '/clusters': () => import('./Clusters'),
    '/clusters/:cluster': () => import('./ClusterDetail'),
    // Not below /clusters, where it would be a name.
    '/new-cluster': () => import('./ClusterRegistration').then((m) => ({ default: m.NewCluster })),
    '/clusters/:cluster/bootstrap-token': () => import('./ClusterRegistration').then((m) => ({ default: m.NewBootstrapToken })),
  },
  attention: [clusterAttention],
};
