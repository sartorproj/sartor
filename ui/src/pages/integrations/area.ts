import { Plug } from 'lucide-react';
import type { Area, AttentionSource } from '@/areas/types';
import { needs } from '@/lib/features';
import { integrationAttention } from '@/lib/integrations';
import { seesEverything } from '@/lib/rights';
import { apiV2 } from '@/lib/v2/api';

const failedIntegrations: AttentionSource = {
  id: 'integrations',
  what: 'the integrations',
  shown: needs('integrations'),
  load: async () => integrationAttention((await apiV2.listIntegrations()).items),
};

export const integrations: Area = {
  id: 'integrations',
  nav: {
    group: 'setup',
    label: 'Integrations',
    icon: Plug,
    to: '/integrations',
    words: ['connections', 'slack', 'teams', 'alertmanager', 'grafana', 'kargo'],
    tabs: [
      { to: '/integrations', label: 'Connections' },
      { to: '/integrations/routes', label: 'Alert routes', words: ['messages', 'notifications', 'channels'], shown: (server) => needs('alertRoutes')(server) && seesEverything(server.info) },
    ],
  },
  shown: needs('integrations'),
  routes: {
    '/integrations': () => import('./Connections'),
    '/integrations/:integration': () => import('./IntegrationDetail'),
    '/integrations/routes': () => import('./AlertRoutes'),
    '/integrations/routes/:route': () => import('./AlertRouteEdit').then((m) => ({ default: m.EditAlertRoute })),
    // Not below the routes, where it would be a name.
    '/new-alert-route': () => import('./AlertRouteEdit').then((m) => ({ default: m.NewAlertRoute })),
  },
  attention: [failedIntegrations],
};
