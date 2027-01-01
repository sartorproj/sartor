import { useQuery } from '@tanstack/react-query';
import { Link } from 'react-router';
import { ErrorNote } from '@/components/AnalyticsNotes';
import { CoverageNote } from '@/components/CoverageNote';
import { useFleetReport } from '@/components/overview/useFleetOverview';
import { Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { EndpointUnavailableError, type FleetReport } from '@/lib/api';
import { DEFAULT_FLEET_WINDOW, fleetChartSummary, fleetQueryFor, hasFleetData } from '@/lib/fleet';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';
import { linePath } from '@/lib/timeline';
import { savingsQuery, verifiedSavingsQuery } from '@/lib/v2/queries';
import { possibleSaving, verifiedSaving, type SavingText } from '../savings/amounts';

function Amount({ saving: { value, unit, less, but }, saved, spent }: { saving: SavingText; /** What it means when less is requested. */ saved: string; /** The same for more. */ spent: string }) {
  return (
    <div className="min-w-0">
      <p className="text-2xl font-semibold tracking-tight tabular-nums">{value}</p>
      <p className="text-13 text-muted-foreground">
        {unit} {less ? saved : spent}
        {but && `, ${but}`}
      </p>
    </div>
  );
}

const WIDTH = 600;
const HEIGHT = 96;

const SERIES = [
  { name: 'requested', label: 'Requested', color: 'var(--color-foreground)', dash: undefined },
  { name: 'recommended', label: 'Recommended', color: 'var(--color-good)', dash: '4 4' },
  { name: 'usage', label: 'Used', color: 'var(--color-chart-usage)', dash: undefined },
] as const;

function CPUChart({ report }: { report: FleetReport }) {
  const { cpu, timestamps } = report;
  if (!cpu || timestamps.length < 2 || !hasFleetData(report)) return null;
  const from = timestamps[0];
  const to = timestamps[timestamps.length - 1];
  const lines = SERIES.flatMap((s) => (cpu[s.name]?.some((v) => v !== null) ? [{ ...s, values: cpu[s.name]! }] : []));
  const top = Math.max(...lines.flatMap((l) => l.values.map((v) => v ?? 0))) * 1.08 || 1;
  const path = (values: Array<number | null>) =>
    linePath(
      timestamps.map((time, i) => ({ time, value: values[i] ?? null })),
      (time) => ((time - from) / (to - from)) * WIDTH,
      (value) => HEIGHT - (value / top) * HEIGHT,
    );
  return (
    <figure>
      <svg role="img" aria-label={fleetChartSummary('cpu', timestamps, cpu)} viewBox={`0 0 ${WIDTH} ${HEIGHT}`} preserveAspectRatio="none" className="h-24 w-full overflow-visible border-b border-border">
        {lines.map((l) => (
          <path key={l.name} d={path(l.values)} fill="none" stroke={l.color} strokeWidth={1.75} strokeDasharray={l.dash} vectorEffect="non-scaling-stroke" />
        ))}
      </svg>
      <figcaption className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
        <span>CPU of the followed workloads, 7 days:</span>
        {lines.map((l) => (
          <span key={l.name} className="inline-flex items-center gap-1.5">
            <span aria-hidden className="w-4" style={{ borderTop: `2px ${l.dash ? 'dashed' : 'solid'} ${l.color}` }} />
            {l.label.toLowerCase()}
          </span>
        ))}
      </figcaption>
    </figure>
  );
}

export function SavingsSummary() {
  const [selected] = useSelectedClusters();
  const possible = useQuery(savingsQuery(selected));
  const verified = useQuery(verifiedSavingsQuery(selected));
  const fleet = useFleetReport(fleetQueryFor({ window: DEFAULT_FLEET_WINDOW, clusters: selected, namespaces: [] }));

  const open = possible.data;
  const done = verified.data;
  let body;
  if (!open && possible.error) {
    body = <ErrorNote error={possible.error} what="the savings" onRetry={possible.refetch} />;
  } else if (!open || (!done && verified.isPending)) {
    body = <Loading what="the savings" rows={4} />;
  } else if (open.tailorings.total === 0 && !done?.changes.length) {
    body = (
      <State kind="empty" title="Nothing to save yet">
        Once Sartor follows workloads, this shows what their requests cost too much.
      </State>
    );
  } else {
    body = (
      <div className="grid gap-4 px-4 pb-4">
        <div className="grid grid-cols-2 gap-4">
          {done ? (
            <Amount saving={verifiedSaving(done)} saved="saved and verified" spent="more since the verified changes" />
          ) : (
            !(verified.error instanceof EndpointUnavailableError) && <p className="text-13 text-muted-foreground">The verified savings couldn&apos;t be read.</p>
          )}
          <Amount saving={possibleSaving(open)} saved="more is possible" spent="more is needed" />
        </div>
        <CoverageNote coverage={done?.coverage ?? fleet.data?.coverage} />
        {fleet.data?.supported && <CPUChart report={fleet.data} />}
      </div>
    );
  }
  return (
    <Panel
      title="Savings"
      flush
      note={
        <Link to={withClusters('/savings', selected)} className="text-primary hover:underline">
          All savings
        </Link>
      }
    >
      {body}
    </Panel>
  );
}
