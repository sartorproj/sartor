import type { WorkloadSavingsReport } from '@/lib/workloadReport';
import {
  changeTone,
  formatChangePercent,
  formatCompactAmount as formatAmount,
  formatCount,
  formatSignedCompactAmount as formatSignedAmount,
  isFiniteNumber,
  requestChangePercent,
  TONE_TEXT,
} from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import { cn } from '@/lib/utils';
import { StatTile } from '../ops';
import { Tiles } from './Tiles';

function Arrow() {
  return <span className="px-1 text-muted-foreground">→</span>;
}

function Unit({ children }: { children: string }) {
  return <span className="ml-1 font-sans text-xs text-muted-foreground">{children}</span>;
}

function Delta({ change }: { change: number | null }) {
  return <span className={cn('font-mono text-xs tabular-nums', TONE_TEXT[changeTone(change)])}>{formatChangePercent(change)}</span>;
}

function RequestedTile({
  label,
  requested,
  net,
  netPercent,
  unit,
  loading,
}: {
  label: string;
  requested: number | undefined;
  net: number;
  netPercent: number | undefined;
  unit: string;
  loading?: boolean;
}) {
  const recommended = isFiniteNumber(requested) && isFiniteNumber(net) ? requested - net : undefined;
  return (
    <StatTile
      label={label}
      loading={loading}
      title={`Requested now → recommended, over all matching workloads, in ${unit}`}
      value={
        <>
          {formatAmount(requested)}
          <Arrow />
          {formatAmount(recommended)}
          <Unit>{unit}</Unit>
        </>
      }
      detail={
        <>
          <Delta change={requestChangePercent(netPercent)} /> of the requests
        </>
      }
    />
  );
}

function NetTile({ label, net, freed, added, unit, loading }: { label: string; net?: number; freed?: number; added?: number; unit: string; loading?: boolean }) {
  const change = isFiniteNumber(net) ? -net : null;
  return (
    <StatTile
      label={label}
      loading={loading}
      title={`Requests freed minus requests added, in ${unit}`}
      value={
        <span className={TONE_TEXT[changeTone(change)]}>
          {formatSignedAmount(change)}
          <Unit>{unit}</Unit>
        </span>
      }
      detail={`${formatAmount(freed)} freed · ${formatAmount(added)} added`}
    />
  );
}

/** The KPI strip over the explorer: totals of every workload matching the filters, across all pages. */
export function SavingsHeadline({ report, loading }: { report?: WorkloadSavingsReport; loading?: boolean }) {
  const pending = !!loading;
  const cpu = report?.totals.cpu;
  const memory = report?.totals.memory;
  const cost = report?.totals.cost;
  const currency = report?.pricing?.currency;
  const total = report?.total;
  const included = report?.included;
  return (
    <Tiles aria-label="Savings totals">
      <RequestedTile
        label="CPU requests"
        unit="cores"
        loading={pending}
        requested={cpu?.totalRequestedCores}
        net={cpu?.netCores ?? 0}
        netPercent={cpu?.netPercent}
      />
      <RequestedTile
        label="Memory requests"
        unit="GiB"
        loading={pending}
        requested={memory?.totalRequestedGiB}
        net={memory?.netGiB ?? 0}
        netPercent={memory?.netPercent}
      />
      <NetTile label="Net CPU" unit="cores" loading={pending} net={cpu?.netCores} freed={cpu?.reclaimableCores} added={cpu?.increaseCores} />
      <NetTile label="Net memory" unit="GiB" loading={pending} net={memory?.netGiB} freed={memory?.reclaimableGiB} added={memory?.increaseGiB} />
      {cost && (
        <StatTile
          label="Net savings"
          loading={pending}
          title="What applying every matching recommendation would save in a month: requests freed minus requests added, at the prices below"
          value={
            <span className={TONE_TEXT[changeTone(-cost.netPerMonth)]}>
              {formatMoney(cost.netPerMonth, currency)}
              <Unit>/ month</Unit>
            </span>
          }
          detail={`${formatMoney(cost.reclaimablePerMonth, currency)} freed · ${formatMoney(cost.increasePerMonth, currency)} added`}
        />
      )}
      <StatTile
        label="Workloads"
        loading={pending}
        title="Matching workloads with an analysis, replica count and current request are included in the totals"
        value={
          <>
            {formatCount(included ?? total)}
            {included !== undefined && <Unit>included</Unit>}
          </>
        }
        detail={total !== undefined && included !== undefined ? `of ${formatCount(total)} · ${formatCount(total - included)} excluded` : 'matching'}
      />
    </Tiles>
  );
}
