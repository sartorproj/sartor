import type { AttentionSource, TimelineSource } from '@/areas/types';
import { alertAttention } from '@/lib/alerts';
import { knows, needs, whyOff } from '@/lib/features';
import { alertEvents, CHANGE_TYPES, changeEvent, distinctPromotions, EVENT_TYPES, gapsBetween, promotionEvent, PROMOTIONS_LIMITED, unreadGap } from '@/lib/recorded';
import { seesAllNamespaces } from '@/lib/rights';
import { apiV2 } from '@/lib/v2/api';
import type { Schemas } from '@/lib/v2/client';

/** What other areas show of the alerts and of what was recorded: on Home, and on the timeline of a workload. */

export const firingAlerts: AttentionSource = {
  id: 'alerts',
  what: 'the alerts',
  shown: needs('alerts'),
  load: async (clusters) => {
    const firing = (severity: Schemas['AlertSeverity'][]) => apiV2.listAlerts({ clusters, state: ['firing'], severity }, undefined, 5);
    // Asked for separately, because the list has the newest first and not the worst.
    const [critical, others] = await Promise.all([firing(['critical']), firing(['warning', 'unknown'])]);
    return alertAttention({ items: [...critical.items, ...others.items], total: critical.total + others.total }, Date.now());
  },
};

const MAX_PAGES = 5;

/** The newest pages, and whether older ones are left. */
async function newestPages<T extends { nextPageToken?: string }>(load: (pageToken?: string) => Promise<T>): Promise<{ pages: T[]; cut: boolean }> {
  const pages: T[] = [];
  let token: string | undefined;
  do {
    const page = await load(token);
    pages.push(page);
    token = page.nextPageToken;
  } while (token && pages.length < MAX_PAGES);
  return { pages, cut: !!token };
}

const range = (from: number, to: number) => ({ since: new Date(from).toISOString(), before: new Date(to).toISOString() });

export const alertsTimeline: TimelineSource = {
  id: 'alerts',
  label: 'Alerts',
  shown: knows('alerts'),
  missing: whyOff('alerts'),
  load: async (workload, from, to) => {
    const { since, before } = range(from, to);
    const { pages, cut } = await newestPages((token) => apiV2.listAlertsOf(workload, since, before, token));
    const alerts = pages.flatMap((p) => p.items);
    return { events: alerts.flatMap(alertEvents), gaps: cut ? unreadGap(alerts.map((a) => Date.parse(a.openedAt)), from) : [] };
  },
};

const recorded = (id: string, label: string, types: Schemas['ClusterChangeType'][]): TimelineSource => ({
  id,
  label,
  shown: knows('clusterChanges'),
  missing: whyOff('clusterChanges'),
  load: async (workload, from, to) => {
    const { pages, cut } = await newestPages((token) => apiV2.listClusterChanges({ workload, ...range(from, to), types }, token));
    const changes = pages.flatMap((p) => p.items);
    return {
      events: changes.map(changeEvent),
      gaps: [...gapsBetween(pages[0].gaps, from, to, types), ...(cut ? unreadGap(changes.map((c) => Date.parse(c.at)), from) : [])],
    };
  },
});

export const changesTimeline = recorded('changes', 'Changes', CHANGE_TYPES);
export const kubernetesTimeline = recorded('kubernetes', 'Kubernetes', EVENT_TYPES);

export const promotionsTimeline: TimelineSource = {
  id: 'promotions',
  label: 'Promotions',
  shown: knows('promotions'),
  missing: whyOff('promotions'),
  load: async (workload, from, to) => {
    const { pages, cut } = await newestPages((token) => apiV2.listPromotions({ workload, ...range(from, to) }, token));
    const promotions = pages.flatMap((p) => p.items);
    if (promotions.length === 0 && !seesAllNamespaces(await apiV2.getServerInfo(), workload.cluster)) {
      return { events: [], gaps: [{ from, to, label: 'Not visible', reason: PROMOTIONS_LIMITED }] };
    }
    return { events: distinctPromotions(promotions).map(promotionEvent), gaps: cut ? unreadGap(promotions.map((p) => Date.parse(p.createdAt)), from) : [] };
  },
};
