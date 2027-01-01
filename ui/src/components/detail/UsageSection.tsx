import { useState, type ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import {
  CartesianGrid,
  ComposedChart,
  Line,
  LineChart,
  ReferenceArea,
  ReferenceDot,
  ReferenceLine,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
  Area,
} from 'recharts';
import type { UsagePoint } from '@/lib/api';
import type { WorkloadRef } from '@/lib/paths';
import { apiV2 } from '@/lib/v2/api';
import { isFiniteNumber } from '@/lib/format';
import { computeYDomain, describeForecast, forecastSeries, withForecast, type ChartRow } from '@/lib/metricsChart';
import { formatCpu, formatMemoryBytes, formatRatio, memoryUnitFor, seriesToBase, GIB, MIB, type MemoryUnit, type Resource } from '@/lib/resourceUnits';
import { isJobKind } from '@/lib/runningTime';
import { formatReplicaBounds } from '@/lib/scaling';
import { NEWER_SERVER_NOTE, RESOURCE_LABELS, windowText, type AutoscalerContext, type ContainerResources } from '@/lib/tailoringDetail';
import {
  USAGE_VIEWS,
  USAGE_VIEW_LABELS,
  dayTicks,
  layoutLineLabels,
  median,
  niceScale,
  peak,
  pointsFor,
  projectPods,
  quantile,
  singlePoints,
  supportsAggregation,
  usageChartRows,
  withGaps,
  type UsageView,
  rateWindowText,
} from '@/lib/usageSeries';
import { cn } from '@/lib/utils';
import { Button } from '../ui/button';
import { CompactSelect, InlineNote, LegendItem, Section, Segmented } from './primitives';
import { DEFAULT_USAGE_WINDOW, USAGE_WINDOWS, errorMessage, usageQueryOptions } from './usageQueries';

const CHART_HEIGHT = 300;
const PODS_HEIGHT = 96;
const MARGIN = { top: 14, right: 140, bottom: 0, left: 0 };
const COMPACT_MARGIN = { ...MARGIN, right: 8 };
/** Below this chart width the line labels move from the right of the plot to a list under it. */
const COMPACT_WIDTH = 560;
const X_AXIS_HEIGHT = 24;

const VIEW_COLOR: Record<UsageView, string> = {
  max: 'var(--color-busiest)',
  avg: 'var(--color-info)',
  sum: 'var(--color-chart-usage)',
};

const RESOURCE_OPTIONS = [
  { value: 'cpu', label: 'CPU' },
  { value: 'memory', label: 'Memory' },
] as const;

const VIEW_OPTIONS = USAGE_VIEWS.map((v) => ({ value: v, label: USAGE_VIEW_LABELS[v] }));

export const LEGACY_USAGE_NOTE = `This server reports only the busiest pod. Average per pod, Total and pod counts: ${NEWER_SERVER_NOTE.charAt(0).toLowerCase()}${NEWER_SERVER_NOTE.slice(1)}`;

interface RefLine {
  key: string;
  label: string;
  sub: string;
  value: number;
  color: string;
  dash: string;
}

function runDot(timestamps: Set<number>, color: string) {
  return ({ cx, cy, payload }: { cx?: number; cy?: number; payload?: { timestamp: number } }) =>
    payload && timestamps.has(payload.timestamp) ? <circle key={payload.timestamp} cx={cx} cy={cy} r={2} fill={color} /> : null;
}

const toBase = (resource: Resource, points: UsagePoint[]) => points.map((p) => ({ timestamp: p.timestamp, value: seriesToBase(resource, p.value) }));

function rangeText(values: number[]): string | undefined {
  const finite = values.filter(isFiniteNumber);
  if (finite.length === 0) return undefined;
  const lo = Math.min(...finite);
  const hi = Math.max(...finite);
  return lo === hi ? `${lo}` : `${lo}–${hi}`;
}

/** Recharts passes the line's (or area's) box; the label sits right of the plot, nudged by dy. */
function sideLabel(text: string, sub: string | undefined, color: string, dy: number) {
  return function SideLabel(props: { viewBox?: { x?: number; y?: number; width?: number; height?: number } }) {
    const vb = props.viewBox ?? {};
    const x = (vb.x ?? 0) + (vb.width ?? 0) + 8;
    const y = (vb.y ?? 0) + (vb.height ?? 0) / 2 + dy;
    return (
      <g>
        <text x={x} y={sub ? y - 2 : y + 4} fill={color} fontSize={12} fontWeight={600}>
          {text}
        </text>
        {sub && (
          <text x={x} y={y + 11} fill="var(--color-muted-foreground)" fontSize={12} fontFamily="var(--font-mono, monospace)">
            {sub}
          </text>
        )}
      </g>
    );
  };
}

function timeTick(window: string) {
  const long = /^(\d+)h$/.test(window) && Number(window.slice(0, -1)) >= 48;
  return (t: number) => {
    const d = new Date(t * 1000);
    if (!long) return d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
    return `${d.toLocaleDateString(undefined, { weekday: 'short' })} ${d.getDate()} ${d.toLocaleDateString(undefined, { month: 'short' })}`;
  };
}

function Stat({ label, value, color }: { label: string; value: string; color?: string }) {
  return (
    <div className="min-w-0 flex-1 basis-[9.5rem] bg-card px-3.5 py-2.5">
      <div className="truncate text-xs text-muted-foreground">{label}</div>
      <div className="mt-0.5 font-mono text-base tabular-nums text-foreground" style={color ? { color } : undefined}>
        {value}
      </div>
    </div>
  );
}

export interface UsageSectionProps {
  target: WorkloadRef;
  containers: ContainerResources[];
  ctx: AutoscalerContext;
}

export function UsageSection({ target, containers, ctx }: UsageSectionProps) {
  const names = containers.map((c) => c.name);
  const [picked, setPicked] = useState<string | undefined>(undefined);
  const [resource, setResource] = useState<Resource>('cpu');
  const [view, setView] = useState<UsageView>('max');
  const [window, setWindow] = useState<string>(DEFAULT_USAGE_WINDOW);
  const [forecastOn, setForecastOn] = useState(false);
  const [chartWidth, setChartWidth] = useState(0);
  const compact = chartWidth > 0 && chartWidth < COMPACT_WIDTH;
  const margin = compact ? COMPACT_MARGIN : MARGIN;
  const container = picked !== undefined && names.includes(picked) ? picked : names[0];
  const c = containers.find((x) => x.name === container);
  const has = container !== undefined;

  const maxQ = useQuery({ ...usageQueryOptions(target, container ?? '', resource, 'max', window), enabled: has });
  const supported = supportsAggregation(maxQ.data);
  const avgQ = useQuery({ ...usageQueryOptions(target, container ?? '', resource, 'avg', window), enabled: has && supported });
  const sumQ = useQuery({ ...usageQueryOptions(target, container ?? '', resource, 'sum', window), enabled: has && supported && view === 'sum' });
  const activeView: UsageView = supported ? view : 'max';
  const forecastQ = useQuery({
    queryKey: ['v2', 'forecast', target, container, resource, window],
    queryFn: () => apiV2.getForecast(target, container ?? '', resource, window),
    enabled: has && forecastOn && activeView === 'max',
    retry: false,
    staleTime: 5 * 60_000,
  });

  const maxPts = toBase(resource, pointsFor(maxQ.data, 'max'));
  const avgPts = toBase(resource, pointsFor(avgQ.data, 'avg'));
  const sumPts = toBase(resource, pointsFor(sumQ.data, 'sum'));
  const pods = maxQ.data?.podCount.length ? maxQ.data.podCount : (avgQ.data?.podCount ?? []);

  const reqField = resource === 'cpu' ? 'cpuRequest' : 'memoryRequest';
  const limField = resource === 'cpu' ? 'cpuLimit' : 'memoryLimit';
  const curReq = c?.current[reqField];
  const recReq = c?.recommended[reqField];
  const limit = c?.recommended[limField] ?? c?.current[limField];
  const limitIsRecommended = c?.recommended[limField] !== undefined;
  const p95 = c?.p95[resource];
  const p99 = c?.p99[resource];
  const top = peak(maxPts);
  const unit: MemoryUnit = memoryUnitFor(curReq, recReq, limit, top?.value, p99);
  const fmt = (v: number | undefined) => (v === undefined ? 'no data' : resource === 'cpu' ? formatCpu(v) : formatMemoryBytes(v, unit));

  const hpa = ctx.horizontal.find((h) => h.targets.some((t) => t.resource === 'cpu' && isFiniteNumber(t.percent)));
  const projected =
    resource === 'cpu' && containers.length === 1 && hpa
      ? projectPods({
          avg: avgPts,
          pods,
          request: recReq,
          targetPercent: hpa.targets.find((t) => t.resource === 'cpu')?.percent,
          min: hpa.min,
          max: hpa.max,
        })
      : [];

  const gaps = maxQ.data?.gaps ?? [];
  const usageRows = usageChartRows({
    max: maxPts,
    avg: activeView !== 'sum' ? avgPts : [],
    sum: activeView === 'sum' ? sumPts : [],
    pods,
    projectedPods: projected,
    perPodRequest: curReq,
  });
  const gapRows = gaps.length > 0 ? withGaps(usageRows, gaps) : undefined;
  const rows = (gapRows ?? usageRows) as unknown as ChartRow[];
  const lineOf = (view: UsageView) =>
    gapRows ? { dataKey: `${view}Line`, dot: runDot(singlePoints(gapRows, view), VIEW_COLOR[view]) } : { dataKey: view, dot: false, connectNulls: true };

  const forecastResponse = forecastOn && activeView === 'max' && !forecastQ.error ? forecastQ.data : undefined;
  const forecast = forecastResponse
    ? forecastSeries(
        {
          history: forecastResponse.history.map((p) => ({ ...p, value: seriesToBase(resource, p.value) })),
          forecast: forecastResponse.forecast.map((p) => ({
            ...p,
            value: seriesToBase(resource, p.value),
            lower: seriesToBase(resource, p.lower),
            upper: seriesToBase(resource, p.upper),
          })),
        },
        top && maxPts.length > 0 ? maxPts[maxPts.length - 1] : undefined,
      )
    : undefined;
  const forecastShown = !!forecast && forecast.rows.length > 0;
  const { data, xDomain } = withForecast(rows, forecastShown ? forecast.rows : undefined);
  const xExtent: [number, number] | undefined = xDomain ?? (data.length > 0 ? [data[0].timestamp, data[data.length - 1].timestamp] : undefined);

  const perPod = activeView !== 'sum';
  const lines: RefLine[] = [];
  if (perPod) {
    if (curReq !== undefined)
      lines.push({ key: 'current', label: 'Current request', sub: fmt(curReq), value: curReq, color: 'var(--color-muted-foreground)', dash: '6 4' });
    if (recReq !== undefined)
      lines.push({ key: 'recommended', label: 'Recommended request', sub: fmt(recReq), value: recReq, color: 'var(--color-good)', dash: '0' });
    if (limit !== undefined)
      lines.push({
        key: 'limit',
        label: limitIsRecommended ? 'Recommended limit' : 'Current limit',
        sub: `${fmt(limit)}${limitIsRecommended && c?.current[limField] === undefined ? ' · new' : ''}`,
        value: limit,
        color: 'var(--color-warn)',
        dash: '2 3',
      });
  }
  const band = activeView === 'max' && p95 !== undefined && p99 !== undefined ? { y1: Math.min(p95, p99), y2: Math.max(p95, p99) } : undefined;

  const main = activeView === 'max' ? maxPts : activeView === 'avg' ? avgPts : sumPts;
  const domainValues = [
    ...main.map((p) => p.value),
    ...(activeView === 'max' ? avgPts.map((p) => p.value) : []),
    ...lines.map((l) => l.value),
    ...(band ? [band.y1, band.y2] : []),
    ...(activeView === 'sum' ? data.map((r) => r.requestedTotal as number | undefined) : []),
    ...(forecastShown ? forecast.rows.flatMap((r) => [r.forecast, ...(r.forecastRange ?? [])]) : []),
  ];
  const unitSize = resource === 'memory' ? (unit === 'Mi' ? MIB : unit === 'Gi' ? GIB : GIB * 1024) : 1;
  const { domain: yDomain, ticks: yTicks } = niceScale(computeYDomain(domainValues)[1], unitSize, 5);
  const plotHeight = CHART_HEIGHT - margin.top - margin.bottom - X_AXIS_HEIGHT;
  const slots = new Map(
    layoutLineLabels(
      [...lines.map((l) => ({ key: l.key, value: l.value })), ...(band ? [{ key: 'band', value: (band.y1 + band.y2) / 2 }] : [])],
      yDomain,
      plotHeight,
    ).map((s) => [s.key, s.dy]),
  );

  const viewLoading = activeView === 'avg' ? avgQ.isLoading : activeView === 'sum' ? sumQ.isLoading : false;
  const viewError = activeView === 'avg' ? avgQ.error : activeView === 'sum' ? sumQ.error : undefined;
  const xTicks = xExtent ? dayTicks(xExtent[0], xExtent[1]) : [];
  const tick = timeTick(window);

  // Stats, all in base units.
  const busiestMedian = median(maxPts.map((p) => p.value));
  const averageMedian = median(avgPts.map((p) => p.value));
  const baseline = averageMedian ?? busiestMedian;
  const p99Series = quantile((avgPts.length > 0 ? avgPts : maxPts).map((p) => p.value), 0.99);
  const scalingView = ctx.scaling?.containers.find((s) => s.name === container)?.[resource];
  const peakToBaseline = scalingView?.peakToBaseline
    ? Number(scalingView.peakToBaseline)
    : p99Series !== undefined && baseline
      ? p99Series / baseline
      : undefined;
  const spiky = scalingView?.spiky ?? (isFiniteNumber(peakToBaseline) && peakToBaseline >= 2);

  const rate = supported ? rateWindowText(maxQ.data?.rateWindow) : undefined;
  const description = `${RESOURCE_LABELS[resource]} ${resource === 'memory' ? 'working set' : 'usage'}, ${windowText(window)}${rate ? `, ${rate}` : ''}.`;

  const forecastInfo = describeForecast(forecastQ.data);
  const h = ctx.horizontal[0];
  const podsMax = Math.max(1, ...pods.map((p) => p.value), ...projected.map((p) => p.value), ...(isFiniteNumber(h?.max) ? [h.max] : []));
  const podLines = [
    ...(isFiniteNumber(h?.min) ? [{ key: 'min', value: h.min, label: `${h.kind} min ${h.min}` }] : []),
    ...(isFiniteNumber(h?.max) && h.max !== h.min ? [{ key: 'max', value: h.max, label: `${h.kind} max ${h.max}` }] : []),
  ];
  const podTicks = [...new Set([0, ...podLines.map((l) => l.value), Math.max(0, ...pods.map((p) => p.value))])].sort((a, b) => a - b);
  const podSlots = new Map(layoutLineLabels(podLines, [0, Math.ceil(podsMax * 1.15)], PODS_HEIGHT - 16, 14).map((s) => [s.key, s.dy]));

  if (!has) {
    return (
      <Section id="usage" title="Usage">
        <p className="text-13 text-muted-foreground">The last analysis has no containers to chart.</p>
      </Section>
    );
  }

  const tooltip = ({ active, label }: { active?: boolean; label?: unknown }) => {
    if (!active || typeof label !== 'number') return null;
    const row = data.find((r) => r.timestamp === label) as Record<string, unknown> | undefined;
    if (!row) return null;
    const entries: Array<[string, string, string]> = [];
    const add = (key: string, name: string, color: string, format: (v: number) => string = fmt) => {
      const v = row[key];
      if (isFiniteNumber(v)) entries.push([name, format(v), color]);
    };
    add(activeView, USAGE_VIEW_LABELS[activeView], VIEW_COLOR[activeView]);
    if (activeView === 'max') add('avg', USAGE_VIEW_LABELS.avg, VIEW_COLOR.avg);
    if (activeView === 'sum') add('requestedTotal', 'Requested (request × pods)', 'var(--color-muted-foreground)');
    add('forecast', 'Forecast', VIEW_COLOR.max);
    add('pods', 'Pods', 'var(--color-muted-foreground)', String);
    add('projectedPods', 'Pods at recommended', 'var(--color-good)', String);
    return (
      <div className="rounded-md border border-border bg-popover px-3 py-2 text-xs shadow-xl">
        <div className="mb-1.5 font-medium text-foreground">
          {new Date(label * 1000).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })}
        </div>
        {entries.map(([name, value, color]) => (
          <div key={name} className="flex items-center justify-between gap-4">
            <span className="flex items-center gap-1.5 text-muted-foreground">
              <span aria-hidden className="h-2 w-2 rounded-sm" style={{ background: color }} />
              {name}
            </span>
            <span className="font-mono text-foreground">{value}</span>
          </div>
        ))}
      </div>
    );
  };

  let body: ReactNode;
  if (maxQ.isLoading) {
    body = <div className="h-[300px] animate-pulse rounded-md bg-muted/60" aria-label="Loading usage" />;
  } else if (maxQ.error) {
    body = (
      <div role="alert" className="flex h-[200px] flex-col items-center justify-center gap-2 text-13">
        <p className="text-bad [overflow-wrap:anywhere]">Could not load usage: {errorMessage(maxQ.error)}</p>
        <Button variant="outline" size="sm" className="h-7 text-xs" onClick={() => maxQ.refetch()}>
          Retry
        </Button>
      </div>
    );
  } else if (maxPts.length === 0) {
    body = (
      <div className="flex h-[160px] items-center justify-center px-6 text-center text-13 text-muted-foreground">
        No {resource === 'cpu' ? 'CPU' : 'memory'} samples for container {container || '(unnamed)'} in the {windowText(window) ?? 'window'}. The pods may
        not have run, or the metrics source has no data for them.
      </div>
    );
  } else if (viewLoading) {
    body = <div className="h-[300px] animate-pulse rounded-md bg-muted/60" aria-label="Loading usage" />;
  } else if (viewError) {
    body = (
      <div role="alert" className="flex h-[160px] flex-col items-center justify-center gap-2 text-13">
        <p className="text-bad [overflow-wrap:anywhere]">
          Could not load the {USAGE_VIEW_LABELS[activeView].toLowerCase()} series: {errorMessage(viewError)}
        </p>
        <Button variant="outline" size="sm" className="h-7 text-xs" onClick={() => (activeView === 'sum' ? sumQ.refetch() : avgQ.refetch())}>
          Retry
        </Button>
      </div>
    );
  } else if (main.length === 0) {
    body = (
      <p className="flex h-[160px] items-center justify-center text-13 text-muted-foreground">
        The server sent no {USAGE_VIEW_LABELS[activeView].toLowerCase()} samples for this window.
      </p>
    );
  } else {
    body = (
      <>
        <div className="mb-2 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
          <LegendItem color={VIEW_COLOR[activeView]} label={activeView === 'sum' ? 'Total, all pods' : USAGE_VIEW_LABELS[activeView]} />
          {activeView === 'max' && avgPts.length > 0 && <LegendItem color={VIEW_COLOR.avg} label="Average per pod" />}
          {band && <LegendItem color={VIEW_COLOR.max} kind="band" label="Busiest pod P95–P99, last analysis" />}
          {activeView === 'sum' && pods.length > 0 && curReq !== undefined && (
            <LegendItem color="var(--color-muted-foreground)" kind="dash" label="Requested (current request × pods)" />
          )}
          {forecastShown && (
            <LegendItem color={VIEW_COLOR.max} kind="dash" label={forecastInfo.model ? `Forecast (${forecastInfo.model})` : 'Forecast'} />
          )}
        </div>
        <div style={{ height: CHART_HEIGHT }} className="w-full">
          <ResponsiveContainer width="100%" height="100%" onResize={(w) => setChartWidth(w)}>
            <ComposedChart data={data} margin={margin}>
              <CartesianGrid vertical={false} strokeDasharray="3 3" stroke="var(--color-border)" />
              <XAxis
                dataKey="timestamp"
                type="number"
                scale="time"
                domain={xExtent ?? ['dataMin', 'dataMax']}
                ticks={xTicks.length > 0 ? xTicks : undefined}
                tickFormatter={tick}
                tickLine={false}
                axisLine={false}
                minTickGap={40}
                height={X_AXIS_HEIGHT}
                tick={{ fontSize: 11, fill: 'var(--color-muted-foreground)' }}
              />
              <YAxis
                domain={yDomain}
                ticks={yTicks}
                interval={0}
                tickFormatter={(v: number) => fmt(v)}
                tickLine={false}
                axisLine={false}
                width={56}
                tick={{ fontSize: 11, fill: 'var(--color-muted-foreground)' }}
              />
              <Tooltip content={tooltip} cursor={{ stroke: 'var(--color-border)' }} />
              {band && (
                <ReferenceArea
                  y1={band.y1}
                  y2={band.y2}
                  fill={VIEW_COLOR.max}
                  fillOpacity={0.12}
                  stroke="none"
                  label={compact ? undefined : sideLabel('Busiest P95–P99', `${fmt(p95)}–${fmt(p99)}`, VIEW_COLOR.max, slots.get('band') ?? 0)}
                />
              )}
              {activeView === 'max' && avgPts.length > 0 && (
                <Line {...lineOf('avg')} type="monotone" stroke={VIEW_COLOR.avg} strokeWidth={1.25} strokeOpacity={0.6} isAnimationActive={false} />
              )}
              {activeView === 'sum' ? (
                <>
                  <Area {...lineOf('sum')} type="monotone" stroke={VIEW_COLOR.sum} fill={VIEW_COLOR.sum} fillOpacity={0.12} strokeWidth={1.75} isAnimationActive={false} />
                  <Line dataKey="requestedTotal" type="stepAfter" stroke="var(--color-muted-foreground)" strokeDasharray="6 4" strokeWidth={1.25} dot={false} isAnimationActive={false} connectNulls />
                </>
              ) : (
                <Line {...lineOf(activeView)} type="monotone" stroke={VIEW_COLOR[activeView]} strokeWidth={1.75} isAnimationActive={false} />
              )}
              {forecastShown && (
                <>
                  <Area dataKey="forecastRange" stroke="none" fill={VIEW_COLOR.max} fillOpacity={0.1} isAnimationActive={false} connectNulls />
                  <Line dataKey="forecast" stroke={VIEW_COLOR.max} strokeDasharray="5 4" strokeWidth={1.5} dot={false} isAnimationActive={false} connectNulls />
                </>
              )}
              {lines.map((l) => (
                <ReferenceLine
                  key={l.key}
                  y={l.value}
                  stroke={l.color}
                  strokeDasharray={l.dash}
                  strokeWidth={l.key === 'recommended' ? 1.75 : 1.25}
                  label={compact ? undefined : sideLabel(l.label, l.sub, l.color, slots.get(l.key) ?? 0)}
                />
              ))}
              {activeView === 'max' && top && (
                <ReferenceDot
                  x={top.timestamp}
                  y={top.value}
                  r={3.5}
                  fill="var(--color-warn)"
                  stroke="var(--color-card)"
                  label={{ value: `max ${fmt(top.value)}`, position: 'top', fill: 'var(--color-warn)', fontSize: 11 }}
                />
              )}
            </ComposedChart>
          </ResponsiveContainer>
        </div>
        {compact && (lines.length > 0 || band) && (
          <ul className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
            {lines.map((l) => (
              <li key={l.key} className="inline-flex items-center gap-1.5">
                <span aria-hidden className="w-4" style={{ borderTop: `2px ${l.dash === '0' ? 'solid' : 'dashed'} ${l.color}` }} />
                {l.label} <span className="font-mono text-foreground">{l.sub}</span>
              </li>
            ))}
            {band && (
              <li className="inline-flex items-center gap-1.5">
                Busiest P95–P99 <span className="font-mono text-foreground">{`${fmt(p95)}–${fmt(p99)}`}</span>
              </li>
            )}
          </ul>
        )}
        {pods.length > 0 && (
          <div className="mt-3 border-t border-border pt-2">
            <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
              <span className="font-semibold text-foreground">Pods</span>
              <LegendItem color="var(--color-muted-foreground)" label={`Observed ${rangeText(pods.map((p) => p.value)) ?? ''}`} />
              {projected.length > 0 && (
                <LegendItem color="var(--color-good)" kind="dash" label={`At ${formatCpu(recReq)}: ${rangeText(projected.map((p) => p.value))}`} />
              )}
              {compact && podLines.length > 0 && <span className="text-muted-foreground">{podLines.map((l) => l.label).join(' · ')}</span>}
            </div>
            <div style={{ height: PODS_HEIGHT }} className="w-full">
              <ResponsiveContainer width="100%" height="100%">
                <LineChart data={data} margin={{ ...margin, top: 8, bottom: 8 }} syncId={`usage-${container}`}>
                  <XAxis dataKey="timestamp" type="number" scale="time" domain={xExtent ?? ['dataMin', 'dataMax']} hide />
                  <YAxis domain={[0, Math.ceil(podsMax * 1.15)]} ticks={podTicks} interval={0} width={56} allowDecimals={false} tickLine={false} axisLine={false} tick={{ fontSize: 10.5, fill: 'var(--color-muted-foreground)' }} />
                  <Tooltip content={tooltip} cursor={{ stroke: 'var(--color-border)' }} />
                  {podLines.map((l) => (
                    <ReferenceLine
                      key={l.key}
                      y={l.value}
                      stroke="var(--color-muted-foreground)"
                      strokeDasharray="2 3"
                      label={compact ? undefined : sideLabel(l.label, undefined, 'var(--color-muted-foreground)', podSlots.get(l.key) ?? 0)}
                    />
                  ))}
                  {projected.length > 0 && (
                    <Line dataKey="projectedPods" type="stepAfter" stroke="var(--color-good)" strokeDasharray="5 4" strokeWidth={1.5} dot={false} isAnimationActive={false} connectNulls />
                  )}
                  <Line dataKey="pods" type="stepAfter" stroke="var(--color-muted-foreground)" strokeWidth={1.5} dot={false} isAnimationActive={false} connectNulls />
                </LineChart>
              </ResponsiveContainer>
            </div>
          </div>
        )}
      </>
    );
  }

  const forecastNote = forecastOn && activeView === 'max'
    ? forecastQ.isLoading
      ? 'Loading forecast…'
      : forecastQ.error
        ? `Forecast failed: ${errorMessage(forecastQ.error)}`
        : forecastResponse && !forecastShown
          ? `No forecast: ${forecastResponse.fallbackReason?.trim() || 'the server returned no usable forecast points.'}`
          : forecastResponse?.fallbackReason?.trim()
            ? `Forecast fallback: ${forecastResponse.fallbackReason.trim()}`
            : forecastInfo.interval
              ? `Forecast shows a ${forecastInfo.interval}.`
              : undefined
    : undefined;

  const stats = [
    { label: 'Busiest pod · median', value: fmt(busiestMedian), color: VIEW_COLOR.max },
    { label: 'Busiest pod · P99 (analysis)', value: p99 !== undefined ? fmt(p99) : fmt(quantile(maxPts.map((p) => p.value), 0.99)) },
    { label: 'Observed max', value: fmt(top?.value), color: 'var(--color-warn)' },
    ...(supported ? [{ label: 'Average per pod · median', value: avgQ.isLoading ? '…' : fmt(averageMedian), color: VIEW_COLOR.avg }] : []),
    ...(isFiniteNumber(peakToBaseline) && peakToBaseline > 0
      ? [{ label: 'Peak ÷ baseline', value: `${formatRatio(peakToBaseline)}${spiky ? ' · spiky' : ''}`, color: spiky ? 'var(--color-warn)' : undefined }]
      : []),
  ];

  return (
    <Section
      id="usage"
      title="Usage"
      description={description}
      actions={
        <>
          {names.length > 1 && <CompactSelect label="Container" value={container} options={names} onChange={setPicked} />}
          <Segmented label="Resource" options={RESOURCE_OPTIONS} value={resource} onChange={setResource} />
          {supported && <Segmented label="Aggregation" options={VIEW_OPTIONS} value={view} onChange={setView} />}
          <CompactSelect label="Window" value={window} options={USAGE_WINDOWS} onChange={setWindow} />
          <Button
            variant={forecastOn ? 'secondary' : 'outline'}
            size="sm"
            className="h-7 text-xs"
            aria-pressed={forecastOn}
            disabled={activeView !== 'max'}
            title={activeView !== 'max' ? 'The forecast follows the busiest pod' : undefined}
            onClick={() => setForecastOn((v) => !v)}
          >
            Forecast
          </Button>
        </>
      }
    >
      {maxPts.length > 0 && !maxQ.error && (
        <div className="mb-4 flex flex-wrap gap-px overflow-hidden rounded-md border border-border bg-border">
          {stats.map((s) => (
            <Stat key={s.label} {...s} />
          ))}
        </div>
      )}
      {body}
      {forecastNote && <p className="mt-2 text-xs text-muted-foreground">{forecastNote}</p>}
      <div className="mt-3 space-y-1.5">
        {maxQ.isSuccess && !supported && <InlineNote>{LEGACY_USAGE_NOTE}</InlineNote>}
        {maxQ.isSuccess && supported && pods.length === 0 && <p className="text-xs text-muted-foreground">The server sent no pod counts for this window.</p>}
        <p className={cn('text-xs text-muted-foreground')}>
          {activeView === 'sum'
            ? 'Total = all pods summed. The request and limit lines are per pod, so they are hidden here; the dashed line is the current request times the pod count.'
            : activeView === 'avg'
              ? 'Average per pod = total ÷ running pods; it is what an HPA compares with its target.'
              : 'Busiest pod = the highest single pod at each point, so it can be a different pod each time.'}{' '}
          {perPod && 'The request and limit lines are per pod.'}
          {gapRows && ` There is no line where ${isJobKind(target.kind) ? 'no run was going on' : 'no pod had samples for a longer time'}.`}
          {h && formatReplicaBounds(h.min, h.max) && pods.length > 0 ? ` Pod range is the ${h.kind}'s ${formatReplicaBounds(h.min, h.max)}.` : ''}
        </p>
      </div>
    </Section>
  );
}
