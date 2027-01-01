import type { FleetReport, SavingsPricing } from '@/lib/api';
import { formatPercent } from '@/lib/analytics';
import {
  FLEET_RESOURCES,
  FLEET_RESOURCE_LABELS,
  fleetChange,
  fleetEfficiency,
  fleetProgress,
  fleetUnit,
  formatDay,
  lastValue,
  markerTone,
  mergedTotals,
  type FleetResourceName,
} from '@/lib/fleet';
import { changeTone, formatChangePercent, formatCompactAmount, formatCount, formatSignedCompactAmount, isFiniteNumber, TONE_TEXT } from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import { cn } from '@/lib/utils';
import { Tiles } from '../analytics/Tiles';
import { StatTile } from '../ops';

function Amount({ resource, value }: { resource: FleetResourceName; value: number | undefined }) {
  const unit = fleetUnit(resource, value);
  return (
    <>
      {formatCompactAmount(isFiniteNumber(value) ? value / unit.size : undefined)}
      <span className="ml-1 font-sans text-xs text-muted-foreground">{unit.label}</span>
    </>
  );
}

function RequestedTile({ resource, report }: { resource: FleetResourceName; report?: FleetReport }) {
  const label = `${FLEET_RESOURCE_LABELS[resource]} requested`;
  if (!report) return <StatTile label={label} value="" loading />;
  const change = fleetChange(report.timestamps, report[resource]?.requested);
  const loading = (fleetProgress(report)?.missing.length ?? 0) > 0;
  const unit = fleetUnit(resource, Math.abs(change?.change ?? 0));
  return (
    <StatTile
      label={label}
      value={<Amount resource={resource} value={change?.last} />}
      delta={
        change && !loading ? (
          <span className={cn('font-mono text-xs tabular-nums', TONE_TEXT[changeTone(change.change)])}>{formatChangePercent(change.percent)}</span>
        ) : undefined
      }
      detail={
        loading ? 'reading older days…' : change ? `${formatSignedCompactAmount(change.change / unit.size)} ${unit.label} since ${formatDay(change.firstAt)}` : 'no data'
      }
    />
  );
}

/** Averages over the last day, since usage follows the time of day. */
function UsedTile({ resource, report }: { resource: FleetResourceName; report?: FleetReport }) {
  const label = `${FLEET_RESOURCE_LABELS[resource]} used, last day`;
  if (!report) return <StatTile label={label} value="" loading />;
  const efficiency = fleetEfficiency(report[resource], report.stepSeconds);
  const loading = (fleetProgress(report)?.missing.length ?? 0) > 0;
  return (
    <StatTile
      label={label}
      title="Average usage, and its share of the requests now and on the first day of the window"
      value={<Amount resource={resource} value={efficiency?.used} />}
      detail={
        efficiency
          ? `${formatPercent(efficiency.percent)} used${efficiency.before !== undefined && !loading ? `, was ${formatPercent(efficiency.before)}` : ''}`
          : loading
            ? 'reading…'
            : 'no data'
      }
    />
  );
}

function MergedTile({ report }: { report: FleetReport }) {
  const totals = mergedTotals(report);
  if (!totals) return null;
  const { eventsFrom, timestamps, stepSeconds } = report;
  const incomplete = eventsFrom !== undefined && timestamps.length > 0 && eventsFrom > timestamps[0] + stepSeconds;
  const sizes = [
    totals.cpuCores !== undefined && `${formatSignedCompactAmount(totals.cpuCores)} cores`,
    totals.memoryGiB !== undefined && `${formatSignedCompactAmount(totals.memoryGiB)} GiB`,
  ].filter(Boolean);
  return (
    <StatTile
      label="Merged changes"
      title={`Pull and merge requests of Sartor merged in this window, and how much they changed the requests${incomplete ? `. All are recorded since ${formatDay(eventsFrom)}; earlier ones can be missing` : ''}`}
      value={formatCount(totals.merged)}
      detail={
        <>
          {totals.merged === 0 ? 'in this window' : <span className={TONE_TEXT[markerTone(totals)]}>{sizes.join(' · ') || 'size not recorded'}</span>}
          {incomplete && ` · since ${formatDay(eventsFrom)}`}
        </>
      }
    />
  );
}

export interface FleetCosts {
  pricing?: SavingsPricing;
}

function CostTile({ report, pricing }: FleetCosts & { report: FleetReport }) {
  const saved = lastValue(report.savings?.costPerMonth) ?? (report.events?.length === 0 ? 0 : undefined);
  const verified = report.savings?.basis === 'verified';
  if (report.savings?.costPerMonth === undefined) return null;
  return (
    <StatTile
      label="Saved by merged changes"
      title={`What the changes merged in this window save in a month${verified ? ', once they are verified after the rollout' : ''}`}
      value={
        <span className={TONE_TEXT[changeTone(saved && -saved)]}>
          {formatMoney(saved, pricing?.currency)}
          <span className="ml-1 font-sans text-xs text-muted-foreground">{verified ? 'verified' : 'merged'}</span>
        </span>
      }
      detail="a month, by the changes merged in this window"
    />
  );
}

/** Requests now against the start of the window, how much of them is used, and what was merged. */
export function FleetHeadline({ report, ...costs }: { report?: FleetReport } & FleetCosts) {
  return (
    <Tiles aria-label="Fleet totals" className="rounded-lg border">
      {FLEET_RESOURCES.map((r) => [
        <RequestedTile key={`${r}-requested`} resource={r} report={report} />,
        <UsedTile key={`${r}-used`} resource={r} report={report} />,
      ])}
      {report && <MergedTile report={report} />}
      {report && <CostTile report={report} {...costs} />}
    </Tiles>
  );
}
