import { PiggyBank } from 'lucide-react';
import type { Area } from '@/areas/types';
import { limitText } from '@/lib/access';

export const savings: Area = {
  id: 'savings',
  nav: {
    group: 'optimise',
    label: 'Savings',
    icon: PiggyBank,
    to: '/savings',
    words: ['analytics'],
    tabs: [
      { to: '/savings', label: 'Savings' },
      // OpenCost has the costs of all clusters together.
      { to: '/savings/costs', label: 'Costs', words: ['cost analysis', 'opencost', 'money'], shown: ({ info }) => limitText(info) === undefined },
    ],
  },
  routes: {
    '/savings': () => import('./Savings'),
    '/savings/costs': () => import('./Costs'),
  },
  redirects: { '/analytics': '/savings', '/costs': '/savings/costs' },
};
