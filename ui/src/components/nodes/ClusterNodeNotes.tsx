import { useState } from 'react';
import type { ClusterNote } from '@/lib/consolidation';
import { formatCount } from '@/lib/format';
import { Pill } from '../ops';
import { Panel } from '../Page';
import { Button } from '../ui/button';

const SHOWN = 3;

/** What is unknown or special about the nodes of a cluster, so that missing blockers aren't taken for good news. */
export function ClusterNodeNotes({ notes, showCluster }: { notes: ClusterNote[]; showCluster: boolean }) {
  const [all, setAll] = useState(false);
  if (notes.length === 0) return null;
  // One more line than fits takes no more space than the button.
  const shown = all || notes.length <= SHOWN + 1 ? notes : notes.slice(0, SHOWN);
  const hidden = notes.slice(shown.length).flatMap((n) => n.clusters).length;
  return (
    <Panel aria-label="Notes about the clusters" flush className="text-13">
      <ul className="divide-y divide-border">
        {shown.map((n) => (
          <li key={n.clusters[0]} className="flex flex-col gap-1.5 px-4 py-3 sm:flex-row sm:gap-4">
            <div className="flex shrink-0 flex-col items-start gap-1 sm:w-[15rem]">
              {showCluster && <span className="font-medium [overflow-wrap:anywhere]">{n.clusters.join(', ')}</span>}
              <Pill tone={n.tone}>{n.label}</Pill>
            </div>
            <div className="min-w-0 flex-1 space-y-1 text-muted-foreground [overflow-wrap:anywhere]">
              {n.texts.map((text) => (
                <p key={text}>{text}</p>
              ))}
              {n.reportAge && <p>What is shown here is from {n.reportAge}.</p>}
            </div>
          </li>
        ))}
      </ul>
      {hidden > 0 && (
        <div className="border-t border-border px-3 py-1.5">
          <Button variant="ghost" size="sm" onClick={() => setAll(true)}>
            Show notes about {formatCount(hidden)} more clusters
          </Button>
        </div>
      )}
    </Panel>
  );
}
