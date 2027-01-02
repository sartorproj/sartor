import { Server } from 'lucide-react';
import type { Area } from '@/areas/types';
import { mayReadNodes, nodeBlockersMissing } from '@/lib/access';
import { drainingMissing } from '@/lib/draining';
import type { ServerState } from '@/lib/server';

const checksNodes = ({ info }: ServerState) => !!info && nodeBlockersMissing(info) === undefined && mayReadNodes(info);

export const nodes: Area = {
  id: 'nodes',
  nav: {
    group: 'optimise',
    label: 'Nodes',
    icon: Server,
    to: '/node-blockers',
    words: ['node blockers', 'karpenter', 'cluster autoscaler', 'consolidation', 'disruption budget', 'pdb'],
    tabs: [
      { to: '/node-blockers', label: 'Blockers', shown: checksNodes },
      { to: '/node-blockers/nodes', label: 'All nodes', words: ['node pools', 'machines'], shown: checksNodes },
      { to: '/node-blockers/emptying', label: 'Emptying', words: ['drain', 'cordon', 'evict', 'dry run'], shown: ({ info }) => !!info && mayReadNodes(info) && drainingMissing(info) === undefined },
    ],
  },
  shown: ({ info }) => !info || mayReadNodes(info),
  routes: {
    '/node-blockers': () => import('./Blockers'),
    '/node-blockers/nodes': () => import('./Nodes'),
    '/node-blockers/emptying': () => import('./Emptying'),
  },
};
