import { GitPullRequest } from 'lucide-react';
import type { Area, AttentionItem } from '@/areas/types';
import { someHaveApplying } from '@/lib/applying';
import { isApprover, keepsApprovals } from '@/lib/approval';
import type { ServerState } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import { applyingAttention } from './attention';

const decides = ({ info, signIn }: ServerState) => keepsApprovals(info, signIn) && isApprover(info);

export const changes: Area = {
  id: 'changes',
  nav: {
    group: 'troubleshoot',
    label: 'Changes',
    icon: GitPullRequest,
    to: '/changes',
    words: ['pull requests', 'merge requests', 'history', 'approvals'],
    count: { what: 'waiting for your approval', shown: decides, load: apiV2.countMyApprovals },
    tabs: [
      { to: '/changes', label: 'All changes' },
      { to: '/changes/without-git', label: 'Without Git', words: ['agent', 'pause', 'stop', 'undo'], shown: someHaveApplying },
    ],
  },
  routes: {
    '/changes': () => import('./Changes'),
    '/changes/without-git': () => import('./WithoutGit'),
    '/changes/:change': () => import('./ChangeDetail'),
  },
  attention: [
    {
      id: 'approvals-waiting',
      what: 'the approvals',
      shown: decides,
      load: async (clusters) =>
        (await apiV2.listMyApprovals(clusters)).map(
          (c): AttentionItem => ({
            id: `approval-${c.id}`,
            title: `${c.workload.name} waits for an approval`,
            text: `${c.workload.cluster}, ${c.workload.namespace}.`,
            tone: 'warn',
            since: c.approval?.requestedAt ? Date.parse(c.approval.requestedAt) : undefined,
            action: { label: 'Review', to: `/changes/${encodeURIComponent(c.id)}` },
          }),
        ),
    },
    applyingAttention,
  ],
};
