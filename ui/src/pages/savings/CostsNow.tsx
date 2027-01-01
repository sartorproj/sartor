import type { QueryView } from '@/lib/analytics';
import { ApiProblem } from '@/components/ApiProblem';
import { Panel } from '@/components/Page';
import { Loading } from '@/components/State';
import { StatStrip, StatTile } from '@/components/ops';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { DASH, formatAmount, formatCount, isFiniteNumber } from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import type { Schemas } from '@/lib/v2/client';

type Current = Schemas['CurrentCosts'];

const right = 'whitespace-nowrap text-right tabular-nums';

/** Without a currency, because OpenCost doesn't say which it is. */
const amount = (value: number | undefined, digits = 4) => formatMoney(value, undefined, digits);

function cores(value: number | undefined): string {
  if (!isFiniteNumber(value)) return DASH;
  return value >= 1 || value === 0 ? `${formatAmount(value)} cores` : `${Math.round(value * 1000)}m`;
}

const gib = (value: number | undefined) => (isFiniteNumber(value) ? `${formatAmount(value)} GiB` : DASH);

const share = (part: number, whole: number) => (whole > 0 ? `${((part / whole) * 100).toFixed(1)}%` : DASH);

const HOURLY: Array<{ name: keyof Current['hourly']; label: string }> = [
  { name: 'cpu', label: 'CPU' },
  { name: 'memory', label: 'Memory' },
  { name: 'gpu', label: 'GPU' },
  { name: 'storage', label: 'Storage' },
  { name: 'loadBalancer', label: 'Load balancers' },
  { name: 'management', label: 'The cluster itself' },
];

function Consumers({ title, items, format }: { title: string; items: Current['topCPU']; format: (value: number) => string }) {
  return (
    <Panel title={title} note="by what is allocated" flush>
      {items.length === 0 ? (
        <p className="px-4 pb-4 text-muted-foreground">OpenCost names none.</p>
      ) : (
        <ol>
          {items.map((c, i) => (
            <li key={`${c.namespace}/${c.pod}/${c.container}/${i}`} className="flex items-center gap-3 border-t border-border px-4 py-2">
              <span aria-hidden className="w-5 shrink-0 text-xs text-muted-foreground">
                {i + 1}
              </span>
              <div className="min-w-0 flex-1">
                <p className="truncate font-medium">{c.container || DASH}</p>
                <p className="truncate text-xs text-muted-foreground">
                  {c.namespace || DASH}/{c.pod || DASH}
                </p>
              </div>
              <div className="shrink-0 text-right tabular-nums">
                <p>{format(c.amount)}</p>
                <p className="text-xs text-muted-foreground">{isFiniteNumber(c.percent) ? `${c.percent.toFixed(1)}%` : DASH}</p>
              </div>
            </li>
          ))}
        </ol>
      )}
    </Panel>
  );
}

function Now({ current }: { current: Current }) {
  const { hourly, capacity, allocated } = current;
  const parts = HOURLY.map(({ name, label }) => ({ label, value: hourly[name] })).filter((p) => p.value > 0);
  return (
    <>
      <Panel flush className="overflow-hidden">
        <StatStrip aria-label="Costs and capacity now">
          <StatTile label="Cost a month" value={amount(current.perMonth)} title="The costs of this hour for 730 hours" detail={`${amount(hourly.total)} an hour · ${amount(hourly.total * 24)} a day`} />
          <StatTile label="CPU" value={cores(capacity.cpuCores)} detail={`${formatAmount(allocated.cpuCores)} allocated, ${share(allocated.cpuCores, capacity.cpuCores)}`} />
          <StatTile label="Memory" value={gib(capacity.memoryGiB)} detail={`${formatAmount(allocated.memoryGiB)} GiB allocated, ${share(allocated.memoryGiB, capacity.memoryGiB)}`} />
          <StatTile label="Pods" value={formatCount(current.pods)} detail={`${formatCount(current.containers)} containers`} />
        </StatStrip>
        {parts.length > 0 && (
          <dl className="flex flex-wrap gap-x-8 gap-y-3 px-4 py-3">
            {parts.map(({ label, value }) => (
              <div key={label}>
                <dt className="text-xs text-muted-foreground">{label}</dt>
                <dd className="font-medium tabular-nums">
                  {amount(value)} <span className="font-normal text-muted-foreground">an hour</span>
                </dd>
              </div>
            ))}
          </dl>
        )}
      </Panel>
      {current.namespaces.length > 0 && (
        <Panel title="Namespaces now" note="by what is allocated to them" flush className="overflow-hidden">
          <Table aria-label="Namespaces now">
            <TableHeader>
              <TableRow>
                <TableHead>Namespace</TableHead>
                <TableHead className="text-right">Cost an hour</TableHead>
                <TableHead className="text-right">CPU</TableHead>
                <TableHead className="text-right">Memory</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {current.namespaces.map((n, i) => (
                <TableRow key={n.name || i}>
                  <TableCell className="max-w-72 truncate font-medium">{n.name || DASH}</TableCell>
                  <TableCell className={right}>{amount(n.hourly)}</TableCell>
                  <TableCell className={right}>{cores(n.allocated.cpuCores)}</TableCell>
                  <TableCell className={right}>{gib(n.allocated.memoryGiB)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </Panel>
      )}
      <div className="grid min-w-0 gap-4 lg:grid-cols-2">
        <Consumers title="Containers with the most CPU" items={current.topCPU} format={cores} />
        <Consumers title="Containers with the most memory" items={current.topMemory} format={gib} />
      </div>
      {current.nodes.length > 0 && (
        <Panel title="Nodes" note={formatCount(current.nodes.length)} flush className="overflow-hidden">
          <Table aria-label="Nodes">
            <TableHeader>
              <TableRow>
                <TableHead>Node</TableHead>
                <TableHead className="text-right">Cost an hour</TableHead>
                <TableHead className="text-right">CPU</TableHead>
                <TableHead className="text-right">Memory</TableHead>
                <TableHead className="text-right">GPUs</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {current.nodes.map((node, i) => (
                <TableRow key={`${node.name}/${i}`}>
                  <TableCell className="max-w-80 truncate font-medium">{node.name || DASH}</TableCell>
                  <TableCell className={right}>{amount(node.hourly)}</TableCell>
                  <TableCell className={right}>{cores(node.capacity.cpuCores)}</TableCell>
                  <TableCell className={right}>{gib(node.capacity.memoryGiB)}</TableCell>
                  <TableCell className={right}>{formatCount(node.capacity.gpus)}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </Panel>
      )}
    </>
  );
}

/** The nodes, namespaces and containers at this moment. Old links to these numbers end in `#resources`. */
export function CostsNow({ query }: { query: QueryView<Current> }) {
  const { data, error, refetch } = query;
  return (
    <section id="resources" aria-labelledby="resources-title" className="grid min-w-0 scroll-mt-4 gap-4 pt-4">
      <h2 id="resources-title" className="text-base font-semibold">
        Right now
      </h2>
      {data !== undefined && Boolean(error) && <ApiProblem error={error} what="the newest numbers" onRetry={refetch} />}
      {data ? (
        <Now current={data} />
      ) : (
        <Panel flush>
          {error ? (
            <div className="p-4">
              <ApiProblem error={error} what="what the clusters cost right now" onRetry={refetch} />
            </div>
          ) : (
            <Loading what="what the clusters cost right now" />
          )}
        </Panel>
      )}
    </section>
  );
}
