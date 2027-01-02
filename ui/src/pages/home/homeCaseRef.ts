import type { AttentionItem } from '@/areas/types';
import type { WorkloadRef } from '@/lib/paths';

export type HomeCaseRef =
  | { kind: 'alert'; id: string }
  | { kind: 'change'; id: string }
  | { kind: 'workload'; ref: WorkloadRef }
  | { kind: 'link'; title: string; text: string; href: string };

const WORKLOAD_PATH = /^\/clusters\/([^/]+)\/namespaces\/([^/]+)\/workloads\/([^/]+)\/([^/?#]+)/;

export function workloadRefFromPath(path: string): WorkloadRef | undefined {
  const m = path.match(WORKLOAD_PATH);
  if (!m) return undefined;
  return { cluster: m[1]!, namespace: m[2]!, kind: m[3]!, name: m[4]! };
}

/** What the case panel should load for an attention row. */
export function caseRefFromAttention(item: AttentionItem): HomeCaseRef {
  if (item.id.startsWith('alert:')) return { kind: 'alert', id: item.id.slice('alert:'.length) };
  if (item.id.startsWith('approval-')) return { kind: 'change', id: item.id.slice('approval-'.length) };
  const ref = workloadRefFromPath(item.action.to);
  if (ref) return { kind: 'workload', ref };
  return { kind: 'link', title: item.title, text: item.text, href: item.action.to };
}

export function caseRefFromChange(id: string): HomeCaseRef {
  return { kind: 'change', id };
}