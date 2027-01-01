import { Bell } from 'lucide-react';
import type { Area } from '@/areas/types';
import { needs } from '@/lib/features';
import { seesEverything } from '@/lib/rights';
import { alertsTimeline, changesTimeline, firingAlerts, kubernetesTimeline, promotionsTimeline } from './sources';

export const alerts: Area = {
  id: 'alerts',
  nav: {
    group: 'troubleshoot',
    label: 'Alerts',
    icon: Bell,
    to: '/alerts',
    words: ['incidents', 'firing', 'problems'],
    tabs: [
      { to: '/alerts', label: 'Alerts' },
      { to: '/incidents', label: 'Incidents', words: ['pagerduty', 'incident.io'], shown: ({ info }) => seesEverything(info) },
    ],
  },
  shown: needs('alerts'),
  routes: {
    '/alerts': () => import('./Alerts'),
    '/alerts/:alert': () => import('./AlertDetail'),
    // Not below /alerts, where it would be the id of an alert.
    '/incidents': () => import('./Incidents'),
  },
  attention: [firingAlerts],
  timeline: [alertsTimeline, changesTimeline, kubernetesTimeline, promotionsTimeline],
  workloadTabs: [
    {
      path: 'recorded',
      label: 'Recorded changes',
      shown: (server) => needs('clusterChanges')(server) || needs('promotions')(server),
      load: () => import('@/components/recorded/RecordedChanges'),
    },
  ],
};
