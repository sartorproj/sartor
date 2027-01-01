import { Settings } from 'lucide-react';
import type { Area } from '@/areas/types';
import { connectionAttention } from './attention';

export const settings: Area = {
  id: 'settings',
  nav: {
    group: 'setup',
    label: 'Settings',
    icon: Settings,
    to: '/settings',
    words: ['atelier', 'configuration', 'connections', 'git', 'prometheus', 'argo cd', 'flux'],
    tabs: [
      { to: '/settings', label: 'Settings' },
      { to: '/generator', label: 'YAML generator', words: ['create', 'yaml'] },
    ],
  },
  routes: {
    '/settings': () => import('./Settings'),
    '/generator': () => import('./YAMLGenerator'),
  },
  redirects: { '/atelier': '/settings' },
  attention: [connectionAttention],
};
