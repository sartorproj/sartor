import { ShieldCheck } from 'lucide-react';
import type { Area } from '@/areas/types';

export const policies: Area = {
  id: 'policies',
  nav: {
    group: 'manage',
    label: 'Policies',
    icon: ShieldCheck,
    to: '/policies',
    words: ['rules', 'guardrails', 'limits'],
    tabs: [
      { to: '/policies', label: 'Policies' },
      { to: '/overrides', label: 'Overrides', words: ['exceptions', 'pause'] },
      { to: '/fitprofiles', label: 'Fit Profiles', words: ['strategies', 'profiles'] },
    ],
  },
  routes: {
    '/policies': () => import('./Policies'),
    // Not below /policies, where it would be a name.
    '/new-policy': () => import('./PolicyEdit').then((m) => ({ default: m.NewPolicy })),
    '/policies/:policy': () => import('./PolicyDetail'),
    '/policies/:policy/edit': () => import('./PolicyEdit').then((m) => ({ default: m.EditPolicy })),
    '/overrides': () => import('./Overrides'),
    '/fitprofiles': () => import('./FitProfiles'),
    '/clusters/:cluster/namespaces/:namespace/fit-profiles/:name': () => import('./FitProfileDetail'),
    '/fitprofiles/:namespace/:name': () => import('./FitProfileRedirect'),
  },
};
