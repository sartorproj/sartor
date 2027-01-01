import { age, autoscalerName, pricesText, savingText, totalsByCurrency, type ClusterNodes, type CurrencyTotal } from '@/lib/consolidation';
import { formatCount, pluralCount } from '@/lib/format';
import { Facts, Panel, type Fact } from '../Page';

const MAX_TOTALS = 4;

function totalFact(t: CurrencyTotal, several: boolean): Fact {
  const saving = savingText(t, t.currency);
  const notes = [saving?.nodes ?? (t.notSure > 0 ? undefined : 'no node could go'), t.notSure > 0 && `${pluralCount(t.notSure, 'node')} can’t be judged`];
  return {
    label: several ? `If all is fixed, ${t.clusters.length === 1 ? t.clusters[0] : pluralCount(t.clusters.length, 'cluster')}` : 'If all is fixed',
    value: saving?.amount ? <span className="text-good">{saving.amount}</span> : saving ? 'No price' : t.notSure > 0 ? 'Not known' : 'Nothing',
    note: notes.filter(Boolean).join(', '),
  };
}

/** What could go if every blocker was fixed. Each node counts once, unlike in the rows below. */
export function NodeTotals({ items, now }: { items: ClusterNodes[]; now: number }) {
  const reports = items.flatMap(({ report }) => report ?? []);
  if (reports.length === 0) return null;
  const totals = totalsByCurrency(items);
  const oldest = reports.reduce((a, b) => (Date.parse(b.collectedAt) < Date.parse(a.collectedAt) ? b : a));
  const autoscalers = [...new Set(reports.flatMap((r) => r.autoscalers.map((a) => `${autoscalerName(a.name)}${a.managed ? ' (managed)' : ''}`)))];
  const prices = [...new Set(reports.filter((r) => r.autoscalers.length > 0).map((r) => pricesText(r.pricing)))];
  const facts: Fact[] = [
    ...totals.slice(0, MAX_TOTALS).map((t) => totalFact(t, totals.length > 1)),
    { label: 'Autoscaler', value: autoscalers.join(', ') || 'None' },
    { label: reports.length > 1 ? 'Oldest report' : 'Nodes read', value: age(oldest.collectedAt, now) ?? 'At an unknown time' },
  ];
  return (
    <Panel aria-label="Total">
      <Facts facts={facts} />
      {totals.length > 0 && (
        <p className="mt-3 max-w-[90ch] text-xs text-muted-foreground [overflow-wrap:anywhere]">
          {totals.length > MAX_TOTALS && `And ${formatCount(totals.length - MAX_TOTALS)} more currencies or clusters. Pick a cluster to see its total. `}
          {totals.some((t) => t.nodes > 0) && 'The amount is what goes once the nodes are removed. Each node counts once, so this isn’t the sum of the rows. It can be about the same nodes as the savings for CPU, memory and GPUs, so don’t add it to them. '}
          {prices.join('. ')}
          {prices.length > 0 && '.'}
        </p>
      )}
    </Panel>
  );
}
