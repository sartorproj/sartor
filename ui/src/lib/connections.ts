import { formatDistance } from 'date-fns';
import { formatCount, pluralCount } from './format';
import type { ClusterMetrics } from './api';
import { gitConnectionNotice, gitProviderLabel, NOTHING_TO_DO } from './gitops';
import { metricsSource } from './metricsSource';
import { atelierSummary } from './v2/adapters';
import type { Schemas } from './v2/client';
import { sentence } from './words';
import type { Settings } from './v2/settings';

/**
 * - `unchecked`: nobody looked yet. Before sartor #122 only a controller did, and an installation with a
 *   server and agents has none, so there "not connected" says nothing.
 * - `off`: not used, which is fine.
 */
export type ConnectionState = 'works' | 'failed' | 'unchecked' | 'off';

export interface Connection {
  label: string;
  state: ConnectionState;
  /** What was seen, or what is wrong. */
  text: string;
  /** Works, but somebody should look at it. */
  warning?: string;
  /** Who found out, and when. */
  checked?: { by: string; at?: string };
}

interface Seen {
  info?: Schemas['ServerInfo'];
  clusters?: Schemas['Cluster'][];
  scans?: Schemas['ClusterDiscovery'][];
}

export const recommendsOnly = (info: Schemas['ServerInfo'] | undefined): boolean => !!info?.missing.some((m) => m.feature === 'gitWriteback');

/** How the server starts the message of a scan that couldn't read the metrics. */
const SCAN_METRICS = 'metrics source of the Atelier: ';

/** Up to three clusters by name, because there can be hundreds. */
function unreadable(clusters: Pick<ClusterMetrics, 'cluster' | 'message'>[]): string | undefined {
  if (clusters.length === 0) return undefined;
  if (clusters.length === 1) return `The metrics of ${clusters[0].cluster} can't be read${clusters[0].message ? `: ${clusters[0].message}` : '.'}`;
  const [names, more] = [clusters.slice(0, 3).map((c) => c.cluster), clusters.length - 3];
  return `The metrics of ${pluralCount(clusters.length, 'cluster')} can't be read: ${names.join(', ')}${more > 0 ? ` and ${formatCount(more)} more` : ''}.`;
}

const BY: Record<string, string> = { controller: 'the controller', server: 'the server', agents: 'the agents' };

export function checkedText({ by, at }: NonNullable<Connection['checked']>, now: number): string {
  const who = `Checked by ${Object.hasOwn(BY, by) ? BY[by] : by}`;
  if (!at || Number.isNaN(Date.parse(at))) return `${who}.`;
  const time = formatDistance(new Date(at), Math.max(now, Date.parse(at)), { addSuffix: true });
  return by === 'agents' ? `${who}. The oldest check is from ${time}.` : `${who} ${time}.`;
}

/** The metrics of the Atelier: what the server says about them, or else what reading them led to. */
export function metricsConnection(settings: Settings, { clusters = [], scans = [] }: Seen): Connection {
  const { label, connected, problem, checkedBy, checkedAt, clusters: each = [] } = metricsSource(atelierSummary(settings));
  const checked = { by: checkedBy ?? 'controller', at: checkedAt };
  if (checkedBy) {
    const failing = each.filter((c) => c.connected === false);
    const byAgents = checkedBy === 'agents';
    // Together the agents say "not connected" when one of them can't read its metrics.
    if (connected || (byAgents && failing.length > 0 && each.some((c) => c.connected)))
      return { label, state: 'works', text: byAgents ? 'The agents read the usage from the metrics of their clusters.' : `${label} answers.`, warning: unreadable(failing), checked };
    if (connected === false) return { label, state: 'failed', text: problem ?? `${label} doesn't answer.`, checked };
    return { label, state: 'unchecked', text: byAgents ? 'No agent has said yet whether it can read the metrics.' : 'The server checks it within about a minute.' };
  }
  if (connected) return { label, state: 'works', text: `${label} answers.`, checked };
  if (problem) return { label, state: 'failed', text: problem, checked };

  const central = clusters.flatMap(({ name, own, agent }) => (agent?.metrics?.source === 'central' ? [{ name, own, ...agent.metrics }] : []));
  const broken = central.filter((m) => m.error);
  const own = clusters.filter((c) => !c.agent?.metrics || c.agent.metrics.source === 'central').map((c) => c.name);
  const scanned = scans.filter((s) => own.includes(s.cluster));
  // A scan really asks the metrics, so it counts for more than what is noted about a cluster.
  const refused = scanned.find((s) => s.failedAt && s.message?.startsWith(SCAN_METRICS))?.message?.slice(SCAN_METRICS.length);
  const error = refused ?? broken.find((m) => m.own)?.error;
  if (error) return { label, state: 'failed', text: error };
  const read = central.some((m) => m.checkedAt && !m.error && !m.own) || scanned.some((s) => s.state === 'ready' && !s.failedAt && !s.partial);
  if (!read && broken.length > 0) return { label, state: 'failed', text: broken[0].error! };
  // One cluster that can't be found in the metrics doesn't stop the others.
  return read ? { label, state: 'works', text: `Sartor reads the usage from ${label}.`, warning: unreadable(broken.map((m) => ({ cluster: m.name, message: m.error }))) } : { label, state: 'unchecked', text: `Nothing was read from ${label} yet.` };
}

/** Git, which is only needed for pull requests. */
export function gitConnection(settings: Settings, info: Schemas['ServerInfo'] | undefined): Connection {
  const { type, connected, reason = '', checkedAt } = settings.gitProvider;
  const label = gitProviderLabel(type) ?? 'Git';
  if (recommendsOnly(info) || reason === 'WriteBackDisabled') return { label, state: 'off', text: 'Pull requests are turned off, so Sartor only recommends.' };
  const notice = gitConnectionNotice(atelierSummary(settings));
  // The server has whole sentences, and those of a controller need the title.
  const said = notice && sentence(checkedAt && notice.message ? notice.message : [notice.title, notice.message].filter(Boolean).join(': '));
  const checked = checkedAt ? { by: 'server', at: checkedAt } : connected || said ? { by: 'controller' } : undefined;
  if (connected === false && !NOTHING_TO_DO.has(reason) && (said || checkedAt)) return { label, state: 'failed', text: said ?? `${label} doesn't accept the token.`, checked };
  const waits = NOTHING_TO_DO.has(reason);
  if (connected) return { label, state: 'works', text: waits && said ? said : `${label} accepts the token.`, warning: waits ? undefined : said, checked };
  if (said) return { label, state: 'unchecked', text: said, warning: waits ? undefined : said };
  return { label, state: 'unchecked', text: connected === undefined ? 'The server checks it soon after it starts.' : `Whether ${label} accepts the token is not known. The first pull request shows it.` };
}

/** A tool that is turned on in the Atelier. */
export function toolConnection(label: string, connected: boolean | undefined): Connection {
  if (connected) return { label, state: 'works', text: `${label} answers.` };
  return connected === false ? { label, state: 'failed', text: `${label} doesn't answer. The status of the Atelier says why.` } : { label, state: 'unchecked', text: `Whether ${label} answers is not known.` };
}
