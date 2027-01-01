import { Link } from 'react-router';
import { limitText } from '@/lib/access';
import { formatCount, pluralCount } from '@/lib/format';
import { withClusters, workloadPath } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';
import type { Schemas } from '@/lib/v2/client';
import { SettingChanges } from './SettingChanges';

type Preview = Schemas['PolicyPreview'];
const SHOWN = 20;

function Item({ item }: { item: Preview['items'][number] }) {
  const { showClusters } = useServer();
  const [selected] = useSelectedClusters();
  const w = item.workload;
  return (
    <li className="px-4 py-2.5 text-13">
      <Link to={withClusters(workloadPath(w), selected)} className="font-medium text-primary hover:underline [overflow-wrap:anywhere]">
        {w.namespace}/{w.name}
        {w.component && `/${w.component}`}
      </Link>
      <span className="ml-2 text-muted-foreground [overflow-wrap:anywhere]">
        {w.kind}
        {showClusters && ` in ${w.cluster}`}
      </span>
      <SettingChanges changes={item.changes} />
    </li>
  );
}

/** Which workloads get other settings, before anything is saved. */
export function PolicyPreview({ preview, deleting }: { preview: Preview; deleting?: boolean }) {
  const { info } = useServer();
  const limit = limitText(info);
  const first = preview.items.slice(0, SHOWN);
  const more = preview.items.slice(SHOWN);
  const hidden = preview.changed - preview.items.length;
  return (
    <div className="rounded-lg border border-border bg-panel" role="status" aria-label="Preview">
      <p className="px-4 py-3">
        <b className="font-semibold">{preview.changed === 0 ? 'No workload changes.' : `${pluralCount(preview.changed, 'workload')} would get other settings.`}</b>{' '}
        <span className="text-muted-foreground">
          {!deleting && `The policy applies to ${pluralCount(preview.matching, 'workload')}. `}
          {preview.changed > 0 && 'The recommendations follow with the next analysis.'}
          {limit && ` Only workloads in ${limit} are counted, because you may see no others.`}
        </span>
      </p>
      {first.length > 0 && (
        <ul className="divide-y divide-border border-t border-border">
          {first.map((item) => (
            <Item key={JSON.stringify(item.workload)} item={item} />
          ))}
        </ul>
      )}
      {more.length > 0 && (
        <details className="border-t border-border">
          <summary className="cursor-pointer px-4 py-2.5 text-xs text-muted-foreground hover:text-foreground">Show {formatCount(more.length)} more</summary>
          <ul className="divide-y divide-border border-t border-border">
            {more.map((item) => (
              <Item key={JSON.stringify(item.workload)} item={item} />
            ))}
          </ul>
        </details>
      )}
      {hidden > 0 && <p className="border-t border-border px-4 py-2.5 text-xs text-muted-foreground">{pluralCount(hidden, 'more workload')} would change too. Only the first {formatCount(preview.items.length)} are listed.</p>}
    </div>
  );
}
