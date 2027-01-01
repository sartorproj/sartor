import { CartesianGrid, ComposedChart, Line, LineChart, ReferenceLine, ResponsiveContainer, Tooltip, XAxis, YAxis } from 'recharts';
import { isFiniteNumber } from '@/lib/format';
import { formatCpu } from '@/lib/resourceUnits';
import { checkRows, dayText, forecastState, hourTicks, loadRows, percent, type CheckRow, type LoadRow } from '@/lib/scalingForecast';
import { niceScale } from '@/lib/usageSeries';
import type { Schemas } from '@/lib/v2/client';
import { LegendItem } from './primitives';

const MEASURED = 'var(--color-chart-usage)';
const FORECAST = 'var(--color-chart-4)';
const EXTRA = 'var(--color-warn)';
const MARGIN = { top: 10, right: 12, bottom: 0, left: 0 };
const AXIS = { tickLine: false, axisLine: false, tick: { fontSize: 12, fill: 'var(--color-muted-foreground)' } } as const;
const LINE = { dot: false, isAnimationActive: false, strokeWidth: 1.75 } as const;

const timeText = (time: number) => new Date(time).toLocaleString(undefined, { weekday: 'short', hour: '2-digit', minute: '2-digit' });

function tickText(time: number) {
  const at = new Date(time);
  return at.getHours() === 0 ? at.toLocaleDateString(undefined, { weekday: 'short', day: 'numeric' }) : at.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
}

function Tip({ title, rows }: { title: string; rows: Array<[label: string, value: string | undefined, color?: string]> }) {
  return (
    <div className="rounded-md border border-border bg-popover px-3 py-2 text-xs shadow-xl">
      <div className="mb-1.5 font-medium text-foreground">{title}</div>
      {rows.map(
        ([label, value, color]) =>
          value !== undefined && (
            <div key={label} className="flex items-center justify-between gap-4">
              <span className="flex items-center gap-1.5 text-muted-foreground">
                {color && <span aria-hidden className="h-2 w-2 rounded-sm" style={{ background: color }} />}
                {label}
              </span>
              <span className="font-mono text-foreground">{value}</span>
            </div>
          ),
      )}
    </div>
  );
}

const shown = (value: number | null | undefined, format: (v: number) => string) => (isFiniteNumber(value) ? format(value) : undefined);

export function LoadChart({ series, now }: { series: Schemas['ScalingForecastSeries']; /** In milliseconds. */ now: number }) {
  const rows = loadRows(series);
  const domain: [number, number] = [rows[0].time, rows[rows.length - 1].time];
  const ticks = hourTicks(domain[0], domain[1], 6);
  const load = niceScale(Math.max(0, ...rows.flatMap((r) => [r.measured ?? 0, r.forecast ?? 0])), 1, 4);
  const { minReplicas: min, maxReplicas: max } = series;
  const pods = [0, ...rows.flatMap((r) => [r.measuredPods ?? 0, r.forecastPods ?? 0])];
  const highest = Math.max(1, ...pods, max ?? 0);
  const bounds = [...new Set([min, max].filter(isFiniteNumber))];
  const x = { dataKey: 'time', type: 'number', scale: 'time', domain, ticks } as const;
  const nowLine = now > domain[0] && now < domain[1] && <ReferenceLine x={now} stroke="var(--color-muted-foreground)" label={{ value: 'now', position: 'insideTopRight', fontSize: 12, fill: 'var(--color-muted-foreground)' }} />;
  const tooltip = ({ active, payload }: { active?: boolean; payload?: ReadonlyArray<{ payload?: LoadRow }> }) => {
    const row = payload?.[0]?.payload;
    if (!active || !row) return null;
    return (
      <Tip
        title={timeText(row.time)}
        rows={[
          ['Measured', shown(row.measured, formatCpu), MEASURED],
          ['Forecast', shown(row.forecast, formatCpu), FORECAST],
          ['Pods for the load', shown(row.measuredPods, String), MEASURED],
          ['Pods by the forecast', shown(row.forecastPods, String), FORECAST],
        ]}
      />
    );
  };
  return (
    <>
      <div className="mb-2 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
        <LegendItem color={MEASURED} label="Measured" />
        <LegendItem color={FORECAST} kind="dash" label="Forecast" />
      </div>
      <div className="h-[220px] w-full" role="img" aria-label={`Measured and forecast CPU load, at most ${formatCpu(Math.max(...rows.map((r) => Math.max(r.measured ?? 0, r.forecast ?? 0))))}`}>
        <ResponsiveContainer width="100%" height="100%">
          <ComposedChart data={rows} margin={MARGIN} syncId="scaling-forecast">
            <CartesianGrid vertical={false} strokeDasharray="3 3" stroke="var(--color-border)" />
            <XAxis {...x} {...AXIS} tickFormatter={tickText} minTickGap={24} height={24} />
            <YAxis {...AXIS} domain={load.domain} ticks={load.ticks} tickFormatter={formatCpu} width={56} />
            <Tooltip content={tooltip} cursor={{ stroke: 'var(--color-border)' }} />
            {nowLine}
            <Line {...LINE} dataKey="measured" stroke={MEASURED} />
            <Line {...LINE} dataKey="forecast" stroke={FORECAST} strokeDasharray="5 4" />
          </ComposedChart>
        </ResponsiveContainer>
      </div>
      <div className="mt-3 text-xs text-muted-foreground">
        <span className="font-semibold text-foreground">Pods needed</span>
        {bounds.length > 0 && <span className="text-muted-foreground"> · {[isFiniteNumber(min) && `minimum ${min}`, isFiniteNumber(max) && `maximum ${max}`].filter(Boolean).join(', ')}</span>}
        <span className="text-muted-foreground"> · the forecast asks for them early, so that they are ready in time</span>
      </div>
      <div className="h-[110px] w-full" role="img" aria-label="Pods needed for the measured load and by the forecast">
        <ResponsiveContainer width="100%" height="100%">
          <LineChart data={rows} margin={{ ...MARGIN, bottom: 6 }} syncId="scaling-forecast">
            <XAxis {...x} hide />
            <YAxis {...AXIS} domain={[0, Math.ceil(highest * 1.1)]} ticks={[...new Set([0, ...bounds])].sort((a, b) => a - b)} allowDecimals={false} width={56} />
            <Tooltip content={tooltip} cursor={{ stroke: 'var(--color-border)' }} />
            {bounds.map((y) => (
              <ReferenceLine key={y} y={y} stroke="var(--color-muted-foreground)" strokeDasharray="2 3" />
            ))}
            {nowLine}
            <Line {...LINE} type="stepAfter" dataKey="measuredPods" stroke={MEASURED} />
            <Line {...LINE} type="stepAfter" dataKey="forecastPods" stroke={FORECAST} strokeDasharray="5 4" />
          </LineChart>
        </ResponsiveContainer>
      </div>
    </>
  );
}

export function ChecksChart({ checks }: { checks: Schemas['ScalingForecastSeries']['checks'] }) {
  const rows = checkRows(checks);
  const scale = niceScale(Math.max(...rows.flatMap((r) => [r.error ?? 0, r.extra ?? 0, r.errorLimit ?? 0, r.extraLimit ?? 0])), 1, 4);
  const tooltip = ({ active, payload }: { active?: boolean; payload?: ReadonlyArray<{ payload?: CheckRow }> }) => {
    const row = payload?.[0]?.payload;
    if (!active || !row?.check) return null;
    return (
      <Tip
        title={dayText(row.time)}
        rows={[
          ['Result', forecastState(row.check.state).label],
          ['Average error', shown(row.error, percent), FORECAST],
          ['Its limit', shown(row.errorLimit, percent)],
          ['Extra pod hours', shown(row.extra, percent), EXTRA],
          ['Their limit', shown(row.extraLimit, percent)],
        ]}
      />
    );
  };
  const dot = (color: string) => (rows.length < 20 ? { r: 2, fill: color, strokeWidth: 0 } : false);
  return (
    <>
      <div className="mb-2 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
        <LegendItem color={FORECAST} label="Average error" />
        <LegendItem color={FORECAST} kind="dash" label="Its limit" />
        <LegendItem color={EXTRA} label="Extra pod hours" />
        <LegendItem color={EXTRA} kind="dash" label="Their limit" />
      </div>
      <div className="h-[170px] w-full" role="img" aria-label="Average error and extra pod hours of each check. The table below has the values.">
        <ResponsiveContainer width="100%" height="100%">
          <LineChart data={rows} margin={MARGIN}>
            <CartesianGrid vertical={false} strokeDasharray="3 3" stroke="var(--color-border)" />
            <XAxis {...AXIS} dataKey="time" type="number" scale="time" domain={['dataMin', 'dataMax']} tickFormatter={dayText} minTickGap={40} height={24} />
            <YAxis {...AXIS} domain={[Math.min(0, ...rows.map((r) => r.extra ?? 0)), scale.domain[1]]} ticks={scale.ticks} tickFormatter={(v: number) => `${v}%`} width={56} />
            <Tooltip content={tooltip} cursor={{ stroke: 'var(--color-border)' }} />
            <Line {...LINE} type="stepAfter" dataKey="errorLimit" stroke={FORECAST} strokeWidth={1} strokeDasharray="4 4" strokeOpacity={0.7} />
            <Line {...LINE} type="stepAfter" dataKey="extraLimit" stroke={EXTRA} strokeWidth={1} strokeDasharray="4 4" strokeOpacity={0.7} />
            <Line {...LINE} dataKey="error" stroke={FORECAST} dot={dot(FORECAST)} />
            <Line {...LINE} dataKey="extra" stroke={EXTRA} dot={dot(EXTRA)} />
          </LineChart>
        </ResponsiveContainer>
      </div>
    </>
  );
}
