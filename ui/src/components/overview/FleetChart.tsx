import { Area, CartesianGrid, ComposedChart, Line, ReferenceArea, ReferenceLine, ResponsiveContainer, Tooltip, XAxis, YAxis } from 'recharts';
import type { FleetResource } from '@/lib/api';
import {
  FLEET_RESOURCE_LABELS,
  FLEET_SERIES,
  FLEET_SERIES_LABELS,
  FLEET_SERIES_STYLE,
  fleetChartRows,
  fleetChartSummary,
  fleetMax,
  fleetUnit,
  formatDay,
  formatFleetAmount,
  formatFleetTick,
  fullScale,
  markerLabel,
  markerTone,
  requestedScale,
  type FleetChartRow,
  type FleetMarker,
  type FleetResourceName,
  type FleetSeriesName,
} from '@/lib/fleet';
import { formatPercent, percentOf } from '@/lib/analytics';
import { isFiniteNumber, TONE_TEXT, type Tone } from '@/lib/format';
import { dayTicks } from '@/lib/usageSeries';
import { cn } from '@/lib/utils';
import { PLOT_RIGHT, Y_AXIS_WIDTH } from './plot';

const CHART_HEIGHT = 230;
const MARGIN = { top: 4, right: PLOT_RIGHT, bottom: 0, left: 0 };

/** Beyond this, the marker lines are faint so that they do not hide the series. */
const MANY_MARKERS = 15;

const MARKER_COLOR: Record<Tone, string> = {
  good: 'var(--color-good)',
  warn: 'var(--color-warn)',
  bad: 'var(--color-bad)',
  info: 'var(--color-info)',
  neutral: 'var(--color-muted-foreground)',
};

interface FleetTooltipProps {
  resource: FleetResourceName;
  row: FleetChartRow;
  visible: readonly FleetSeriesName[];
  marker?: FleetMarker;
}

function FleetTooltip({ resource, row, visible, marker }: FleetTooltipProps) {
  const used = isFiniteNumber(row.usage) && isFiniteNumber(row.requested) ? percentOf(row.usage, row.requested) : undefined;
  return (
    <div className="rounded-md border border-border bg-popover px-3 py-2 text-xs shadow-xl">
      <div className="mb-1.5 font-medium text-foreground">
        {new Date(row.timestamp * 1000).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })}
      </div>
      {visible.map((s) => (
        <div key={s} className="flex items-center justify-between gap-4">
          <span className="flex items-center gap-1.5 text-muted-foreground">
            <span aria-hidden className="h-2 w-2 rounded-sm" style={{ background: FLEET_SERIES_STYLE[s].color }} />
            {FLEET_SERIES_LABELS[s]}
          </span>
          <span className="font-mono text-foreground">{isFiniteNumber(row[s]) ? formatFleetAmount(resource, row[s]) : 'no data'}</span>
        </div>
      ))}
      {used !== undefined && <div className="mt-1 border-t border-border pt-1 text-muted-foreground">{formatPercent(used)} of requests used</div>}
      {marker && <div className={cn('mt-1 border-t border-border pt-1', TONE_TEXT[markerTone(marker, resource)])}>Merge: {markerLabel(marker, resource)}</div>}
    </div>
  );
}

export interface FleetChartProps {
  resource: FleetResourceName;
  timestamps: number[];
  data: FleetResource;
  visible: readonly FleetSeriesName[];
  /** Fit the axis to the requested total instead of starting at zero. */
  zoomed: boolean;
  /** Spans that are still being read, in Unix seconds. */
  missing?: Array<[number, number]>;
  markers?: FleetMarker[];
  activeMarker?: FleetMarker;
}

/** Totals of one resource over time. Requested is the strongest line: a merged change shows as a step in it. */
export function FleetChart({ resource, timestamps, data, visible, zoomed, missing = [], markers = [], activeMarker }: FleetChartProps) {
  const rows = fleetChartRows(timestamps, data);
  const unit = fleetUnit(resource, fleetMax(data, visible));
  const fitted = zoomed ? requestedScale(data, unit) : undefined;
  const { domain, ticks } = fitted ?? fullScale(data, visible, unit);
  const from = timestamps[0];
  const to = timestamps[timestamps.length - 1];
  const days = dayTicks(from, to);
  const title = FLEET_RESOURCE_LABELS[resource];
  const shows = (s: FleetSeriesName) => visible.includes(s);
  const step = timestamps.length > 1 ? timestamps[1] - timestamps[0] : 0;

  return (
    <figure className="min-w-0">
      <figcaption className="mb-1 flex flex-wrap items-baseline gap-x-2 text-13">
        <span className="font-semibold text-foreground">{title}</span>
        <span className="text-muted-foreground">{unit.label}</span>
        {fitted && fitted.domain[0] > 0 && (
          <span className="text-warn">Axis starts at {formatFleetAmount(resource, fitted.domain[0], unit)}, not at zero</span>
        )}
      </figcaption>
      <div role="img" aria-label={fleetChartSummary(resource, timestamps, data)} style={{ height: CHART_HEIGHT }} className="w-full">
        <ResponsiveContainer width="100%" height="100%">
          <ComposedChart data={rows} margin={MARGIN} syncId="fleet" syncMethod="value" accessibilityLayer={false}>
            <CartesianGrid vertical={false} strokeDasharray="3 3" stroke="var(--color-border)" />
            <XAxis
              dataKey="timestamp"
              type="number"
              scale="time"
              domain={[from, to]}
              ticks={days.length > 0 ? days : undefined}
              tickFormatter={formatDay}
              tickLine={false}
              axisLine={false}
              minTickGap={24}
              height={24}
              tick={{ fontSize: 12, fill: 'var(--color-muted-foreground)' }}
            />
            <YAxis
              domain={domain}
              ticks={ticks}
              interval={0}
              allowDataOverflow
              tickFormatter={(v: number) => formatFleetTick(v, unit)}
              tickLine={false}
              axisLine={false}
              width={Y_AXIS_WIDTH}
              tick={{ fontSize: 12, fill: 'var(--color-muted-foreground)' }}
            />
            <Tooltip
              cursor={{ stroke: 'var(--color-border)' }}
              isAnimationActive={false}
              content={({ active, label }: { active?: boolean; label?: unknown }) => {
                const row = active ? rows.find((r) => r.timestamp === label) : undefined;
                return row ? <FleetTooltip resource={resource} row={row} visible={FLEET_SERIES.filter(shows)} marker={markers.find((m) => Math.abs(m.time - row.timestamp) <= step / 2)} /> : null;
              }}
            />
            {missing.map(([x1, x2]) => (
              <ReferenceArea key={x1} x1={x1} x2={x2} fill="var(--color-muted)" fillOpacity={0.8} stroke="none" />
            ))}
            {markers.map((m) => (
              <ReferenceLine
                key={m.time}
                x={m.time}
                stroke={MARKER_COLOR[markerTone(m)]}
                strokeDasharray={m === activeMarker ? undefined : '2 3'}
                strokeOpacity={m === activeMarker ? 1 : markers.length > MANY_MARKERS ? 0.25 : 0.6}
                strokeWidth={m === activeMarker ? 1.75 : 1}
              />
            ))}
            {shows('usage') && (
              <Area dataKey="usage" type="monotone" stroke={FLEET_SERIES_STYLE.usage.color} fill={FLEET_SERIES_STYLE.usage.color} fillOpacity={0.12} strokeWidth={1.5} dot={false} activeDot={{ r: 3 }} isAnimationActive={false} />
            )}
            {shows('limits') && (
              <Line dataKey="limits" type="stepAfter" stroke={FLEET_SERIES_STYLE.limits.color} strokeDasharray={FLEET_SERIES_STYLE.limits.dash} strokeWidth={1.25} dot={false} activeDot={{ r: 3 }} isAnimationActive={false} />
            )}
            {shows('recommended') && (
              <Line dataKey="recommended" type="stepAfter" stroke={FLEET_SERIES_STYLE.recommended.color} strokeWidth={1.5} dot={false} activeDot={{ r: 3 }} isAnimationActive={false} />
            )}
            {shows('requested') && (
              <Area dataKey="requested" type="stepAfter" stroke={FLEET_SERIES_STYLE.requested.color} fill={FLEET_SERIES_STYLE.requested.color} fillOpacity={0.05} strokeWidth={2.25} dot={false} activeDot={{ r: 3.5 }} isAnimationActive={false} />
            )}
          </ComposedChart>
        </ResponsiveContainer>
      </div>
    </figure>
  );
}
