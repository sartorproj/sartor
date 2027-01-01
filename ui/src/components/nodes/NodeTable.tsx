import { Link } from 'react-router';
import { blockerNodesPath, blockerTitle, noPriceText, objectText, outcomeOf, percentText, type BlockedNode, type BlockerRef } from '@/lib/consolidation';
import { DASH, formatCount, pluralCount } from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import { DataTable, type TableColumn } from '../DataTable';
import { Pill } from '../ops';

const NAMED = 3;

function HeldBy({ cluster, blockers }: { cluster: string; blockers: BlockerRef[] }) {
  if (blockers.length === 0) return <span className="text-muted-foreground">Nothing</span>;
  return (
    <ul className="min-w-[13rem] space-y-1 [overflow-wrap:anywhere]">
      {blockers.slice(0, NAMED).map((b) => (
        <li key={b.id}>
          <Link to={blockerNodesPath({ cluster, id: b.id })} className="hover:underline" title="All nodes that it holds">
            {blockerTitle(b.code)}
          </Link>
          <div className="max-w-[20rem] truncate font-mono text-xs text-muted-foreground" title={objectText(b.object)}>
            {objectText(b.object)}
          </div>
        </li>
      ))}
      {blockers.length > NAMED && (
        <li className="text-xs text-muted-foreground" title={blockers.slice(NAMED).map((b) => `${blockerTitle(b.code)}: ${objectText(b.object)}`).join('\n')}>
          and {formatCount(blockers.length - NAMED)} more
        </li>
      )}
    </ul>
  );
}

const right = 'text-right align-top [&>div]:justify-end';

const columns = (showCluster: boolean): TableColumn<BlockedNode>[] => [
  {
    key: 'name',
    label: 'Node',
    className: 'align-top',
    render: (n) => (
      <div className="min-w-[12rem] max-w-[20rem]">
        <div className="truncate font-mono text-xs text-foreground" title={n.name}>
          {n.name}
        </div>
        {showCluster && (
          <div className="mt-0.5 truncate text-xs text-muted-foreground" title={n.cluster}>
            {n.cluster}
          </div>
        )}
        <div className="mt-0.5 text-xs text-muted-foreground">{[n.pool && `pool ${n.pool}`, n.instanceType, n.zone ?? n.region].filter(Boolean).join(' · ')}</div>
        {n.spot && <Pill className="mt-1">Spot</Pill>}
      </div>
    ),
  },
  {
    key: 'outcome',
    label: 'Can it go?',
    className: 'align-top',
    render: (n) => {
      const { label, tone } = outcomeOf(n.outcome);
      return (
        <div className="min-w-[13rem] max-w-[24rem] [overflow-wrap:anywhere]">
          <Pill tone={tone}>{label}</Pill>
          <p className="mt-1 text-muted-foreground">{n.message}</p>
          {n.warnings?.map((w) => (
            <p key={w} className="mt-1 text-xs text-warn">
              {w}
            </p>
          ))}
        </div>
      );
    },
  },
  { key: 'blockers', label: 'Held by', className: 'align-top', render: (n) => <HeldBy cluster={n.cluster} blockers={n.blockers} /> },
  {
    key: 'cpuRequested',
    label: 'Requested',
    className: right,
    render: (n) => (
      <div className="flex flex-col items-end whitespace-nowrap text-xs text-muted-foreground">
        <span>{percentText(n.cpuRequested)} CPU</span>
        <span>{percentText(n.memoryRequested)} memory</span>
        <span className="text-muted-foreground">{pluralCount(n.pods, 'pod')}</span>
      </div>
    ),
  },
  {
    key: 'price',
    label: 'Price / month',
    className: right,
    render: ({ price: p, noPrice }) => (
      <div className="flex flex-col items-end whitespace-nowrap">
        {p ? <span className="font-mono tabular-nums">{formatMoney(p.perMonth, p.currency)}</span> : <span className="text-xs text-muted-foreground">{noPriceText(noPrice)}</span>}
        {p?.basis === 'estimated' && (
          <span className="text-xs text-muted-foreground" title="From average list prices of CPU and memory, because the machine type has none">
            Estimated
          </span>
        )}
      </div>
    ),
  },
  {
    key: 'savingPerMonth',
    label: 'Could save',
    className: right,
    render: (n) => <div className="whitespace-nowrap font-mono tabular-nums">{n.savingPerMonth > 0 ? <span className="text-good">{formatMoney(n.savingPerMonth, n.price?.currency)}</span> : <span className="text-muted-foreground">{DASH}</span>}</div>,
  },
];

/** The nodes in the order of the server, which sorts them. */
export function NodeTable({ nodes, showCluster }: { nodes: BlockedNode[]; showCluster: boolean }) {
  return <DataTable data={nodes} columns={columns(showCluster)} searchable={false} />;
}
