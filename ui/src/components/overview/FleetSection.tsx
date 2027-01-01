import { useMemo, useState } from 'react';
import type { FleetReport } from '@/lib/api';
import {
  FLEET_RESOURCES,
  FLEET_SERIES,
  FLEET_SERIES_LABELS,
  FLEET_SERIES_STYLE,
  fleetErrorTitle,
  fleetMarkers,
  fleetNotes,
  fleetProgress,
  formatStep,
  hasFleetData,
  type FleetMarker,
  type FleetProgress,
  type FleetSeriesName,
} from '@/lib/fleet';
import { cn } from '@/lib/utils';
import { ErrorNote } from '../AnalyticsNotes';
import { InlineNote, Section, Segmented } from '../detail/primitives';
import { Skeleton } from '../ops';
import { FleetChart } from './FleetChart';
import { FleetMarkers } from './FleetMarkers';

const AXIS_OPTIONS = [
  { value: 'zero', label: 'From zero' },
  { value: 'requested', label: 'Zoom to Requested' },
] as const;

function SeriesToggle({ series, on, onToggle }: { series: FleetSeriesName; on: boolean; onToggle: () => void }) {
  const { color, dash } = FLEET_SERIES_STYLE[series];
  return (
    <button
      type="button"
      aria-pressed={on}
      title={`${on ? 'Hide' : 'Show'} ${FLEET_SERIES_LABELS[series]}`}
      onClick={onToggle}
      className={cn('inline-flex items-center gap-1.5 rounded px-1 py-0.5 text-xs hover:bg-accent', on ? 'text-foreground' : 'text-muted-foreground line-through')}
    >
      <span aria-hidden className="w-4" style={{ borderTop: `${series === 'requested' ? 3 : 2}px ${dash ? 'dashed' : 'solid'} ${color}`, opacity: on ? 1 : 0.35 }} />
      {FLEET_SERIES_LABELS[series]}
    </button>
  );
}

/** How far a first load has come; a large fleet takes several answers. */
function LoadProgress({ progress }: { progress?: FleetProgress }) {
  const percent = progress ? Math.round((progress.loadedDays / Math.max(1, progress.days)) * 100) : 0;
  return (
    <div role="status" className="mb-3 text-xs text-muted-foreground">
      <div className="mb-1.5">
        {progress
          ? progress.missing.length > 0
            ? `Reading older days from the metrics backend: ${progress.loadedDays} of ${progress.days} days so far.`
            : 'Reading the last values from the metrics backend.'
          : 'Reading requests and usage from the metrics backend. The first load of a large fleet can take a minute.'}
      </div>
      <div aria-hidden className="h-1 overflow-hidden rounded-full bg-muted">
        <div className={cn('h-full rounded-full bg-info transition-[width]', !progress && 'animate-pulse')} style={{ width: `${Math.max(4, percent)}%` }} />
      </div>
    </div>
  );
}

function Notes({ report }: { report: FleetReport }) {
  const notes = fleetNotes(report);
  if (notes.length === 0) return null;
  return (
    <ul className="mt-3 space-y-0.5 text-xs text-muted-foreground">
      {notes.map((n) => (
        <li key={n}>{n}</li>
      ))}
    </ul>
  );
}

export interface FleetSectionProps {
  report?: FleetReport;
  error?: unknown;
  onRetry?: () => void;
  /** Shown because no workload has a Tailoring yet. */
  noTailorings?: boolean;
}

/** The CPU and memory totals over time, on one shared time axis. */
export function FleetSection({ report, error, onRetry, noTailorings }: FleetSectionProps) {
  const [hidden, setHidden] = useState<readonly FleetSeriesName[]>([]);
  const [axis, setAxis] = useState<(typeof AXIS_OPTIONS)[number]['value']>('zero');
  const [activeMarker, setActiveMarker] = useState<FleetMarker>();
  const markers = useMemo(() => (report ? fleetMarkers(report) : []), [report]);
  const available = FLEET_SERIES.filter((s) => s !== 'recommended' || report?.cpu?.recommended || report?.memory?.recommended);
  const visible = available.filter((s) => !hidden.includes(s));
  const progress = report && fleetProgress(report);
  const toggle = (s: FleetSeriesName) => setHidden((prev) => (prev.includes(s) ? prev.filter((x) => x !== s) : [...prev, s]));

  let body;
  if (!report) {
    body = error ? (
      <ErrorNote error={error} onRetry={onRetry} what="the fleet overview" />
    ) : (
      <>
        <LoadProgress />
        <div className="space-y-4">
          <Skeleton className="h-[230px]" />
          <Skeleton className="h-[230px]" />
        </div>
      </>
    );
  } else if (!report.supported) {
    body = <InlineNote>The metrics backend set in the Atelier does not provide totals over all workloads, so there is nothing to chart here.</InlineNote>;
  } else if (!progress && !hasFleetData(report)) {
    body = (
      <>
        <p className="py-10 text-center text-13 text-muted-foreground">No requests or usage recorded for these workloads in this window.</p>
        <Notes report={report} />
      </>
    );
  } else {
    body = (
      <>
        {progress && <LoadProgress progress={progress} />}
        <div className="mb-3 flex flex-wrap items-center gap-x-3 gap-y-1">
          {available.map((s) => (
            <SeriesToggle key={s} series={s} on={visible.includes(s)} onToggle={() => toggle(s)} />
          ))}
        </div>
        <FleetMarkers markers={markers} from={report.timestamps[0]} to={report.timestamps[report.timestamps.length - 1]} onActive={setActiveMarker} />
        <div className="space-y-4">
          {FLEET_RESOURCES.map((name) => {
            const data = report[name];
            return data ? (
              <FleetChart
                key={name}
                resource={name}
                timestamps={report.timestamps}
                data={data}
                visible={visible}
                zoomed={axis === 'requested'}
                missing={progress?.missing}
                markers={markers}
                activeMarker={activeMarker}
              />
            ) : null;
          })}
        </div>
        {report.errors.length > 0 && (
          <InlineNote className="mt-3">
            Some values could not be read: {fleetErrorTitle(report.errors)}.
            {report.errors[0].message && <span className="block font-mono text-xs text-muted-foreground">{report.errors[0].message}</span>}
          </InlineNote>
        )}
        {error ? <InlineNote className="mt-3">The last refresh failed, so this can be out of date: {error instanceof Error ? error.message : String(error)}</InlineNote> : null}
        <Notes report={report} />
      </>
    );
  }

  return (
    <Section
      id="fleet"
      title="Requests and usage"
      description={
        noTailorings
          ? 'There are no numbers for managed workloads yet, so this shows all workloads.'
          : `Totals over all replicas${report?.supported ? `, one point per ${formatStep(report.stepSeconds)}; usage is the average in between` : ''}.`
      }
      actions={report?.supported ? <Segmented label="Vertical axis" options={AXIS_OPTIONS} value={axis} onChange={setAxis} /> : undefined}
    >
      {body}
    </Section>
  );
}
