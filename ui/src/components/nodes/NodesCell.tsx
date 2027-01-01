import { Link } from 'react-router';
import { age, blockedText, clusterNotes, notSureNodes, savingText, type ClusterNodes } from '@/lib/consolidation';
import { withClusters } from '@/lib/paths';

/** How many nodes something holds, as the page of the blockers lists them, and what could be saved. */
export function NodesCell({ cluster, nodes, now }: { cluster: string; nodes?: ClusterNodes; now: number }) {
  const report = nodes?.report;
  const note = nodes && clusterNotes([nodes], now)[0];
  const known = report && (report.autoscalers.length > 0 || report.totals.blocked > 0);
  const saving = known ? savingText(report.totals.removable, report.pricing.currency) : undefined;
  const to = withClusters('/node-blockers', [cluster]);
  const title = [report && `Read ${age(report.collectedAt, now)}`, ...(note?.texts ?? [])].filter(Boolean).join('\n');
  return (
    <Link to={to} onClick={(e) => e.stopPropagation()} title={title || undefined} className="flex flex-col items-end whitespace-nowrap hover:underline">
      {known ? (
        <>
          <span className="text-foreground">{blockedText(report)}</span>
          <span className="text-xs text-muted-foreground">{saving ? `${[saving.amount, saving.nodes].filter(Boolean).join(', ')} could go` : notSureNodes(report) > 0 ? 'Saving not known' : 'None could go'}</span>
        </>
      ) : (
        <span className="text-xs text-muted-foreground">{note?.label ?? 'Not checked'}</span>
      )}
      {known && nodes?.state !== 'ready' && <span className="text-xs text-warn">{note?.label}</span>}
    </Link>
  );
}
