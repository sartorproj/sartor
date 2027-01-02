import type { AttentionItem } from '@/areas/types';
import type { Schemas } from '@/lib/v2/client';
import { caseRefFromAttention, caseRefFromChange, type HomeCaseRef } from './homeCaseRef';

export type HomeSegment = 'needs' | 'underway' | 'done';

const DONE_PHASES = new Set<Schemas['ChangePhase']>([
  'verified',
  'regressed',
  'inconclusive',
  'closed',
  'ignored',
  'withdrawn',
  'rejected',
  'undone',
  'superseded',
  'failed',
]);

export interface HomeRow {
  id: string;
  segment: HomeSegment;
  title: string;
  text: string;
  tone?: AttentionItem['tone'];
  since?: number;
  caseRef: HomeCaseRef;
  fullPage: string;
}

export function segmentForChange(change: Schemas['Change']): HomeSegment {
  if (change.approval?.state === 'pending') return 'needs';
  if (DONE_PHASES.has(change.phase)) return 'done';
  return 'underway';
}

export function buildHomeQueue(attention: AttentionItem[], changes: Schemas['Change'][]): HomeRow[] {
  const approvalIds = new Set(attention.filter((a) => a.id.startsWith('approval-')).map((a) => a.id.slice('approval-'.length)));
  const rows: HomeRow[] = attention
    .filter((a) => a.id !== 'alerts:more')
    .map((item) => ({
      id: `att/${item.id}`,
      segment: 'needs' as const,
      title: item.title,
      text: item.text,
      tone: item.tone,
      since: item.since,
      caseRef: caseRefFromAttention(item),
      fullPage: item.action.to,
    }));

  for (const change of changes) {
    if (approvalIds.has(change.id) && change.approval?.state === 'pending') continue;
    const segment = segmentForChange(change);
    rows.push({
      id: `chg/${change.id}`,
      segment,
      title: change.workload.name,
      text: [change.workload.cluster, change.workload.namespace].filter(Boolean).join(', '),
      since: Date.parse(change.createdAt),
      caseRef: caseRefFromChange(change.id),
      fullPage: `/changes/${encodeURIComponent(change.id)}`,
    });
  }

  rows.sort((a, b) => (b.since ?? 0) - (a.since ?? 0) || a.title.localeCompare(b.title));
  return rows;
}

export const HOME_SEGMENTS: { id: HomeSegment; label: string }[] = [
  { id: 'needs', label: 'Needs you' },
  { id: 'underway', label: 'Under way' },
  { id: 'done', label: 'Done' },
];