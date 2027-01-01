import type { AttentionItem, AttentionSource } from '@/areas/types';
import { brakeFor, failedIn, hasApplying, namespaceState, someHaveApplying } from '@/lib/applying';
import { actorText } from '@/lib/changePhase';
import { formatCount, pluralCount } from '@/lib/format';
import { inClusters } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import type { Schemas } from '@/lib/v2/client';
import { listed, sentence } from '@/lib/words';

/** More failed changes than this in a cluster are one line. */
const SINGLE = 2;

const pageOf = (cluster: string) => `/changes/without-git?${new URLSearchParams({ cluster })}`;

/** Where the changes of an agent are held up, or failed. */
export function applyingItems(all: Schemas['Applying'][]): AttentionItem[] {
  return all.flatMap((a): AttentionItem[] => {
    const { cluster, brakes, namespaces } = a;
    const active = namespaces.flatMap((n) => (n.stopped ? [] : n.changes)).filter((c) => c.active).length;
    const action = { label: 'See the changes', to: pageOf(cluster) };
    const whole = brakes.find((b) => !b.namespace);
    const refused = brakes.filter((b) => b.error);
    const text = (b: Schemas['Brake'] | undefined) => (b ? `By ${actorText(b.by)}${b.reason ? `: ${sentence(b.reason)}` : '.'}` : '');

    const errors = refused.map((b): AttentionItem => ({
      id: `brake-error/${cluster}/${b.namespace ?? ''}`,
      tone: 'bad',
      title: `The agent of ${cluster} didn't ${b.level} the changes${b.namespace ? ` in ${b.namespace}` : ''}`,
      text: sentence(b.error!),
      since: Date.parse(b.at),
      action,
    }));
    const everywhere = whole && !whole.error
      ? [{
          id: `brake/${cluster}`,
          tone: 'warn' as const,
          title: `The changes without Git are ${whole.level === 'stop' ? 'stopped' : 'paused'} in ${cluster}`,
          text: text(whole),
          since: Date.parse(whole.at),
          action,
        }]
      : [];
    const held = namespaces.flatMap((n): AttentionItem[] => {
      const state = namespaceState(n, brakes);
      if (state.ends !== 'namespace' && state.ends !== 'kubectl') return [];
      const brake = brakeFor(brakes, n.name);
      if (brake?.error) return [];
      return [{
        id: `brake/${cluster}/${n.name}`,
        tone: n.pausedByAgent || n.stoppedInCluster ? 'bad' : 'warn',
        title: `The changes without Git are ${n.stopped || brake?.level === 'stop' ? 'stopped' : 'paused'} in ${n.name}`,
        text: [`${cluster}.`, n.pausedByAgent || n.stoppedInCluster ? state.text : text(brake)].filter(Boolean).join(' '),
        since: brake && !n.pausedByAgent ? Date.parse(brake.at) : undefined,
        action,
      }];
    });
    const unable: AttentionItem[] =
      !a.canApply && active > 0
        ? [{ id: `cannot-apply/${cluster}`, tone: 'warn', title: `The agent of ${cluster} can't apply changes now`, text: `New pods of ${pluralCount(active, 'workload')} still get values that aren't in Git, as far as Sartor knows.`, action }]
        : [];
    const failed = failedIn(a);
    const failures: AttentionItem[] =
      failed.length > SINGLE
        ? [{ id: `failed/${cluster}`, tone: 'warn', title: `${formatCount(failed.length)} changes failed in ${cluster}`, text: `${listed(failed.map((c) => c.workload.name))}.`, action }]
        : failed.map((c) => ({
            id: `failed/${c.id}`,
            tone: 'warn',
            title: `The change of ${c.workload.name} failed`,
            text: `${cluster}, ${c.workload.namespace}. The agent doesn't go on with it.`,
            action: c.known ? { label: 'Open the change', to: `/changes/${encodeURIComponent(c.id)}` } : action,
          }));
    return [...errors, ...unable, ...everywhere, ...held, ...failures];
  });
}

export const applyingAttention: AttentionSource = {
  id: 'changes-without-git',
  what: 'the changes without Git',
  shown: someHaveApplying,
  load: async (selected) => {
    const { items } = await apiV2.listClusters();
    const names = items.filter((c) => inClusters(selected, c.name) && hasApplying(c)).map((c) => c.name);
    const answers = await Promise.allSettled(names.map((name) => apiV2.getApplying(name)));
    const failed = answers.find((a) => a.status === 'rejected');
    if (failed && answers.every((a) => a.status === 'rejected')) throw failed.reason;
    return [
      ...applyingItems(answers.flatMap((a) => (a.status === 'fulfilled' ? [a.value] : []))),
      ...answers.flatMap((a, i): AttentionItem[] =>
        a.status === 'rejected' ? [{ id: `unread/${names[i]}`, tone: 'warn', title: `Sartor couldn't check the changes without Git in ${names[i]}`, text: 'They may be stopped, or have failed.', action: { label: 'See the changes', to: pageOf(names[i]) } }] : [],
      ),
    ];
  },
};
