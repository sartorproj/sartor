import { formatCount } from '@/lib/format';
import { listed } from '@/lib/words';
import type { Attention } from './useAttention';

/** The title of Home: what needs a person, or that nothing does, as far as it could be checked. */
export function headline({ items, checked, failed, loading }: Pick<Attention, 'items' | 'checked' | 'failed' | 'loading'>, serverProblems: number): { title: string; sentence?: string } {
  if (loading && items.length === 0) return { title: 'Home' };
  if (items.length > 0) {
    const about = listed([...new Set(items.map((i) => i.source.what))], 9);
    const rest = loading ? 'Sartor is still checking the rest.' : failed.length === 0 && serverProblems === 0 ? 'Sartor found nothing else.' : '';
    return { title: items.length === 1 ? '1 thing needs attention' : `${formatCount(items.length)} things need attention`, sentence: `About ${about}. ${rest}`.trim() };
  }
  if (failed.length > 0) return { title: "Sartor couldn't check everything", sentence: `Nothing is known about ${listed(failed, 9)}.` };
  if (serverProblems > 0) return { title: 'The server has a problem', sentence: `Nothing else needs attention. Checked: ${listed(checked, 9)}.` };
  return { title: 'Nothing needs attention', sentence: `Checked: ${listed(checked, 9)}.` };
}
