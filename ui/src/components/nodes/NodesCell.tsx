import { Link } from 'react-router';
import { age, clusterNotes, notSureNodes, savingText, type ClusterNodes } from '@/lib/consolidation';
import { withClusters } from '@/lib/paths';

/** The nodes that could go if their blockers were fixed. */
export function NodesCell({ cluster, nodes, now }: { cluster: string; nodes?: ClusterNodes; now: number }) {
  const report = nodes?.report;
  const note = nodes && clusterNotes([nodes], now)[0];
  const saving = report && report.autoscalers.length > 0 ? savingText(report.totals.removable, report.pricing.currency) : undefined;
  const to = withClusters('/node-blockers', [cluster]);
  const title = [report && `Read ${age(report.collectedAt, now)}`, ...(note?.texts ?? [])].filter(Boolean).join('\n');
  return (
    <Link to={to} onClick={(e) => e.stopPropagation()} title={title || undefined} className="flex flex-col items-end whitespace-nowrap hover:underline">
      {saving ? (
        <>
          {saving.amount && <span className="font-mono tabular-nums text-foreground">{saving.amount}</span>}
          <span className="text-xs text-muted-foreground">{saving.nodes}</span>
        </>
      ) : (
        <span className="text-xs text-muted-foreground">{report?.autoscalers.length ? (notSureNodes(report) > 0 ? 'Not known' : 'None could go') : (note?.label ?? 'Not checked')}</span>
      )}
      {saving && nodes?.state !== 'ready' && <span className="text-xs text-warn">{note?.label}</span>}
    </Link>
  );
}
