import { formatDistanceStrict } from 'date-fns';
import type { AttentionItem, AttentionSource } from '@/areas/types';
import { agentState, isAway } from '@/lib/agent';
import { formatCount } from '@/lib/format';
import { inClusters } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import type { Schemas } from '@/lib/v2/client';
import { listed, sentence } from '@/lib/words';

type WithAgent = Schemas['Cluster'] & { agent: Schemas['Agent'] };

const TITLES: Partial<Record<Schemas['AgentState'], (names: string, one: boolean) => string>> = {
  disconnected: (names, one) => `${names} lost ${one ? 'its agent' : 'their agents'}`,
  unreachable: (names) => `${names} can't be reached`,
  tooOld: (names, one) => `The agent of ${names} ${one ? 'is' : 'are'} too old`,
  certificateExpired: (names) => `The certificate of ${names} expired`,
  certificateRevoked: (names) => `The certificate of ${names} was revoked`,
};

/** More clusters than this with the same problem are one line. */
const SINGLE = 3;

/** The problem of an agent whose cluster has no usable metrics. */
const METRICS = 'metricsUnavailable';

const ago = (time: string | undefined, now: number) => {
  const ms = Date.parse(time ?? '');
  return Number.isNaN(ms) ? undefined : { ms, text: formatDistanceStrict(Math.min(ms, now), now) };
};

function groups<T>(items: T[], keyOf: (item: T) => string): T[][] {
  const found = new Map<string, T[]>();
  for (const item of items) found.set(keyOf(item), [...(found.get(keyOf(item)) ?? []), item]);
  return [...found.values()].flatMap((group) => (group.length > SINGLE ? [group] : group.map((item) => [item])));
}

export function clusterItems(clusters: Schemas['Cluster'][], now: number): AttentionItem[] {
  const all = clusters.filter((c): c is WithAgent => !!c.agent);
  const to = '/clusters';

  const away = groups(all.filter((c) => isAway(c.agent)), (c) => c.agent.state).map((group): AttentionItem => {
    const [{ name, agent }] = group;
    const one = group.length === 1;
    const { hint, tone, label } = agentState(agent);
    const names = one ? name : `${formatCount(group.length)} clusters`;
    const seen = one ? ago(agent.lastSeenAt, now) : undefined;
    return {
      id: `${agent.state}/${group.map((c) => c.name).join(',')}`,
      tone: tone === 'bad' ? 'bad' : 'warn',
      title: TITLES[agent.state]?.(names, one) ?? `${names}: ${label}`,
      text: [!one && `${listed(group.map((c) => c.name))}.`, seen && `Last contact ${seen.text} ago. Its numbers are from then.`, hint].filter(Boolean).join(' '),
      since: seen?.ms,
      action: { label: 'See what to do', to },
    };
  });

  const unused = all.filter(({ agent }) => agent.state === 'waiting' && Date.parse(agent.tokenExpiresAt ?? '') < now);
  const waiting = groups(unused, () => '').map((group): AttentionItem => ({
    id: `token/${group.map((c) => c.name).join(',')}`,
    tone: 'warn',
    title: `${group.length === 1 ? `${group[0].name} never` : `${formatCount(group.length)} clusters never`} connected`,
    text: `${group.length === 1 ? '' : `${listed(group.map((c) => c.name))}. `}The bootstrap token expired without being used.`,
    action: { label: 'See what to do', to },
  }));

  const unusable = all.flatMap(({ name, agent }) => (isAway(agent) ? [] : agent.problems.filter((p) => p.code === METRICS).map((problem) => ({ name, problem }))));
  const metrics = groups(unusable, () => '').map((group): AttentionItem => {
    const [{ name, problem }] = group;
    const one = group.length === 1;
    return {
      id: `metrics/${group.map((c) => c.name).join(',')}`,
      tone: 'bad',
      title: `Sartor can't read the usage in ${one ? name : `${formatCount(group.length)} clusters`}`,
      text: one ? sentence(problem.message) : `${listed(group.map((c) => c.name))}. There are no new recommendations for their workloads.`,
      action: { label: 'See what to do', to },
    };
  });

  const others = all.map((c) => ({ ...c, agent: { ...c.agent, problems: c.agent.problems.filter((p) => p.code !== METRICS) } }));
  const reported = others.filter(({ agent }) => !isAway(agent) && agent.problems.length > 0);
  const problems = groups(reported, ({ agent }) => agent.problems[0].code).map((group): AttentionItem => {
    const [{ name, agent }] = group;
    const [problem, ...more] = agent.problems;
    const one = group.length === 1;
    const since = Date.parse(problem.lastAt);
    return {
      id: `problem/${problem.code}/${group.map((c) => c.name).join(',')}`,
      tone: 'warn',
      title: one ? `${name} reports a problem` : `${formatCount(group.length)} clusters report the same problem`,
      text: `${one ? '' : `${listed(group.map((c) => c.name))}. `}${sentence(problem.message)}${one && more.length > 0 ? ` And ${formatCount(more.length)} more.` : ''}`,
      since: one && !Number.isNaN(since) ? since : undefined,
      action: { label: 'See what to do', to },
    };
  });

  const partial = all.filter(({ agent }) => !isAway(agent) && agent.problems.length === 0 && agent.missingCollectors.length > 0);
  const unread = partial.length === 0 ? [] : [{
    id: `unread/${partial.map((c) => c.name).join(',')}`,
    tone: 'warn' as const,
    title: `Sartor can't read everything in ${partial.length === 1 ? partial[0].name : `${formatCount(partial.length)} clusters`}`,
    text: `${partial.length === 1 ? '' : `${listed(partial.map((c) => c.name))}. `}Missing: ${listed([...new Set(partial.flatMap(({ agent }) => agent.missingCollectors.map((c) => c.kind)))])}.`,
    action: { label: 'See what is missing', to },
  }];

  return [...away, ...metrics, ...waiting, ...problems, ...unread];
}

export const clusterAttention: AttentionSource = {
  id: 'clusters',
  what: 'the clusters',
  load: async (selected) => {
    const { items } = await apiV2.listClusters();
    return clusterItems(items.filter((c) => inClusters(selected, c.name)), Date.now());
  },
};
