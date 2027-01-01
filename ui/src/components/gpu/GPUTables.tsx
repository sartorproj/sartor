import { useState, type ReactNode } from 'react';
import { ChevronRight } from 'lucide-react';
import { Scroller } from '@/components/Scroller';
import type { GPUNode, GPUReport } from '@/lib/api';
import { DASH, formatCount } from '@/lib/format';
import { changedNodes, gpuBusy, gpuModels, gpuNodeNotes, gpuOutcome, gpuRecommendationLabel, gpuRows, notCompared, type GPURow } from '@/lib/gpuReport';
import { gpuModelName } from '@/lib/gpuModels';
import { formatMoney } from '@/lib/pricing';
import { cn } from '@/lib/utils';
import { CompactSelect, Section } from '../detail/primitives';
import { Pill } from '../ops';
import { Button } from '../ui/button';
import { GPUDetails } from './GPUDetails';

const PAGE = 20;
const th = 'h-8 whitespace-nowrap px-3 text-left font-semibold';
const td = 'px-3 py-2 align-top';
const number = 'whitespace-nowrap text-right font-mono tabular-nums';

const Unknown = ({ title }: { title?: string }) => (
  <span className="text-warn" title={title}>
    unknown
  </span>
);

function Saving({ row }: { row: GPURow }) {
  const { perMonth, currency } = row.workload;
  switch (row.saving) {
    case 'money':
      return <span className={row.notCounted ? 'text-muted-foreground' : 'text-good'}>{formatMoney(perMonth, currency)}</span>;
    case 'unknown':
      return <Unknown title="The metrics don't tell which nodes could be removed or replaced" />;
    case 'seeNodes':
      return <span className="text-warn">see nodes</span>;
    case 'noPrice':
      return (
        <span className="text-warn" title="Some nodes of this cluster have no price, so the bill may drop by an amount that can't be shown">
          no price
        </span>
      );
    default:
      return <span className="text-muted-foreground">{DASH}</span>;
  }
}

function WorkloadRow({ row, report, open, onToggle, withCluster, span }: { row: GPURow; report: GPUReport; open: boolean; onToggle: () => void; withCluster: boolean; span: number }) {
  const { workload: w, confidence } = row;
  const models = gpuModels(w);
  return (
    <>
      <tr className={cn('border-b border-border/60 hover:bg-muted/50', open && 'bg-muted/40')}>
        <td className={td}>
          <div className="flex items-start gap-1.5">
            <button
              type="button"
              aria-expanded={open}
              aria-label={`${open ? 'Hide' : 'Show'} GPU details of ${w.namespace}/${w.name}${withCluster ? ` in ${w.cluster}` : ''}`}
              onClick={onToggle}
              className="grid h-5 w-5 shrink-0 place-items-center rounded text-muted-foreground hover:bg-accent hover:text-foreground"
            >
              <ChevronRight className={cn('h-3.5 w-3.5 transition-transform', open && 'rotate-90')} />
            </button>
            <div className="min-w-0">
              <div className="max-w-[18rem] truncate font-medium" title={w.name}>
                {w.name || DASH}
              </div>
              <div className="max-w-[18rem] truncate text-xs text-muted-foreground" title={`${w.namespace} · ${w.kind}`}>
                {w.namespace || DASH} · {w.kind || DASH}
              </div>
            </div>
          </div>
        </td>
        {withCluster && <td className={cn(td, 'whitespace-nowrap')}>{w.cluster ?? DASH}</td>}
        <td className={cn(td, number)}>
          {formatCount(w.pods)}
          {w.pendingPods > 0 && <div className="text-xs text-warn">{formatCount(w.pendingPods)} pending</div>}
        </td>
        <td className={td}>
          <div className="whitespace-nowrap">{models ?? <Unknown />}</div>
          <div className="whitespace-nowrap text-xs text-muted-foreground">{w.gpusPerPod === undefined ? 'number per pod unknown' : `${formatCount(w.gpusPerPod)} per pod`}</div>
        </td>
        <td className={cn(td, number)}>{gpuBusy(w) ?? <Unknown />}</td>
        <td className={td}>{gpuRecommendationLabel(w.recommendation)}</td>
        <td className={cn(td, 'whitespace-nowrap')}>
          {confidence ? (
            <Pill tone={confidence.tone}>
              {confidence.label} <span className="font-mono tabular-nums">{confidence.score}</span>
            </Pill>
          ) : (
            <span className="text-muted-foreground">{DASH}</span>
          )}
          {row.notCounted && <div className="mt-1 text-xs text-warn">not counted</div>}
        </td>
        <td className={cn(td, number)}>
          <Saving row={row} />
        </td>
        <td className={cn(td, number, row.notCounted && 'text-muted-foreground')}>
          {w.gpuHoursPerMonth > 0 ? formatCount(w.gpuHoursPerMonth) : row.hoursUnknown ? <Unknown title="The metrics don't tell how many GPUs it requests" /> : <span className="text-muted-foreground">{DASH}</span>}
        </td>
      </tr>
      {open && (
        <tr className="border-b border-border bg-muted/20">
          <td colSpan={span} className="p-0">
            <GPUDetails row={row} report={report} className="px-4 py-3" />
          </td>
        </tr>
      )}
    </>
  );
}

function NodeRow({ node, withCluster }: { node: GPUNode; withCluster: boolean }) {
  return (
    <tr className="border-b border-border/60 last:border-0 hover:bg-muted/50">
      <td className={td}>
        <div className="max-w-[18rem] truncate font-medium" title={node.name}>
          {node.name || DASH}
        </div>
        {node.nodePool && <div className="max-w-[18rem] truncate text-xs text-muted-foreground">pool {node.nodePool}</div>}
      </td>
      {withCluster && <td className={cn(td, 'whitespace-nowrap')}>{node.cluster ?? DASH}</td>}
      <td className={cn(td, 'whitespace-nowrap')}>
        {node.gpus > 0 && `${formatCount(node.gpus)} × `}
        {node.model ? gpuModelName(node.model) : <Unknown />}
      </td>
      <td className={cn(td, 'whitespace-nowrap')}>
        {node.machine ?? <Unknown />}
        {node.priceBasis === 'estimated' && (
          <div className="text-xs text-warn" title="The machine type with the same GPUs and the closest CPUs and memory. Its price is used.">
            estimated
          </div>
        )}
        {node.priceBasis === 'own' && <div className="text-xs text-muted-foreground">your own GPU price</div>}
      </td>
      <td className={cn(td, 'w-full min-w-[16rem]')}>
        <div className={node.outcome === 'stays' ? undefined : 'font-medium'}>{gpuOutcome(node)}</div>
        {gpuNodeNotes(node).map((reason, i) => (
          <div key={i} className="text-xs text-muted-foreground [overflow-wrap:anywhere]">
            {reason}
          </div>
        ))}
      </td>
      <td className={cn(td, number)}>
        {node.perMonth !== undefined ? (
          <span className="text-good">{formatMoney(node.perMonth, node.currency)}</span>
        ) : notCompared(node) ? (
          <Unknown title="It has no price" />
        ) : node.outcome === 'stays' ? (
          <span className="text-muted-foreground">{DASH}</span>
        ) : (
          <span className="text-warn">no price</span>
        )}
      </td>
    </tr>
  );
}

function More({ rest, onClick }: { rest: number; onClick: () => void }) {
  if (rest <= 0) return null;
  return (
    <Button variant="ghost" size="sm" className="m-2" onClick={onClick}>
      Show {formatCount(Math.min(rest, PAGE))} more of {formatCount(rest)}
    </Button>
  );
}

const ALL = '';

/** GPU workloads and the nodes that change, of all clusters or one. */
export function GPUTables({ report }: { report: GPUReport }) {
  const [wanted, setCluster] = useState(ALL);
  const [open, setOpen] = useState<ReadonlySet<string>>(new Set());
  const [workloadLimit, setWorkloadLimit] = useState(PAGE);
  const [nodeLimit, setNodeLimit] = useState(PAGE);
  const names = report.clusters.map((c) => c.name);
  const withCluster = names.length > 1;
  // A cluster can be gone from the next report while it is selected.
  const cluster = names.includes(wanted) ? wanted : ALL;
  const inCluster = (item: { cluster?: string }) => cluster === ALL || item.cluster === cluster;
  const rows = gpuRows(report).filter((r) => inCluster(r.workload));
  const nodes = changedNodes(report).filter(inCluster);
  const span = 8 + Number(withCluster);
  const toggle = (key: string) =>
    setOpen((before) => {
      const next = new Set(before);
      if (!next.delete(key)) next.add(key);
      return next;
    });
  const filter = withCluster && (
    <CompactSelect label="Cluster" value={cluster} options={[{ value: ALL, label: 'All' }, ...names.filter((n) => n !== ALL).map((n) => ({ value: n, label: n }))]} onChange={setCluster} />
  );
  const table = (head: ReactNode, body: ReactNode, empty?: string) => (
    <Scroller>
      <table className="w-full min-w-[60rem] text-13">
        <thead>
          <tr className="border-b border-border bg-panel text-xs text-muted-foreground">{head}</tr>
        </thead>
        <tbody>
          {body}
          {empty && (
            <tr>
              <td colSpan={span} className="px-3 py-8 text-center text-muted-foreground">
                {empty}
              </td>
            </tr>
          )}
        </tbody>
      </table>
    </Scroller>
  );
  if (report.workloads.length === 0) return null;
  return (
    <>
      <Section id="gpu-workloads" title="GPU workloads" description="The largest saving comes first. A workload opens to its measured use and what else is possible." bodyClassName="p-0" actions={filter}>
        {table(
          <>
            <th className={cn(th, 'w-full')}>Workload</th>
            {withCluster && <th className={th}>Cluster</th>}
            <th className={cn(th, 'text-right')}>Pods</th>
            <th className={th}>GPU</th>
            <th className={cn(th, 'text-right')} title="Share of the time in which the GPUs were at least 5% active">
              Busy
            </th>
            <th className={cn(th, 'min-w-[11rem]')}>Recommendation</th>
            <th className={th}>Confidence</th>
            <th className={cn(th, 'text-right')}>Saved / month</th>
            <th className={cn(th, 'text-right')} title="GPU hours a month that become free without a saving in money">
              Freed GPU hours
            </th>
          </>,
          rows
            .slice(0, workloadLimit)
            .map((row) => <WorkloadRow key={row.key} row={row} report={report} open={open.has(row.key)} onToggle={() => toggle(row.key)} withCluster={withCluster} span={span} />),
          rows.length === 0 ? 'No GPU workload is known in this cluster.' : undefined,
        )}
        <More rest={rows.length - workloadLimit} onClick={() => setWorkloadLimit((n) => n + PAGE)} />
      </Section>
      {changedNodes(report).length > 0 && (
        <Section
          id="gpu-nodes"
          title="GPU nodes whose workloads need less"
          description="Assumes all recommendations with a medium or high confidence. Only a node that is removed or replaced lowers the bill."
          bodyClassName="p-0"
          actions={filter}
        >
          {table(
            <>
              <th className={th}>Node</th>
              {withCluster && <th className={th}>Cluster</th>}
              <th className={th}>GPUs</th>
              <th className={th}>Machine</th>
              <th className={th}>Result</th>
              <th className={cn(th, 'text-right')}>Saved / month</th>
            </>,
            nodes.slice(0, nodeLimit).map((n) => <NodeRow key={`${n.cluster ?? ''}/${n.name}`} node={n} withCluster={withCluster} />),
            nodes.length === 0 ? 'No node changes in this cluster.' : undefined,
          )}
          <More rest={nodes.length - nodeLimit} onClick={() => setNodeLimit((n) => n + PAGE)} />
        </Section>
      )}
    </>
  );
}
