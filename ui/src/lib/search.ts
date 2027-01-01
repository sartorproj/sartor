import type { AreaTab } from '@/areas/types';
import type { NavArea } from '@/areas/navigation';
import type { ServerState } from './server';

export interface SearchHit {
  id: string;
  label: string;
  /** Where it is: "shop in prod-east". */
  detail?: string;
  to: string;
}

const wordsOf = (text: string) => text.toLowerCase().split(/\s+/).filter(Boolean);

/** How well the words fit: higher is better, 0 is not at all. A word may also be in `others`. */
function score(words: string[], label: string, others: string[]): number {
  const name = label.toLowerCase();
  let total = 0;
  for (const word of words) {
    if (name === word) total += 8;
    else if (name.startsWith(word)) total += 4;
    else if (name.includes(word)) total += 2;
    else if (others.some((o) => o.toLowerCase().includes(word))) total += 1;
    else return 0;
  }
  return total;
}

function best<T>(items: T[], text: string, read: (item: T) => { label: string; others: string[] }): T[] {
  const words = wordsOf(text);
  return items
    .map((item) => {
      const { label, others } = read(item);
      return { item, label, score: score(words, label, others) };
    })
    .filter((found) => found.score > 0)
    .sort((a, b) => b.score - a.score || a.label.localeCompare(b.label))
    .map((found) => found.item);
}

/** The pages for a text, also by the names they had before. All of them while there is no text. */
export function findPages(areas: NavArea[], server: ServerState, text: string): SearchHit[] {
  const pages = areas.flatMap(({ nav }): Array<AreaTab & { detail?: string }> => [
    { to: nav.to, label: nav.label, words: nav.words },
    ...(nav.tabs ?? []).filter((t) => t.to !== nav.to && (t.shown?.(server) ?? true)).map((t) => ({ ...t, detail: nav.label })),
  ]);
  const found = wordsOf(text).length === 0 ? pages : best(pages, text, ({ label, words = [], detail = '' }) => ({ label, others: [...words, detail] }));
  return found.map(({ to, label, detail }) => ({ id: `page:${to}`, to, label, detail }));
}

export interface SearchedWorkload {
  cluster: string;
  namespace: string;
  kind: string;
  name: string;
}

export const findWorkloads = <T extends SearchedWorkload>(workloads: T[], text: string): T[] =>
  wordsOf(text).length === 0 ? [] : best(workloads, text, (w) => ({ label: w.name, others: [w.namespace, w.cluster, w.kind] }));
