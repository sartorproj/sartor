import { noticeLabel, noticePods } from '@/lib/applying';
import type { Schemas } from '@/lib/v2/client';
import { sentence } from '@/lib/words';

/** Why some pods don't have the values, and what else is unusual. */
export function Notices({ notices }: { notices: Schemas['AppliedNotice'][] }) {
  return (
    <ul className="grid gap-2">
      {notices.map((n, i) => {
        const [label, pods] = [noticeLabel(n), noticePods(n)];
        return (
          <li key={`${n.reason}-${i}`} className="border-l-2 border-warn pl-3 [overflow-wrap:anywhere]">
            {label && <span className="font-medium">{label}. </span>}
            {sentence(n.message)}
            {pods && <span className="block text-xs text-muted-foreground">{pods}</span>}
          </li>
        );
      })}
    </ul>
  );
}
