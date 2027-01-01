import { isMissing, type Schemas } from '@/lib/v2/client';
import type { AttentionItem, AttentionSource } from '@/areas/types';
import type { FleetReport, FleetValues } from '@/lib/api';
import { formatCount } from '@/lib/format';
import { gitConnectionNotice, gitProviderLabel, NOTHING_TO_DO, TOKEN_REASONS } from '@/lib/gitops';
import { metricsSource } from '@/lib/metricsSource';
import { apiV2 } from '@/lib/v2/api';
import { atelierSummary } from '@/lib/v2/adapters';
import type { Settings } from '@/lib/v2/settings';
import { sentence } from '@/lib/words';

const TO = '/settings';

/** Its item comes before all others on Home when it is serious: without Git there are no pull requests at all. */
export const GIT = 'git';

/** Whether the answer needs the usage to be believed: only servers without `checkedBy` say `false` without knowing. */
const isDoubtful = ({ connected, checkedBy }: Settings['metricsSource']) => connected === false && !checkedBy;
const GIT_WAITS = new Set(['gitRefused', 'gitUnavailable']);

/** How many changes can't be written, where that is known. */
async function waitingForGit(clusters: string[]): Promise<string> {
  try {
    const { items, nextPageToken } = await apiV2.listAllChanges({ clusters, phases: ['proposed'] });
    const count = items.filter((c) => c.phase === 'proposed' && c.waitingFor && GIT_WAITS.has(c.waitingFor.code)).length;
    if (count === 0) return '';
    return ` ${nextPageToken ? 'At least ' : ''}${formatCount(count)} ${count === 1 ? 'change waits' : 'changes wait'} for it.`;
  } catch {
    return '';
  }
}

/** Whether usage arrives from the metrics source; `unknown` when this caller can't find out. */
export type Usage = 'current' | 'none' | 'unknown';

/** The points are an hour apart, and the newest can still be missing. */
const CURRENT_S = 3 * 3600;

export function usageState(fleet: Pick<FleetReport, 'supported' | 'partial' | 'timestamps' | 'cpu' | 'memory'>, now = Date.now()): Usage {
  const recent = (values: FleetValues | undefined) => values?.some((v, i) => v !== null && now / 1000 - fleet.timestamps[i] < CURRENT_S);
  if (recent(fleet.cpu?.usage) || recent(fleet.memory?.usage)) return 'current';
  return fleet.supported && !fleet.partial ? 'none' : 'unknown';
}

/** The settings are of the cluster that Sartor runs in, so usage of another says nothing about them. */
async function usageOfOwnCluster(): Promise<Usage> {
  try {
    const { cluster, caller } = await apiV2.getServerInfo();
    if (caller.clusters && !caller.clusters.includes(cluster)) return 'unknown';
    return usageState(await apiV2.getFleet({ clusters: [cluster], namespaces: [], scope: 'all', window: '168h' }));
  } catch {
    return 'unknown';
  }
}

export function connectionItems(settings: Settings, waiting = '', usage: Usage = 'unknown'): AttentionItem[] {
  const items: AttentionItem[] = [];
  const atelier = atelierSummary(settings);

  const { type, connected, reason = '' } = settings.gitProvider;
  const notice = connected === undefined && !reason ? undefined : gitConnectionNotice(atelier);
  // A check that failed has a reason. Without one nobody has checked, unless changes already wait for it.
  if (type && !NOTHING_TO_DO.has(reason) && (notice || (!connected && waiting))) {
    const name = gitProviderLabel(type)!;
    const broken = connected === false || (!notice && !connected);
    const titles: Record<string, string> = { TokenExpiresSoon: `The token for ${name} expires soon`, RepositoryNotAllowed: `Sartor can't use every repository on ${name}` };
    items.push({
      id: GIT,
      tone: broken ? 'bad' : 'warn',
      title: broken ? `Sartor can't write to ${name}` : (titles[reason] ?? `${name} needs a look`),
      text: `${sentence(notice?.message ?? notice?.title ?? 'The server gives no reason')}${waiting}`,
      action: { label: TOKEN_REASONS.has(reason) ? 'Renew the token' : 'See the connection', to: TO },
    });
  }

  const source = metricsSource(atelier);
  const doubtful = isDoubtful(settings.metricsSource);
  // Clusters whose own metrics fail are named by the source of the clusters.
  const named = settings.metricsSource.checkedBy === 'agents' && settings.metricsSource.clusters?.some((c) => c.connected === false);
  if (settings.metricsSource.connected === false && !named && !(doubtful && usage === 'current')) {
    const certain = !doubtful || usage === 'none' || source.problem !== undefined;
    items.push({
      id: 'metrics',
      tone: certain ? 'bad' : 'warn',
      title: certain ? `Sartor can't read the usage from ${source.label}` : `${source.label} may not be connected`,
      text: certain
        ? `${sentence(source.problem ?? 'It is not connected, and the server gives no reason')} Recommendations stay as they are until it can.`
        : 'The server says that it is not connected, but gives no reason, and the usage could not be checked.',
      action: { label: 'See the connection', to: TO },
    });
  }

  const others: Array<[id: string, name: string, integration: Schemas['Integration'] | undefined, missing: string]> = [
    ['argocd', 'Argo CD', settings.argoCD, 'Sartor may not find where a workload is deployed from.'],
    ['flux', 'Flux', settings.flux, 'Sartor may not find where a workload is deployed from.'],
    ['opencost', 'OpenCost', settings.openCost, 'The costs are missing until it answers.'],
  ];
  for (const [id, name, integration, missing] of others) {
    if (integration?.enabled && integration.connected === false) items.push({ id, tone: 'warn', title: `${name} doesn't answer`, text: missing, action: { label: 'See the connection', to: TO } });
  }
  return items;
}

export const connectionAttention: AttentionSource = {
  id: 'connections',
  what: 'the connections',
  load: async (clusters) => {
    let settings: Settings;
    try {
      settings = await apiV2.getSettings();
    } catch (error) {
      if (!isMissing(error)) throw error;
      return [{ id: 'none', tone: 'warn', title: 'Sartor has no settings yet', text: 'There is no Atelier, which says where the metrics and the repository are. Nothing is analyzed without it.', action: { label: 'Write the settings', to: '/generator' } }];
    }
    const { type, connected, reason = '' } = settings.gitProvider;
    const [waiting, usage] = await Promise.all([type && !connected && !NOTHING_TO_DO.has(reason) ? waitingForGit(clusters) : '', isDoubtful(settings.metricsSource) ? usageOfOwnCluster() : undefined]);
    return connectionItems(settings, waiting, usage);
  },
};
