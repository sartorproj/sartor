import { Area, CartesianGrid, ComposedChart, Line, ReferenceLine, ResponsiveContainer, Tooltip, XAxis, YAxis } from 'recharts';
import type { FleetReport, FleetValues } from '@/lib/api';
import { formatPercent } from '@/lib/analytics';
import { efficiencySeries, fleetUnit, formatDay, formatFleetAmount, formatFleetTick, lastValue, signedScale, type FleetUnit } from '@/lib/fleet';
import { isFiniteNumber } from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import { dayTicks } from '@/lib/usageSeries';
import { Section } from '../detail/primitives';
import { PLOT_RIGHT, Y_AXIS_WIDTH } from './plot';

interface TrendLine {
  label: string;
  color: string;
  values: FleetValues;
}

interface TrendChartProps {
  title: string;
  /** The latest value or values, in words. */
  now: string;
  timestamps: number[];
  lines: TrendLine[];
  unit: FleetUnit;
  format: (value: number) => string;
  /** Holds each value until the next one, for running totals. */
  stepped?: boolean;
}

function TrendChart({ title, now, timestamps, lines, unit, format, stepped }: TrendChartProps) {
  const rows = timestamps.map((timestamp, i) => ({ timestamp, ...Object.fromEntries(lines.map((l, n) => [`v${n}`, l.values[i]])) }) as Record<string, number | null>);
  const { domain, ticks } = signedScale(lines.flatMap((l) => l.values), unit);
  const from = timestamps[0];
  const to = timestamps[timestamps.length - 1];
  const days = dayTicks(from, to);
  return (
    <figure className="min-w-0">
      <figcaption className="mb-1 text-13">
        <span className="font-semibold text-foreground">{title}</span>
        <span className="block truncate font-mono text-xs text-muted-foreground">{now}</span>
      </figcaption>
      <div role="img" aria-label={`${title}: ${now}`} className="h-[150px] w-full">
        <ResponsiveContainer width="100%" height="100%">
          <ComposedChart data={rows} margin={{ top: 6, right: PLOT_RIGHT, bottom: 0, left: 0 }} accessibilityLayer={false}>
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
              height={22}
              tick={{ fontSize: 12, fill: 'var(--color-muted-foreground)' }}
            />
            <YAxis
              domain={domain}
              ticks={ticks}
              interval={0}
              tickFormatter={(v: number) => formatFleetTick(v, unit)}
              tickLine={false}
              axisLine={false}
              width={Y_AXIS_WIDTH}
              tick={{ fontSize: 12, fill: 'var(--color-muted-foreground)' }}
            />
            {domain[0] < 0 && <ReferenceLine y={0} stroke="var(--color-muted-foreground)" />}
            <Tooltip
              cursor={{ stroke: 'var(--color-border)' }}
              isAnimationActive={false}
              content={({ active, label }: { active?: boolean; label?: unknown }) => {
                const i = active ? timestamps.indexOf(label as number) : -1;
                if (i < 0) return null;
                return (
                  <div className="rounded-md border border-border bg-popover px-3 py-2 text-xs shadow-xl">
                    <div className="mb-1 font-medium text-foreground">
                      {new Date(timestamps[i] * 1000).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })}
                    </div>
                    {lines.map((l) => (
                      <div key={l.label} className="flex items-center justify-between gap-4 text-muted-foreground">
                        {l.label}
                        <span className="font-mono text-foreground">{isFiniteNumber(l.values[i]) ? format(l.values[i]) : 'not recorded'}</span>
                      </div>
                    ))}
                  </div>
                );
              }}
            />
            {lines.map((l, n) =>
              lines.length === 1 ? (
                <Area key={l.label} dataKey={`v${n}`} type={stepped ? 'stepAfter' : 'monotone'} stroke={l.color} fill={l.color} fillOpacity={0.12} strokeWidth={1.75} dot={false} activeDot={{ r: 3 }} isAnimationActive={false} />
              ) : (
                <Line key={l.label} dataKey={`v${n}`} type="monotone" stroke={l.color} strokeWidth={1.5} dot={false} activeDot={{ r: 3 }} isAnimationActive={false} />
              ),
            )}
          </ComposedChart>
        </ResponsiveContainer>
      </div>
      {lines.length > 1 && (
        <div className="mt-1 flex gap-4 text-xs text-muted-foreground">
          {lines.map((l) => (
            <span key={l.label} className="inline-flex items-center gap-1.5">
              <span aria-hidden className="w-4" style={{ borderTop: `2px solid ${l.color}` }} />
              {l.label}
            </span>
          ))}
        </div>
      )}
    </figure>
  );
}

const percent = (value: number | undefined) => formatPercent(value);

/** What the merges freed so far, and how much of the requests is used. */
export function TrendSection({ report }: { report: FleetReport }) {
  const { timestamps, savings } = report;
  if (timestamps.length < 2) return null;
  const cpu = efficiencySeries(report.cpu, timestamps.length);
  const memory = efficiencySeries(report.memory, timestamps.length);
  const saved = savings && [savings.cpuCores, savings.memoryGiB].some((v) => lastValue(v) !== undefined) ? savings : undefined;
  if (!saved && lastValue(cpu) === undefined && lastValue(memory) === undefined) return null;
  const amount = (resource: 'cpu' | 'memory', values: FleetValues) => {
    const unit = fleetUnit(resource, Math.max(0, ...values.filter(isFiniteNumber)));
    const format = (v: number) => formatFleetAmount(resource, v, unit);
    return { unit, format, now: `${formatFleetAmount(resource, lastValue(values), unit)} less requested` };
  };

  const cost = lastValue(saved?.costPerMonth) === undefined ? undefined : saved?.costPerMonth;
  const money = (v: number | undefined) => formatMoney(v, saved?.pricing?.currency);
  const verified = saved?.basis === 'verified';
  const source = verified ? 'verified merges' : 'merges';
  const basis =
    verified
      ? 'A merge counts, from its time on, once it is verified about three days after the rollout. Regressed and reverted changes do not count.'
      : saved && 'Freed requests count from the merge, whether or not the change is deployed yet.';

  return (
    <Section
      id="trend"
      title="Savings and efficiency"
      description={[basis, cost && 'The whole savings trend uses today’s prices.', 'Efficiency is average usage divided by requests.'].filter(Boolean).join(' ')}
    >
      <div className="grid grid-cols-1 gap-x-6 gap-y-4 lg:grid-cols-2 xl:auto-cols-fr xl:grid-flow-col xl:grid-cols-none">
        {cost && (
          <TrendChart
            title={`Monthly savings from ${source}`}
            now={`${money(lastValue(cost))} a month`}
            timestamps={timestamps}
            stepped
            unit={{ label: '', size: 1 }}
            format={money}
            lines={[{ label: 'Saved a month', color: 'var(--color-good)', values: cost }]}
          />
        )}
        {saved && (
          <>
            <TrendChart title={`CPU freed by ${source}`} timestamps={timestamps} stepped lines={[{ label: 'Freed', color: 'var(--color-good)', values: saved.cpuCores }]} {...amount('cpu', saved.cpuCores)} />
            <TrendChart title={`Memory freed by ${source}`} timestamps={timestamps} stepped lines={[{ label: 'Freed', color: 'var(--color-good)', values: saved.memoryGiB }]} {...amount('memory', saved.memoryGiB)} />
          </>
        )}
        <TrendChart
          title="Efficiency"
          now={`CPU ${percent(lastValue(cpu))} · memory ${percent(lastValue(memory))}`}
          timestamps={timestamps}
          unit={{ label: '%', size: 1 }}
          format={(v) => percent(v)}
          lines={[
            { label: 'CPU', color: 'var(--color-chart-usage)', values: cpu },
            { label: 'Memory', color: 'var(--color-chart-4)', values: memory },
          ]}
        />
      </div>
    </Section>
  );
}
