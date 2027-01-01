import type { ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { useSearchParams } from 'react-router';
import { ApiProblem } from '@/components/ApiProblem';
import { FilterSelect } from '@/components/FilterSelect';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Pill, StatStrip, StatTile, type PillTone } from '@/components/ops';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { DASH, displayText, formatCount, isFiniteNumber } from '@/lib/format';
import { withParams } from '@/lib/params';
import { formatMoney } from '@/lib/pricing';
import { useScrollToHash } from '@/lib/useScrollToHash';
import { isProblem, type Schemas } from '@/lib/v2/client';
import { costsQuery, currentCostsQuery } from '@/lib/v2/queries';
import { CostsNow } from './CostsNow';

type Amounts = Schemas['CostAmounts'];

const WINDOWS = [
  { value: '1d', label: 'Last 24 hours' },
  { value: '7d', label: 'Last 7 days' },
  { value: '30d', label: 'Last 30 days' },
  { value: 'lastweek', label: 'Last week' },
  { value: 'lastmonth', label: 'Last month' },
];
const DEFAULT_WINDOW = '7d';

/** What OpenCost calls the costs that belong to none. */
const NOBODYS = '__unallocated__';
const MAX_WORKLOADS = 50;

/** OpenCost doesn't say which currency it is set to, so none is shown. */
const amount = (value: number | undefined) => formatMoney(value);

const PARTS: Array<{ name: keyof Amounts; label: string }> = [
  { name: 'cpu', label: 'CPU' },
  { name: 'memory', label: 'Memory' },
  { name: 'gpu', label: 'GPU' },
  { name: 'storage', label: 'Storage' },
  { name: 'network', label: 'Network' },
  { name: 'loadBalancer', label: 'Load balancers' },
  { name: 'shared', label: 'Shared' },
  { name: 'external', label: 'External' },
];

const percent = (value: number | undefined) => (isFiniteNumber(value) ? `${(value * 100).toFixed(1)}%` : DASH);

function Efficiency({ value }: { value: number | undefined }) {
  const tone: PillTone = !isFiniteNumber(value) ? 'neutral' : value >= 0.7 ? 'good' : value >= 0.4 ? 'warn' : 'bad';
  return <Pill tone={tone}>{percent(value)}</Pill>;
}

const right = 'whitespace-nowrap text-right tabular-nums';

function CostTable({ label, head, children }: { label: string; head: string[]; children: ReactNode }) {
  return (
    <Table aria-label={label}>
      <TableHeader>
        <TableRow>
          {head.map((h, i) => (
            <TableHead key={h} className={i === 0 || h === 'Namespace' || h === 'Kind' ? undefined : 'text-right'}>
              {h}
            </TableHead>
          ))}
        </TableRow>
      </TableHeader>
      <TableBody>{children}</TableBody>
    </Table>
  );
}

function Parts({ totals }: { totals: Amounts }) {
  const parts = PARTS.map(({ name, label }) => ({ label, value: totals[name] ?? 0 })).filter((p) => p.value > 0);
  const top = Math.max(...parts.map((p) => p.value));
  if (parts.length === 0) return <p className="text-muted-foreground">OpenCost has no costs in this window.</p>;
  return (
    <ul className="grid gap-2">
      {parts.map(({ label, value }) => (
        <li key={label} className="grid grid-cols-[8rem_minmax(0,1fr)_6rem] items-center gap-3">
          <span>{label}</span>
          <span aria-hidden className="h-2 overflow-hidden rounded-full bg-muted">
            <span className="block h-full rounded-full bg-chart-1" style={{ width: `${(value / top) * 100}%` }} />
          </span>
          <span className="text-right tabular-nums">
            {amount(value)} <span className="text-xs text-muted-foreground">{totals.total > 0 ? `${Math.round((value / totals.total) * 100)}%` : ''}</span>
          </span>
        </li>
      ))}
    </ul>
  );
}

function NotConnected() {
  return (
    <State kind="off" title="OpenCost isn’t connected">
      <p>With it, Sartor shows what the nodes, namespaces and workloads cost. The savings don’t need it.</p>
      <ol className="mt-2 list-inside list-decimal">
        <li>Install OpenCost in your cluster.</li>
        <li>
          Set <code className="font-mono">spec.opencost.enabled: true</code> in the Atelier.
        </li>
        <li>
          Set <code className="font-mono">spec.opencost.url</code> to the address of its service.
        </li>
      </ol>
    </State>
  );
}

/** What OpenCost counts. It has all clusters it knows together, so the choice of clusters doesn't apply. */
export default function Costs() {
  const [params, setParams] = useSearchParams();
  const window = WINDOWS.find((w) => w.value === params.get('window')) ?? WINDOWS.find((w) => w.value === DEFAULT_WINDOW)!;
  const namespace = params.get('namespace')?.trim() || undefined;
  const set = (change: Record<string, string | undefined>) => setParams((current) => withParams(current, change), { replace: true });

  const costs = useQuery(costsQuery(window.value, 'namespace'));
  const controllers = useQuery({ ...costsQuery(window.value, 'controller', namespace ? [namespace] : []), enabled: costs.data !== undefined });
  const now = useQuery(currentCostsQuery());
  useScrollToHash(!costs.isPending && !controllers.isLoading && !now.isPending);

  const totals = costs.data?.totals;
  const namespaces = (costs.data?.items ?? []).filter((item) => item.name !== NOBODYS);
  const workloads = (controllers.data?.items ?? []).filter((item) => item.name !== NOBODYS);
  const names = [...new Set([...namespaces.map((n) => n.name), ...(namespace ? [namespace] : [])])].filter((n) => n.trim() !== '').sort((a, b) => a.localeCompare(b));
  const windowText = window.label.toLowerCase();

  const known = costs.data !== undefined || now.data !== undefined;
  const error = costs.error ?? now.error;
  let body;
  if (!known && isProblem(error, 'opencost_not_found')) {
    body = (
      <Panel flush>
        <NotConnected />
      </Panel>
    );
  } else if (!known && isProblem(error, 'forbidden')) {
    body = (
      <Panel flush>
        <State kind="forbidden" title="You may not read the costs">
          OpenCost names clusters in its own way, so its costs can be of any cluster. They need a role for all clusters and namespaces.
        </State>
      </Panel>
    );
  } else {
    body = (
      <>
        {costs.data ? (
          <>
            {costs.error && <ApiProblem error={costs.error} what="the newest costs" onRetry={costs.refetch} />}
            <Panel title={`Costs of the ${windowText}`} flush className="overflow-hidden">
              <StatStrip aria-label="Costs in this window">
                <StatTile label="Total" value={amount(totals?.total)} detail="everything OpenCost counts" />
                <StatTile label="CPU" value={amount(totals?.cpu)} detail={`${percent(totals?.cpuEfficiency)} of it used`} />
                <StatTile label="Memory" value={amount(totals?.memory)} detail={`${percent(totals?.memoryEfficiency)} of it used`} />
                <StatTile label="Efficiency" value={percent(totals?.efficiency)} title="Usage divided by requests, weighted by cost" detail="usage divided by requests" />
              </StatStrip>
              <div className="p-4">
                <Parts totals={costs.data.totals} />
              </div>
            </Panel>
            <Panel title="By namespace" note={windowText} flush className="overflow-hidden">
              {namespaces.length === 0 ? (
                <State kind="empty" title="OpenCost has no costs of namespaces in this window" />
              ) : (
                <CostTable label="Costs by namespace" head={['Namespace', 'Total', 'CPU', 'Memory', 'Storage', 'Network', 'Efficiency']}>
                  {namespaces.map((ns, i) => (
                    <TableRow key={ns.name || i}>
                      <TableCell className="max-w-72 truncate font-medium">{displayText(ns.name || ns.namespace, 'Unknown')}</TableCell>
                      <TableCell className={`${right} font-medium`}>{amount(ns.costs.total)}</TableCell>
                      <TableCell className={right}>{amount(ns.costs.cpu)}</TableCell>
                      <TableCell className={right}>{amount(ns.costs.memory)}</TableCell>
                      <TableCell className={right}>{amount(ns.costs.storage)}</TableCell>
                      <TableCell className={right}>{amount(ns.costs.network)}</TableCell>
                      <TableCell className="text-right">
                        <Efficiency value={ns.costs.efficiency} />
                      </TableCell>
                    </TableRow>
                  ))}
                </CostTable>
              )}
            </Panel>
            <Panel
              title="By workload"
              note={<FilterSelect label="Namespace" all="All namespaces" value={namespace} options={names.map((n) => ({ value: n, label: n }))} onChange={(value) => set({ namespace: value })} />}
              flush
              className="overflow-hidden"
            >
              {!controllers.data ? (
                controllers.error ? (
                  <div className="px-4 pb-4">
                    <ApiProblem error={controllers.error} what="the costs of the workloads" onRetry={controllers.refetch} />
                  </div>
                ) : (
                  <Loading what="the costs of the workloads" />
                )
              ) : workloads.length === 0 ? (
                <State kind={namespace ? 'noMatch' : 'empty'} title={namespace ? `OpenCost has no workloads in ${namespace} in this window` : 'OpenCost has no costs of workloads in this window'} />
              ) : (
                <>
                  <CostTable label="Costs by workload" head={['Workload', 'Namespace', 'Kind', 'Total', 'CPU', 'Memory', 'CPU used', 'Memory used']}>
                    {workloads.slice(0, MAX_WORKLOADS).map((w, i) => (
                      <TableRow key={`${w.openCostCluster}/${w.namespace}/${w.name}/${i}`}>
                        <TableCell className="max-w-72 truncate font-medium">{displayText(w.name, 'Unknown')}</TableCell>
                        <TableCell className="max-w-52 truncate text-muted-foreground">{displayText(w.namespace, DASH)}</TableCell>
                        <TableCell className="text-muted-foreground">{w.kind ? w.kind[0].toUpperCase() + w.kind.slice(1) : DASH}</TableCell>
                        <TableCell className={`${right} font-medium`}>{amount(w.costs.total)}</TableCell>
                        <TableCell className={right}>{amount(w.costs.cpu)}</TableCell>
                        <TableCell className={right}>{amount(w.costs.memory)}</TableCell>
                        <TableCell className="text-right">
                          <Efficiency value={w.costs.cpuEfficiency} />
                        </TableCell>
                        <TableCell className="text-right">
                          <Efficiency value={w.costs.memoryEfficiency} />
                        </TableCell>
                      </TableRow>
                    ))}
                  </CostTable>
                  {workloads.length > MAX_WORKLOADS && (
                    <p className="border-t border-border px-4 py-2.5 text-xs text-muted-foreground">
                      The {MAX_WORKLOADS} most expensive of {formatCount(workloads.length)}. Pick a namespace to see its others.
                    </p>
                  )}
                </>
              )}
            </Panel>
          </>
        ) : (
          <Panel flush>
            {costs.error ? (
              <div className="p-4">
                <ApiProblem error={costs.error} what="the costs" onRetry={costs.refetch} />
              </div>
            ) : (
              <Loading what="the costs" rows={8} />
            )}
          </Panel>
        )}
        <CostsNow query={now} />
      </>
    );
  }

  return (
    <Page
      title="Costs"
      sentence={known ? 'As OpenCost counts them, for all clusters it knows. It doesn’t say in which currency, so the amounts are in the one it is set to.' : undefined}
      actions={<FilterSelect label="Time window" all="Last 7 days" value={window.value === DEFAULT_WINDOW ? undefined : window.value} options={WINDOWS.filter((w) => w.value !== DEFAULT_WINDOW)} onChange={(value) => set({ window: value })} />}
    >
      {body}
    </Page>
  );
}
